package mediaproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type multiPlaybackStubResolver struct {
	mu      sync.Mutex
	primary string
	calls   int
}

func (r *multiPlaybackStubResolver) MultiPlaybackEnabled() bool { return true }

func (r *multiPlaybackStubResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	key := req.ClientIP + "|" + req.DeviceID
	isCopy := false
	tag := "orig"
	if r.primary == "" {
		r.primary = key
	} else if r.primary != key {
		isCopy = true
		tag = "copy-" + req.DeviceID
	}
	return &domain.CloudDirectLink{
		URL:               fmt.Sprintf("https://cdn.115.example/%s/%s", req.PickCode, tag),
		ExpiresAt:         time.Now().Add(30 * time.Minute),
		Channel:           "openapi",
		PickCode:          req.PickCode,
		MultiPlaybackCopy: isCopy,
		ResolvedAt:        time.Now(),
	}, nil
}

func (r *multiPlaybackStubResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := r.ResolveDirectLink(ctx, req)
	return err
}

func (r *multiPlaybackStubResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func TestNeoWarpIsolatesMultiDeviceCacheEvenInServerEgressMode(t *testing.T) {
	embyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer embyUpstream.Close()

	resolver := &multiPlaybackStubResolver{}
	secret := "test-multi-playback-secret"
	proxy, err := NewProxy(Config{
		Enabled:        true,
		ServerType:     "emby",
		UpstreamURL:    embyUpstream.URL,
		SigningSecret:  secret,
		IPBucketMode:   IPBucketServerEgress, // 默认出口模式也必须在开启多端直链时隔离异端缓存
		CloudResolver:  resolver,
		DefaultStorage: "u115",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	sig, err := SignNeoSig(secret, NeoSigPayload{
		ItemID:        "item-1",
		MediaSourceID: "ms-1",
		StorageSlug:   "u115",
		PickCode:      "pc_same",
		RemoteFileID:  "fid_1",
		FileSize:      1024,
		Container:     "mkv",
		ExpiresAt:     time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	doStream := func(remoteAddr, deviceID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-1/stream.mkv?Static=true&MediaSourceId=ms-1&DeviceId="+deviceID+"&neo_sig="+sig, nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("User-Agent", "Infuse/8.0")
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		return rec
	}

	// 1. 设备 A 首播 -> orig
	recA1 := doStream("192.168.2.10:50001", "dev-A")
	if recA1.Code != http.StatusFound || recA1.Header().Get("Location") != "https://cdn.115.example/pc_same/orig" {
		t.Fatalf("设备 A 期望 orig 直链，实际 code=%d loc=%q", recA1.Code, recA1.Header().Get("Location"))
	}
	// 2. 设备 A 拖拽 -> HIT orig，不增加回源次数
	recA2 := doStream("192.168.2.10:50002", "dev-A")
	if recA2.Header().Get("X-Neo-Warp-Cache") != "HIT" || recA2.Header().Get("Location") != "https://cdn.115.example/pc_same/orig" {
		t.Fatalf("设备 A 二次 Range 应命中自身缓存，实际 cache=%q loc=%q", recA2.Header().Get("X-Neo-Warp-Cache"), recA2.Header().Get("Location"))
	}
	// 3. 设备 B（同 UA，不同 IP + DeviceId）-> 不能命中设备 A 缓存，拿到独立分身直链 + X-Neo-Warp-MultiPlayback: COPY
	recB1 := doStream("192.168.2.20:50003", "dev-B")
	if recB1.Code != http.StatusFound || recB1.Header().Get("Location") != "https://cdn.115.example/pc_same/copy-dev-B" {
		t.Fatalf("设备 B 期望独立分身直链，实际 code=%d loc=%q", recB1.Code, recB1.Header().Get("Location"))
	}
	if recB1.Header().Get("X-Neo-Warp-MultiPlayback") != "COPY" {
		t.Fatalf("设备 B 期望响应头 X-Neo-Warp-MultiPlayback=COPY，实际=%q", recB1.Header().Get("X-Neo-Warp-MultiPlayback"))
	}
	// 4. 设备 B 拖拽 -> HIT copy-dev-B
	recB2 := doStream("192.168.2.20:50004", "dev-B")
	if recB2.Header().Get("X-Neo-Warp-Cache") != "HIT" || recB2.Header().Get("Location") != "https://cdn.115.example/pc_same/copy-dev-B" {
		t.Fatalf("设备 B 二次 Range 应命中分身缓存，实际 cache=%q loc=%q", recB2.Header().Get("X-Neo-Warp-Cache"), recB2.Header().Get("Location"))
	}
	if resolver.calls != 2 {
		t.Fatalf("4 次请求（2 设备各 2 次）期望仅回源 2 次，实际=%d", resolver.calls)
	}
}

type prewarmVerifyMediaReader struct {
	nextCalls atomic.Int32
	meta      map[string]*domain.MediaServerItemMeta
}

func (r *prewarmVerifyMediaReader) GetItemMeta(_ context.Context, _, itemID string) (*domain.MediaServerItemMeta, error) {
	return r.meta[itemID], nil
}
func (r *prewarmVerifyMediaReader) GetNextEpisodes(_ context.Context, _, _ string, _ int) ([]domain.MediaServerItemMeta, error) {
	r.nextCalls.Add(1)
	return nil, nil
}
func (r *prewarmVerifyMediaReader) ListUsers(_ context.Context, _ string) ([]domain.MediaServerUser, error) {
	return nil, nil
}

func TestPrewarmHitsDeviceBucketBgRefreshSingleflightAndNoMovieNextEp404(t *testing.T) {
	// 1. 验证 parseRedirectPathTarget 兼容子路径前缀与 /share/<share>/<file_id>
	st, pc, sc, fid := parseRedirectPathTarget("/mp/redirect/s/u115/share/sc_abc/fid_999/0123456789abcdef/movie.mkv")
	if st != "u115" || pc != "" || sc != "sc_abc" || fid != "fid_999" {
		t.Fatalf("parseRedirectPathTarget share/prefix 解析异常: st=%q pc=%q sc=%q fid=%q", st, pc, sc, fid)
	}

	// 2. 验证开启多端分身播放时：详情页 T-3s 预热按设备桶缓存，后续同设备首播 100% HIT 且不重复回源；
	//    且电影片尾进度上报不会触发 GetNextEpisodes（消除 Emby /Shows/{movieID}/Episodes 404）。
	embyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/emby/Users/u1/Items/movie-1"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "movie-1",
				"Type":         "Movie",
				"Path":         "/strm/Movies/Demo.strm",
				"RunTimeTicks": int64(7200) * 10_000_000,
			})
		case r.URL.Path == "/emby/Sessions/Playing/Progress":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embyUpstream.Close()

	store := strm.NewMemoryStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StrmPath:     "/strm/Movies/Demo.strm",
		MediaRelPath: "Movies/Demo.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_prewarm_ok",
		RemoteFileID: "fid_prewarm_1",
		CloudPath:    "/media/Movies/Demo.mkv",
		FileSize:     1024,
	})

	resolver := &multiPlaybackStubResolver{}
	reader := &prewarmVerifyMediaReader{
		meta: map[string]*domain.MediaServerItemMeta{
			"movie-1": {ItemID: "movie-1", Name: "Demo Movie", Path: "/strm/Movies/Demo.strm"}, // 无 SeriesID
		},
	}
	secret := "test-prewarm-secret-123"
	proxy, err := NewProxy(Config{
		Enabled:           true,
		ServerType:        "emby",
		UpstreamURL:       embyUpstream.URL,
		SigningSecret:     secret,
		IPBucketMode:      IPBucketServerEgress,
		PrewarmOnDetail:   true,
		PrewarmOnProgress: true,
		CloudResolver:     resolver,
		StrmStore:         store,
		MediaReader:       reader,
		DefaultStorage:    "u115",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 2a. 打开电影详情页触发 T-3s 预热（带同设备 IP + DeviceId + UA）
	detailReq := httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Items/movie-1?DeviceId=dev-atv", nil)
	detailReq.RemoteAddr = "192.168.2.55:40001"
	detailReq.Header.Set("User-Agent", "Infuse/8.1")
	detailW := httptest.NewRecorder()
	proxy.ServeHTTP(detailW, detailReq)
	if detailW.Code != http.StatusOK {
		t.Fatalf("ItemDetail 失败: %d", detailW.Code)
	}
	// 等待后台预热落入缓存
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resolver.mu.Lock()
		c := resolver.calls
		resolver.mu.Unlock()
		if c >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2b. WARP-01：开启多端分身播放时，同设备首次正式播放命中预热写入的原链缓存（fromPrewarm==true）
	// 必须穿透调用 resolver 执行一次多端分身仲裁并以 fromPrewarm=false 写回（MISS，总回源=2）；
	// 随后的二次播放/拖拽则直接极速命中 HIT（总回源保持为 2）。
	sig, _ := SignNeoSig(secret, NeoSigPayload{
		ItemID:      "movie-1",
		StorageSlug: "u115",
		PickCode:    "pc_prewarm_ok",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	})
	streamReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/movie-1/stream.mkv?DeviceId=dev-atv&neo_sig="+sig, nil)
	streamReq.RemoteAddr = "192.168.2.55:40002"
	streamReq.Header.Set("User-Agent", "Infuse/8.1")
	streamW := httptest.NewRecorder()
	proxy.ServeHTTP(streamW, streamReq)
	if streamW.Code != http.StatusFound || streamW.Header().Get("X-Neo-Warp-Cache") != "MISS" {
		t.Fatalf("WARP-01: 多端分身开启时正式播放命中预热项应穿透仲裁返回 MISS，实际 code=%d cache=%q", streamW.Code, streamW.Header().Get("X-Neo-Warp-Cache"))
	}
	resolver.mu.Lock()
	callsAfterFirstPlay := resolver.calls
	resolver.mu.Unlock()
	if callsAfterFirstPlay != 2 {
		t.Fatalf("WARP-01: 预热(1) + 首次正式播放仲裁(1) 期望总回源=2，实际=%d", callsAfterFirstPlay)
	}

	streamReq2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/movie-1/stream.mkv?DeviceId=dev-atv&neo_sig="+sig, nil)
	streamReq2.RemoteAddr = "192.168.2.55:40003"
	streamReq2.Header.Set("User-Agent", "Infuse/8.1")
	streamW2 := httptest.NewRecorder()
	proxy.ServeHTTP(streamW2, streamReq2)
	if streamW2.Code != http.StatusFound || streamW2.Header().Get("X-Neo-Warp-Cache") != "HIT" {
		t.Fatalf("正式播放写回后二次请求必须极速 HIT，实际 code=%d cache=%q", streamW2.Code, streamW2.Header().Get("X-Neo-Warp-Cache"))
	}
	resolver.mu.Lock()
	callsAfterSecondPlay := resolver.calls
	resolver.mu.Unlock()
	if callsAfterSecondPlay != 2 {
		t.Fatalf("正式播放缓存命中后不应二次回源，实际回源=%d", callsAfterSecondPlay)
	}

	// 2c. 电影快播完时发进度上报 -> 不应调用 GetNextEpisodes
	progBody := `{"ItemId":"movie-1","PositionTicks":71500000000,"RunTimeTicks":72000000000}`
	progReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", strings.NewReader(progBody))
	progReq.Header.Set("User-Agent", "Infuse/8.1")
	proxy.ServeHTTP(httptest.NewRecorder(), progReq)
	time.Sleep(80 * time.Millisecond)
	if reader.nextCalls.Load() != 0 {
		t.Fatalf("电影片尾进度上报不应调用 GetNextEpisodes，实际调用=%d", reader.nextCalls.Load())
	}

	// 3. 验证 LinkCache 进入提前 120s 续期窗口时并发命中仅触发 1 次后台续期（singleflight 折叠）
	var bgCalls atomic.Int32
	gate := make(chan struct{})
	slowResolver := &stubCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			n := bgCalls.Add(1)
			if n >= 2 {
				<-gate
			}
			exp := time.Now().Add(30 * time.Second) // 立即进入 120s 续期窗口
			if n >= 2 {
				exp = time.Now().Add(1 * time.Hour)
			}
			return &domain.CloudDirectLink{
				URL:       fmt.Sprintf("https://cdn.example/v?n=%d", n),
				ExpiresAt: exp,
				PickCode:  req.PickCode,
			}, nil
		},
	}
	lc := NewLinkCache(slowResolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	baseReq := domain.CloudLinkRequest{StorageSlug: "u115", PickCode: "pc_sf", UserAgent: "Infuse/8.0"}
	if _, _, err := lc.GetOrResolve(context.Background(), baseReq, "egress"); err != nil {
		t.Fatal(err)
	}
	// 强制使 refreshAt 已到期，同时发起 10 个并发命中
	key := lc.cacheKey(baseReq, "egress")
	lc.mu.Lock()
	ent := lc.entries[key]
	ent.refreshAt = time.Now().Add(-time.Second)
	lc.entries[key] = ent
	lc.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = lc.GetOrResolve(context.Background(), baseReq, "egress")
		}()
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	close(gate)
	time.Sleep(50 * time.Millisecond)
	if got := bgCalls.Load(); got != 2 {
		t.Fatalf("10 并发窗口命中期望仅触发 1 次后台续期（总调用=2），实际=%d", got)
	}
}
