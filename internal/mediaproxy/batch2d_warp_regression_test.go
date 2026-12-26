package mediaproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch2DCloudResolver struct {
	fn func(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error)
}

func (m *batch2DCloudResolver) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	return m.fn(ctx, req)
}
func (m *batch2DCloudResolver) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := m.fn(ctx, req)
	return err
}
func (m *batch2DCloudResolver) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

type batch2DMediaReader struct {
	fn func(ctx context.Context, serverName, itemID string) (*domain.MediaServerItemMeta, error)
}

func (r *batch2DMediaReader) GetItemMeta(ctx context.Context, serverName, itemID string) (*domain.MediaServerItemMeta, error) {
	return r.fn(ctx, serverName, itemID)
}
func (r *batch2DMediaReader) GetNextEpisodes(_ context.Context, _, _ string, _ int) ([]domain.MediaServerItemMeta, error) {
	return nil, nil
}
func (r *batch2DMediaReader) ListUsers(_ context.Context, _ string) ([]domain.MediaServerUser, error) {
	return nil, nil
}

type batch2DU139StrmStore struct {
	mu  sync.RWMutex
	rec *domain.StrmRecord
}

func (s *batch2DU139StrmStore) GetStrmByPath(_ context.Context, _ string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.rec == nil {
		return nil, nil
	}
	cp := *s.rec
	return &cp, nil
}
func (s *batch2DU139StrmStore) GetStrmByRelPath(_ context.Context, _ string) (*domain.StrmRecord, error) {
	return nil, nil
}
func (s *batch2DU139StrmStore) GetStrmByPickCode(_ context.Context, _, _ string) (*domain.StrmRecord, error) {
	return nil, nil
}
func (s *batch2DU139StrmStore) GetStrmByRemoteFileID(_ context.Context, _, _ string) (*domain.StrmRecord, error) {
	return s.GetStrmByPath(context.Background(), "")
}
func (s *batch2DU139StrmStore) GetStrmByCloudPath(_ context.Context, _, _ string) (*domain.StrmRecord, error) {
	return s.GetStrmByPath(context.Background(), "")
}
func (s *batch2DU139StrmStore) GetStrmByTransferID(_ context.Context, _ int64) (*domain.StrmRecord, error) {
	return nil, nil
}
func (s *batch2DU139StrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	s.mu.Lock()
	cp := *rec
	s.rec = &cp
	s.mu.Unlock()
	return nil
}
func (s *batch2DU139StrmStore) DeleteStrmByPath(_ context.Context, _ string) error         { return nil }
func (s *batch2DU139StrmStore) RecordStrmPlayOutcome(_ context.Context, _ string, _ bool) error { return nil }
func (s *batch2DU139StrmStore) GetStrmMediaInfo(_ context.Context, _, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}
func (s *batch2DU139StrmStore) GetStrmMediaInfoByRelPath(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}
func (s *batch2DU139StrmStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return nil
}

// TestBatch2D_H20R0301_U139StreamHealWithoutPickCode 验证 H20-R03-01：
// 无 pick_code 的 u139 条目在同路径覆写更换 RemoteFileID 后，既能通过 StrmStore 刷新也能通过 PlayHealHook 自愈并成功 302，
// 同时 LinkCache.InvalidateWithRemoteFileID 精准驱逐旧 file:<fid> 缓存。
func TestBatch2D_H20R0301_U139StreamHealWithoutPickCode(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	const secret = "batch2d-u139-heal-secret"

	t.Run("heal_via_play_heal_hook", func(t *testing.T) {
		var oldCalls, newCalls, healHookCalls atomic.Int32
		resolver := &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			switch req.RemoteFileID {
			case "u139-fid-old":
				oldCalls.Add(1)
				return nil, errors.New("cloud139: 云端文件不存在")
			case "u139-fid-new":
				newCalls.Add(1)
				return &domain.CloudDirectLink{
					URL:        "https://cdn.example.com/u139-healed.mkv",
					ExpiresAt:  time.Now().Add(15 * time.Minute),
					ResolvedAt: time.Now(),
				}, nil
			default:
				return nil, errors.New("unexpected remote_file_id: " + req.RemoteFileID)
			}
		}}
		store := &batch2DU139StrmStore{
			rec: &domain.StrmRecord{
				StrmPath:     "/strm/Movies/Dune.strm",
				MediaRelPath: "Movies/Dune.mkv",
				StorageSlug:  "u139",
				RemoteFileID: "u139-fid-old",
				PickCode:     "",
				CloudPath:    "/media/Movies/Dune.mkv",
			},
		}
		proxy, err := NewProxy(Config{
			ServerName:    "emby-main",
			ServerType:    "emby",
			UpstreamURL:   upstream.URL,
			SigningSecret: secret,
			CloudResolver: resolver,
			StrmStore:     store,
			PlayHealHook: func(_ context.Context, rec *domain.StrmRecord) (*domain.StrmRecord, error) {
				healHookCalls.Add(1)
				return &domain.StrmRecord{
					StrmPath:     rec.StrmPath,
					MediaRelPath: "Movies/Dune.mkv",
					StorageSlug:  "u139",
					RemoteFileID: "u139-fid-new",
					PickCode:     "",
					CloudPath:    rec.CloudPath,
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()

		oldSig, err := SignNeoSig(secret, NeoSigPayload{
			ItemID:        "9001",
			MediaSourceID: "ms_u139",
			StorageSlug:   "u139",
			RemoteFileID:  "u139-fid-old",
			PickCode:      "",
			CloudPath:     "/media/Movies/Dune.mkv",
			StrmPath:      "/strm/Movies/Dune.strm",
			FileSize:      4096,
			Container:     "mkv",
			ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/emby/Videos/9001/stream.mkv?MediaSourceId=ms_u139&neo_sig="+oldSig, nil)
		rw := httptest.NewRecorder()
		proxy.ServeHTTP(rw, req)

		if rw.Code != http.StatusFound || rw.Header().Get("Location") != "https://cdn.example.com/u139-healed.mkv" {
			t.Fatalf("期望 u139 自愈后返回 302 新直链，实际 code=%d loc=%q", rw.Code, rw.Header().Get("Location"))
		}
		if oldCalls.Load() != 1 || healHookCalls.Load() != 1 || newCalls.Load() != 1 {
			t.Fatalf("调用计数异常: old=%d heal=%d new=%d", oldCalls.Load(), healHookCalls.Load(), newCalls.Load())
		}
	})

	t.Run("heal_via_store_refresh_and_invalidate_remote_fid", func(t *testing.T) {
		var newCalls atomic.Int32
		resolver := &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			if req.RemoteFileID == "u139-fid-stale" {
				return nil, errors.New("cloud139: 文件不存在")
			}
			newCalls.Add(1)
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.com/" + req.RemoteFileID + ".mkv",
				ExpiresAt: time.Now().Add(15 * time.Minute),
			}, nil
		}}
		store := &batch2DU139StrmStore{
			rec: &domain.StrmRecord{
				StrmPath:     "/strm/Movies/Arrived.strm",
				MediaRelPath: "Movies/Arrived.mkv",
				StorageSlug:  "u139",
				RemoteFileID: "u139-fid-fresh",
				CloudPath:    "/media/Movies/Arrived.mkv",
			},
		}
		proxy, err := NewProxy(Config{
			ServerName:    "emby-main",
			ServerType:    "emby",
			UpstreamURL:   upstream.URL,
			SigningSecret: secret,
			CloudResolver: resolver,
			StrmStore:     store,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()

		// 先往 LinkCache 写入一条仅按 RemoteFileID 分桶的缓存并验证按 remoteFileID 精准驱逐
		_, _, err = proxy.linkCache.GetOrResolve(context.Background(), domain.CloudLinkRequest{
			StorageSlug:  "u139",
			RemoteFileID: "u139-fid-cached-only",
		}, "egress")
		if err != nil {
			t.Fatal(err)
		}
		if removed := proxy.linkCache.InvalidateWithRemoteFileID("", "", "u139-fid-cached-only"); removed != 1 {
			t.Fatalf("期望按 remoteFileID 精准失效 1 条 u139 缓存，实际=%d", removed)
		}

		oldSig, err := SignNeoSig(secret, NeoSigPayload{
			ItemID:        "9002",
			MediaSourceID: "ms_u139_2",
			StorageSlug:   "u139",
			RemoteFileID:  "u139-fid-stale",
			CloudPath:     "/media/Movies/Arrived.mkv",
			StrmPath:      "/strm/Movies/Arrived.strm",
			ExpiresAt:     time.Now().Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		rw := httptest.NewRecorder()
		proxy.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/emby/Videos/9002/stream.mkv?MediaSourceId=ms_u139_2&neo_sig="+oldSig, nil))
		if rw.Code != http.StatusFound || rw.Header().Get("Location") != "https://cdn.example.com/u139-fid-fresh.mkv" {
			t.Fatalf("期望 StrmStore 刷新 u139 RemoteFileID 成功返回 302，实际 code=%d loc=%q", rw.Code, rw.Header().Get("Location"))
		}
		if newCalls.Load() < 1 {
			t.Fatalf("期望重试调用新 RemoteFileID")
		}
	})
}

// TestBatch2D_H20R0601_EdgeCacheAuthIsolation 验证 H20-R06-01：
// 字幕与图片边缘缓存按认证主体（token 哈希 / anon）严格隔离：
// 1. 无权用户 Bob（403）与匿名用户（401）绝不能命中 Alice 写入的受保护字幕/图片缓存；
// 2. Alice 本人换 Header/Query 大小写/tag/PlaySessionId 仍 100% 命中边缘缓存 HIT；
// 3. 上游允许匿名访问的公开图片可命中匿名分区 HIT，互不干扰。
func TestBatch2D_H20R0601_EdgeCacheAuthIsolation(t *testing.T) {
	const (
		subtitleURL = "/emby/Videos/itemX/msX/Subtitles/2/0/Stream.srt"
		imageURL    = "/emby/Items/itemX/Images/Primary"
		publicImg   = "/emby/Items/publicItem/Images/Primary"
		secretBody  = "1\n00:00:00,000 --> 00:00:04,000\nAlice private subtitle line\n"
		secretImg   = "alice-private-poster-bytes"
		publicBytes = "public-poster-bytes"
	)
	var aliceHits, otherHits, publicHits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "publicItem") {
			publicHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(publicBytes))
			return
		}
		tok := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
		if tok == "" {
			tok = strings.TrimSpace(r.URL.Query().Get("api_key"))
		}
		if tok != "alice-token" {
			otherHits.Add(1)
			if tok == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		}
		aliceHits.Add(1)
		if strings.Contains(r.URL.Path, "/Subtitles/") {
			w.Header().Set("Content-Type", "application/x-subrip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(secretBody))
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(secretImg))
	}))
	defer upstream.Close()

	p, err := NewProxy(Config{
		ServerType:    "emby",
		ListenAddr:    "127.0.0.1:0",
		UpstreamURL:   upstream.URL,
		SigningSecret: "batch2d-edge-cache-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// 1. Alice 写入字幕与图片边缘缓存（MISS）
	rwAliceSub1 := httptest.NewRecorder()
	p.ServeHTTP(rwAliceSub1, httptest.NewRequest(http.MethodGet, subtitleURL+"?api_key=alice-token&PlaySessionId=ps1", nil))
	if rwAliceSub1.Code != http.StatusOK || rwAliceSub1.Header().Get("X-Neo-Warp-Edge-Cache") != "MISS" {
		t.Fatalf("Alice 首次字幕请求异常: code=%d cache=%q", rwAliceSub1.Code, rwAliceSub1.Header().Get("X-Neo-Warp-Edge-Cache"))
	}
	rwAliceImg1 := httptest.NewRecorder()
	p.ServeHTTP(rwAliceImg1, httptest.NewRequest(http.MethodGet, imageURL+"?api_key=alice-token&tag=t1", nil))
	if rwAliceImg1.Code != http.StatusOK || rwAliceImg1.Header().Get("X-Neo-Warp-Edge-Cache") != "MISS" {
		t.Fatalf("Alice 首次图片请求异常: code=%d cache=%q", rwAliceImg1.Code, rwAliceImg1.Header().Get("X-Neo-Warp-Edge-Cache"))
	}

	// 2. Alice 换 X-Emby-Token 头、去 /emby 前缀、换 tag/PlaySessionId 再次请求 -> 0 次回源 HIT
	hitsBeforeAliceRepeat := aliceHits.Load()
	reqAliceSub2 := httptest.NewRequest(http.MethodGet, "/Videos/itemX/msX/Subtitles/2/0/Stream.srt?PlaySessionId=ps2", nil)
	reqAliceSub2.Header.Set("X-Emby-Token", "alice-token")
	rwAliceSub2 := httptest.NewRecorder()
	p.ServeHTTP(rwAliceSub2, reqAliceSub2)
	if rwAliceSub2.Code != http.StatusOK || rwAliceSub2.Header().Get("X-Neo-Warp-Edge-Cache") != "HIT" || !strings.Contains(rwAliceSub2.Body.String(), "Alice private subtitle") {
		t.Fatalf("Alice 同 token 字幕应命中 HIT: code=%d cache=%q", rwAliceSub2.Code, rwAliceSub2.Header().Get("X-Neo-Warp-Edge-Cache"))
	}
	reqAliceImg2 := httptest.NewRequest(http.MethodGet, "/Items/itemX/Images/Primary?tag=t2", nil)
	reqAliceImg2.Header.Set("X-Emby-Token", "alice-token")
	rwAliceImg2 := httptest.NewRecorder()
	p.ServeHTTP(rwAliceImg2, reqAliceImg2)
	if rwAliceImg2.Code != http.StatusOK || rwAliceImg2.Header().Get("X-Neo-Warp-Edge-Cache") != "HIT" || rwAliceImg2.Body.String() != secretImg {
		t.Fatalf("Alice 同 token 图片应命中 HIT: code=%d cache=%q", rwAliceImg2.Code, rwAliceImg2.Header().Get("X-Neo-Warp-Edge-Cache"))
	}
	if aliceHits.Load() != hitsBeforeAliceRepeat {
		t.Fatalf("Alice 重复命中不应回源上游，实际新增 hits=%d", aliceHits.Load()-hitsBeforeAliceRepeat)
	}

	// 3. Bob（另一无权用户）请求受保护字幕与图片 -> 必须回源上游返回 403，严禁命中 Alice 缓存
	rwBobSub := httptest.NewRecorder()
	p.ServeHTTP(rwBobSub, httptest.NewRequest(http.MethodGet, subtitleURL+"?api_key=bob-token", nil))
	if rwBobSub.Code != http.StatusForbidden || rwBobSub.Header().Get("X-Neo-Warp-Edge-Cache") == "HIT" || bytes.Contains(rwBobSub.Body.Bytes(), []byte("Alice")) {
		t.Fatalf("Bob 不得命中 Alice 字幕缓存: code=%d cache=%q body=%q", rwBobSub.Code, rwBobSub.Header().Get("X-Neo-Warp-Edge-Cache"), rwBobSub.Body.String())
	}
	rwBobImg := httptest.NewRecorder()
	p.ServeHTTP(rwBobImg, httptest.NewRequest(http.MethodGet, imageURL+"?api_key=bob-token", nil))
	if rwBobImg.Code != http.StatusForbidden || rwBobImg.Header().Get("X-Neo-Warp-Edge-Cache") == "HIT" {
		t.Fatalf("Bob 不得命中 Alice 图片缓存: code=%d cache=%q", rwBobImg.Code, rwBobImg.Header().Get("X-Neo-Warp-Edge-Cache"))
	}

	// 4. 匿名请求受保护字幕与图片 -> 必须回源上游返回 401，严禁命中 Alice 缓存
	rwAnonSub := httptest.NewRecorder()
	p.ServeHTTP(rwAnonSub, httptest.NewRequest(http.MethodGet, subtitleURL, nil))
	rwAnonImg := httptest.NewRecorder()
	p.ServeHTTP(rwAnonImg, httptest.NewRequest(http.MethodGet, imageURL, nil))
	if rwAnonSub.Code != http.StatusUnauthorized || rwAnonImg.Code != http.StatusUnauthorized {
		t.Fatalf("匿名请求受保护资源应返回 401，实际 sub=%d img=%d", rwAnonSub.Code, rwAnonImg.Code)
	}
	if otherHits.Load() != 4 {
		t.Fatalf("Bob 与匿名共 4 次越权探测均应回源上游鉴权，实际 hits=%d", otherHits.Load())
	}

	// 5. 上游明确允许匿名 200 的公开图片 -> 首次 MISS，二次 HIT（保留匿名公开图片性能）
	rwPub1 := httptest.NewRecorder()
	p.ServeHTTP(rwPub1, httptest.NewRequest(http.MethodGet, publicImg, nil))
	rwPub2 := httptest.NewRecorder()
	p.ServeHTTP(rwPub2, httptest.NewRequest(http.MethodGet, publicImg, nil))
	if rwPub1.Code != http.StatusOK || rwPub2.Code != http.StatusOK || rwPub2.Header().Get("X-Neo-Warp-Edge-Cache") != "HIT" || publicHits.Load() != 1 {
		t.Fatalf("公开匿名图片缓存异常: code1=%d code2=%d cache2=%q hits=%d",
			rwPub1.Code, rwPub2.Code, rwPub2.Header().Get("X-Neo-Warp-Edge-Cache"), publicHits.Load())
	}
}

// TestBatch2D_RA04_StreamItemACLEnforcement 验证 [RA-04]：
// 1. 低权限用户 Bob 仅访问公开条目 pubItem 后，尝试跳过 PlaybackInfo 直连受限条目 restrictedItem：
//    无论存在通道 2 预热映射还是通道 3 管理员 MediaReader，均不得越权签发 302，必须回源鉴权返回 403；
// 2. 有权用户 Alice 跳过 PlaybackInfo 直连 restrictedItem 时，经单次轻量 ACL 校验后成功 302，且后续请求 0 次回源；
// 3. 上游返回 401 吊销 token 后，已缓存的条目 ACL 立即失效。
func TestBatch2D_RA04_StreamItemACLEnforcement(t *testing.T) {
	ctx := context.Background()
	var restrictedUpstreamHits atomic.Int32
	var alicePlaybackChecks atomic.Int32
	var aliceRevoked atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
		if tok == "" {
			tok = strings.TrimSpace(r.URL.Query().Get("api_key"))
		}
		if r.URL.Path == "/emby/Users/bob/Items/pubItem" && tok == "bob-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Id":"pubItem","Name":"Public Movie","Type":"Movie","Path":"/local/Public.mkv"}`))
			return
		}
		if r.URL.Path == "/emby/Users/alice/Items/pubItem" && tok == "alice-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Id":"pubItem","Name":"Public Movie","Type":"Movie","Path":"/local/Public.mkv"}`))
			return
		}
		if strings.Contains(r.URL.Path, "restrictedItem") {
			restrictedUpstreamHits.Add(1)
			if tok == "alice-token" {
				if aliceRevoked.Load() {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if strings.HasSuffix(strings.ToLower(r.URL.Path), "/playbackinfo") {
					alicePlaybackChecks.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"MediaSources":[{"Id":"ms_secret","Path":"/strm/Restricted/Secret (2024).strm"}]}`))
					return
				}
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"title":"Forbidden"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	store := newStubStrmStore()
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/Restricted/Secret (2024).strm",
		MediaRelPath: "Restricted/Secret (2024).mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-secret-xyz",
		PickCode:     "secret-pick-xyz",
		CloudPath:    "/media/Restricted/Secret (2024).mkv",
	}); err != nil {
		t.Fatal(err)
	}

	var resolveCalls atomic.Int32
	resolver := &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
		resolveCalls.Add(1)
		return &domain.CloudDirectLink{
			URL:       "https://cdn.example.com/direct/" + req.PickCode + ".mkv",
			FileSize:  999999,
			ExpiresAt: time.Now().Add(time.Hour),
		}, nil
	}}
	p, err := NewProxy(Config{
		ServerType:    "emby",
		ListenAddr:    "127.0.0.1:0",
		UpstreamURL:   upstream.URL,
		SigningSecret: "batch2d-ra04-secret",
		CloudResolver: resolver,
		StrmStore:     store,
		MediaReader: &batch2DMediaReader{fn: func(_ context.Context, _, itemID string) (*domain.MediaServerItemMeta, error) {
			if itemID == "restrictedItem" {
				return &domain.MediaServerItemMeta{
					ServerName: "emby",
					ItemID:     "restrictedItem",
					Path:       "/strm/Restricted/Secret (2024).strm",
				}, nil
			}
			return nil, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// 预置通道 2 内存映射（模拟管理员预热场景），验证 Bob 也不能借通道 2 越权
	p.saveSourceMapping(itemSourceMapping{
		ItemID:        "restrictedItem",
		MediaSourceID: "ms_secret",
		StorageSlug:   "u115",
		PickCode:      "secret-pick-xyz",
		StrmPath:      "/strm/Restricted/Secret (2024).strm",
		CloudPath:     "/media/Restricted/Secret (2024).mkv",
		UpdatedAt:     time.Now(),
	})

	// 1. Bob 访问公开条目 pubItem 返回 200
	reqPub := httptest.NewRequest(http.MethodGet, "/emby/Users/bob/Items/pubItem", nil)
	reqPub.Header.Set("X-Emby-Token", "bob-token")
	rwPub := httptest.NewRecorder()
	p.ServeHTTP(rwPub, reqPub)
	if rwPub.Code != http.StatusOK {
		t.Fatalf("pubItem 期望 200，实际=%d", rwPub.Code)
	}

	// 2. Bob 携带同一 token 直接请求受限条目 restrictedItem stream -> 必须返回 403 且绝不解析云盘直链
	hitsBeforeBob := restrictedUpstreamHits.Load()
	bobReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/restrictedItem/stream.mkv", nil)
	bobReq.Header.Set("X-Emby-Token", "bob-token")
	rwBob := httptest.NewRecorder()
	p.ServeHTTP(rwBob, bobReq)
	if rwBob.Code != http.StatusForbidden {
		t.Fatalf("Bob 越权请求受限条目期望 403，实际 code=%d loc=%q", rwBob.Code, rwBob.Header().Get("Location"))
	}
	if restrictedUpstreamHits.Load() <= hitsBeforeBob {
		t.Fatalf("Bob 请求受限条目必须经上游校验 ACL，实际 delta=%d", restrictedUpstreamHits.Load()-hitsBeforeBob)
	}
	if resolveCalls.Load() != 0 {
		t.Fatalf("越权请求绝不能触发云盘直链解析，实际 calls=%d", resolveCalls.Load())
	}

	// 3. 合法有权用户 Alice 建立已认证会话后直接请求 restrictedItem stream -> 首次经轻量 ACL 核验放行 302，二次请求 0 次回源直接命中缓存 302
	reqAlicePub := httptest.NewRequest(http.MethodGet, "/emby/Users/alice/Items/pubItem", nil)
	reqAlicePub.Header.Set("X-Emby-Token", "alice-token")
	rwAlicePub := httptest.NewRecorder()
	p.ServeHTTP(rwAlicePub, reqAlicePub)
	if rwAlicePub.Code != http.StatusOK {
		t.Fatalf("Alice pubItem 期望 200，实际=%d", rwAlicePub.Code)
	}
	for i := 0; i < 2; i++ {
		aliceReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/restrictedItem/stream.mkv", nil)
		aliceReq.Header.Set("X-Emby-Token", "alice-token")
		rwAlice := httptest.NewRecorder()
		p.ServeHTTP(rwAlice, aliceReq)
		if rwAlice.Code != http.StatusFound || !strings.Contains(rwAlice.Header().Get("Location"), "secret-pick-xyz") {
			t.Fatalf("Alice 第 %d 次合法请求期望 302，实际 code=%d loc=%q", i+1, rwAlice.Code, rwAlice.Header().Get("Location"))
		}
	}
	if alicePlaybackChecks.Load() != 1 {
		t.Fatalf("Alice 两次连续播放仅应执行 1 次轻量 ACL 核验，实际=%d", alicePlaybackChecks.Load())
	}

	// 4. 模拟 Alice token 在上游被吊销（返回 401）后，再次请求受限条目不得继续放行（直接回源上游拒绝）
	aliceRevoked.Store(true)
	reqDetailRevoked := httptest.NewRequest(http.MethodGet, "/emby/Users/alice/Items/restrictedItem", nil)
	reqDetailRevoked.Header.Set("X-Emby-Token", "alice-token")
	rwRevoked := httptest.NewRecorder()
	p.ServeHTTP(rwRevoked, reqDetailRevoked)
	if rwRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("吊销后的 detail 期望 401，实际=%d", rwRevoked.Code)
	}
	aliceAfterRevoke := httptest.NewRequest(http.MethodGet, "/emby/Videos/restrictedItem/stream.mkv", nil)
	aliceAfterRevoke.Header.Set("X-Emby-Token", "alice-token")
	rwAfter := httptest.NewRecorder()
	p.ServeHTTP(rwAfter, aliceAfterRevoke)
	if rwAfter.Code != http.StatusUnauthorized {
		t.Fatalf("吊销 token 后 stream 应返回 401，实际 code=%d loc=%q", rwAfter.Code, rwAfter.Header().Get("Location"))
	}
}

// TestBatch2D_H20R0604_PlaybackInfoRelPathScopedIdentity 验证 H20-R06-04：
// 跨云同相对路径（u115 已 ready vs u139 未探测）与同云洗版（pc_old 已 ready vs pc_new 未探测）均不得按 media_rel_path 串轨，
// 绝不误阻断 ffprobe，也不得覆盖新文件的 Size / Content-Length。
func TestBatch2D_H20R0604_PlaybackInfoRelPathScopedIdentity(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "h20_r06_04.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	const sharedRelPath = "Movies/Avatar (2009)/Avatar.mkv"

	// u115 已就绪的 1080p 旧版缓存（5GB）
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/u115/Movies/Avatar (2009)/Avatar.strm",
		MediaRelPath: sharedRelPath,
		StorageSlug:  "u115",
		RemoteFileID: "fid_115_old",
		PickCode:     "pc_115_old",
		CloudPath:    "/media/u115/Movies/Avatar (2009)/Avatar.mkv",
		FileSize:     5_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "u115",
		MediaKey:     "pc_115_old",
		MediaRelPath: sharedRelPath,
		PickCode:     "pc_115_old",
		FileSize:     5_000_000_000,
		Container:    "mp4",
		RuntimeTicks: 1000,
		ProbeStatus:  "ready",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: "h264", Width: 1920, Height: 1080, IsDefault: true},
			{Index: 1, Type: "Audio", Codec: "aac", Language: "eng", Channels: 2, IsDefault: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// u139 新增同相对路径 4K 版本（42GB，未探测）
	const u139StrmPath = "/strm/u139/Movies/Avatar (2009)/Avatar.strm"
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u139StrmPath,
		MediaRelPath: sharedRelPath,
		StorageSlug:  "u139",
		RemoteFileID: "fid_139_4k",
		CloudPath:    "/media/u139/Movies/Avatar (2009)/Avatar.mkv",
		FileSize:     42_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}

	// u115 同云洗版新版本（pc_115_new，30GB，未探测）
	const u115WashStrmPath = "/strm/u115_wash/Movies/Avatar (2009)/Avatar.strm"
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u115WashStrmPath,
		MediaRelPath: sharedRelPath,
		StorageSlug:  "u115",
		RemoteFileID: "fid_115_new",
		PickCode:     "pc_115_new",
		CloudPath:    "/media/u115/Movies/Avatar (2009)/Avatar.4K.mkv",
		FileSize:     30_000_000_000,
	}); err != nil {
		t.Fatal(err)
	}

	var lastAutoOpen string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAutoOpen = r.URL.Query().Get("AutoOpenLiveStream")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/Items/item_u139/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{
					"Id":                   "ms_u139",
					"Path":                 u139StrmPath,
					"SupportsDirectPlay":   true,
					"SupportsDirectStream": true,
				}},
			})
		case "/Items/item_u115_wash/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{
					"Id":                   "ms_u115_wash",
					"Path":                 u115WashStrmPath,
					"SupportsDirectPlay":   true,
					"SupportsDirectStream": true,
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		Enabled:           true,
		ServerType:        "emby",
		ServerName:        "emby-test",
		UpstreamURL:       upstream.URL,
		SigningSecret:     "batch2d-r06-04-secret",
		BlockFFprobeOnHit: true,
		StrmStore:         d,
		MediaReader: &batch2DMediaReader{fn: func(_ context.Context, _, itemID string) (*domain.MediaServerItemMeta, error) {
			switch itemID {
			case "item_u139":
				return &domain.MediaServerItemMeta{ItemID: "item_u139", MediaSourceID: "ms_u139", Path: u139StrmPath}, nil
			case "item_u115_wash":
				return &domain.MediaServerItemMeta{ItemID: "item_u115_wash", MediaSourceID: "ms_u115_wash", Path: u115WashStrmPath}, nil
			default:
				return nil, nil
			}
		}},
		CloudResolver: &batch2DCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.example.com/ok.mkv", ExpiresAt: time.Now().Add(time.Hour)}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	checkCase := func(name, itemID, msID string, wantSize int64, wantCL string) {
		t.Helper()
		lastAutoOpen = ""
		pbBody := []byte(`{"IsPlayback":true,"MediaSourceId":"` + msID + `"}`)
		req := httptest.NewRequest(http.MethodPost, "/Items/"+itemID+"/PlaybackInfo?IsPlayback=true&AutoOpenLiveStream=true", bytes.NewReader(pbBody))
		req.Header.Set("X-Emby-Token", "tok-test")
		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: PlaybackInfo 状态码异常=%d", name, rr.Code)
		}
		if lastAutoOpen != "true" {
			t.Fatalf("%s: 未探测条目不应误拦 ffprobe，期望 AutoOpenLiveStream=true，实际=%q", name, lastAutoOpen)
		}
		var pbResp struct {
			MediaSources []struct {
				Size            int64  `json:"Size"`
				Container       string `json:"Container"`
				DirectStreamUrl string `json:"DirectStreamUrl"`
			} `json:"MediaSources"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &pbResp); err != nil || len(pbResp.MediaSources) != 1 {
			t.Fatalf("%s: 解析 PlaybackInfo 失败: %v", name, err)
		}
		if pbResp.MediaSources[0].Size != wantSize {
			t.Fatalf("%s: 期望 Size=%d，实际=%d（可能被旧/异云缓存污染）", name, wantSize, pbResp.MediaSources[0].Size)
		}
		headRR := httptest.NewRecorder()
		proxy.ServeHTTP(headRR, httptest.NewRequest(http.MethodHead, pbResp.MediaSources[0].DirectStreamUrl, nil))
		if headRR.Code != http.StatusOK || headRR.Header().Get("Content-Length") != wantCL {
			t.Fatalf("%s: HEAD Content-Length 期望 %s，实际 code=%d len=%q", name, wantCL, headRR.Code, headRR.Header().Get("Content-Length"))
		}
	}

	checkCase("cross_cloud_u139", "item_u139", "ms_u139", 42_000_000_000, "42000000000")
	checkCase("same_cloud_wash_u115", "item_u115_wash", "ms_u115_wash", 30_000_000_000, "30000000000")
}

// TestBatch2D_H20R0605_LinkCacheBgRefreshRespectsInvalidate 验证 H20-R06-05：
// 提前续期窗口启动的后台 bgRefreshSF 在途期间若目标被 Invalidate 驱逐，
// 延迟返回的旧直链绝不可复活写回缓存，下次请求必须 MISS 回源获取新直链。
func TestBatch2D_H20R0605_LinkCacheBgRefreshRespectsInvalidate(t *testing.T) {
	ctx := context.Background()

	var callCount atomic.Int32
	bgStarted := make(chan struct{})
	releaseBg := make(chan struct{})
	bgFinished := make(chan struct{})
	var closeStartedOnce sync.Once

	resolver := &batch2DCloudResolver{fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
		n := callCount.Add(1)
		if n == 1 {
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.com/old_v1.mkv",
				PickCode:  req.PickCode,
				ExpiresAt: time.Now().Add(120*time.Second + 40*time.Millisecond),
			}, nil
		}
		if n == 2 {
			closeStartedOnce.Do(func() { close(bgStarted) })
			<-releaseBg
			defer close(bgFinished)
			// 即使 resolver 忽略 ctx 取消依然返回了旧直链，fetchAndStore 也必须因 invalidated 标记拒绝对缓存写回
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.com/stale_resurrected.mkv",
				PickCode:  req.PickCode,
				ExpiresAt: time.Now().Add(2 * time.Hour),
			}, nil
		}
		return &domain.CloudDirectLink{
			URL:       "https://cdn.example.com/fresh_v3.mkv",
			PickCode:  req.PickCode,
			ExpiresAt: time.Now().Add(2 * time.Hour),
		}, nil
	}}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, &metricsCollector{})
	req := domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc_bg_race",
		CloudPath:   "/media/Movies/Race.mkv",
		UserAgent:   "Infuse",
	}

	link1, fromCache1, err := lc.GetOrResolve(ctx, req, "egress")
	if err != nil || fromCache1 || link1.URL != "https://cdn.example.com/old_v1.mkv" {
		t.Fatalf("首次解析异常: link=%+v fromCache=%v err=%v", link1, fromCache1, err)
	}
	time.Sleep(70 * time.Millisecond)

	link2, fromCache2, err := lc.GetOrResolve(ctx, req, "egress")
	if err != nil || !fromCache2 || link2.URL != "https://cdn.example.com/old_v1.mkv" {
		t.Fatalf("二次命中异常: link=%+v fromCache=%v err=%v", link2, fromCache2, err)
	}

	select {
	case <-bgStarted:
	case <-time.After(3 * time.Second):
		close(releaseBg)
		t.Fatal("等待后台 bgRefreshSF 启动超时")
	}

	if removed := lc.Invalidate("pc_bg_race", "/media/Movies/Race.mkv"); removed != 1 {
		close(releaseBg)
		t.Fatalf("期望 Invalidate 清除 1 条记录，实际=%d", removed)
	}

	close(releaseBg)
	select {
	case <-bgFinished:
	case <-time.After(3 * time.Second):
		t.Fatal("等待后台 bgRefreshSF 退出超时")
	}
	time.Sleep(30 * time.Millisecond)

	// 确认旧直链未被复活写回缓存
	key := lc.cacheKey(req, "egress")
	if hit, _, _, ok := lc.lookup(key, time.Now()); ok {
		t.Fatalf("已失效条目被在途 bgRefreshSF 复活写回缓存: %+v", hit)
	}

	// 下次请求必须 MISS 并获取 fresh_v3
	link3, fromCache3, err := lc.GetOrResolve(ctx, req, "egress")
	if err != nil || fromCache3 || link3.URL != "https://cdn.example.com/fresh_v3.mkv" {
		t.Fatalf("期望 MISS 并返回 fresh_v3，实际 link=%+v fromCache=%v err=%v", link3, fromCache3, err)
	}
}
