package chain

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type raceSubscribeRepo struct {
	mu     sync.Mutex
	nextID int64
	subs   map[int64]*SubscribeRecord
}

func newRaceSubscribeRepo() *raceSubscribeRepo {
	return &raceSubscribeRepo{subs: make(map[int64]*SubscribeRecord)}
}

func (r *raceSubscribeRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.subs[id]; ok {
		cp := *s
		return &cp, nil
	}
	return nil, nil
}

func (r *raceSubscribeRepo) ListActiveSubscribes(ctx context.Context) ([]*SubscribeRecord, error) {
	return r.ListAllSubscribes(ctx)
}

func (r *raceSubscribeRepo) ListAllSubscribes(_ context.Context) ([]*SubscribeRecord, error) {
	// 故意在读取快照后微小让出调度器，放大无锁情况下的并发 TOCTOU 窗口
	r.mu.Lock()
	out := make([]*SubscribeRecord, 0, len(r.subs))
	for _, s := range r.subs {
		cp := *s
		out = append(out, &cp)
	}
	r.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	return out, nil
}

func (r *raceSubscribeRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	cp := *sub
	cp.ID = r.nextID
	r.subs[cp.ID] = &cp
	return cp.ID, nil
}

func (r *raceSubscribeRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sub
	r.subs[cp.ID] = &cp
	return nil
}

func (r *raceSubscribeRepo) ArchiveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.subs, sub.ID)
	return nil
}

func (r *raceSubscribeRepo) RecordDownloadFailure(_ context.Context, _ DownloadFailureRecord) error {
	return nil
}

func (r *raceSubscribeRepo) IsDownloadBlacklisted(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, nil
}

type fixedSeasonsMetaGateway struct{}

func (fixedSeasonsMetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (fixedSeasonsMetaGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (fixedSeasonsMetaGateway) GetMediaDetail(_ context.Context, _, _ string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{
		Title:            "The Last of Us",
		Year:             "2023",
		Type:             mtype,
		TMDBID:           100088,
		NumberOfSeasons:  2,
		NumberOfEpisodes: 16,
		Seasons: map[int][]int{
			1: {1, 2, 3, 4, 5, 6, 7, 8, 9},
			2: {1, 2, 3, 4, 5, 6, 7},
		},
	}, nil
}
func (fixedSeasonsMetaGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}
func (fixedSeasonsMetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}
func (fixedSeasonsMetaGateway) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestBug017_ConcurrentAddSubscribeAtomicDedup(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})

	const workers = 12
	var (
		wg         sync.WaitGroup
		startGate  = make(chan struct{})
		successCnt atomic.Int32
		dupCnt     atomic.Int32
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			id, err := sc.AddSubscribe(ctx, &SubscribeRecord{
				Name:   "黑客帝国",
				Type:   domain.MediaTypeMovie,
				TMDBID: 603,
				State:  "S",
			}, true, false)
			if err == nil && id > 0 {
				successCnt.Add(1)
			} else if err != nil && strings.Contains(err.Error(), "已存在订阅") {
				dupCnt.Add(1)
			} else {
				t.Errorf("非预期的并发订阅结果: id=%d err=%v", id, err)
			}
		}()
	}
	close(startGate)
	wg.Wait()

	if successCnt.Load() != 1 || dupCnt.Load() != workers-1 {
		t.Fatalf("12 路并发创建同一 TMDBID 订阅应仅 1 条成功、11 条防重拦截，实际 success=%d dup=%d", successCnt.Load(), dupCnt.Load())
	}
	all, _ := repo.ListAllSubscribes(ctx)
	if len(all) != 1 {
		t.Fatalf("仓库中应仅存在 1 条订阅，实际=%d", len(all))
	}
	if sc.createMu.ActiveCount() != 0 {
		t.Fatalf("并发完成后防重锁表应自动回收归零，实际活跃键=%d", sc.createMu.ActiveCount())
	}

	// 验证纯片名（无外部 ID）并发防重同样原子生效
	startGate2 := make(chan struct{})
	var nameSucc, nameDup atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate2
			id, err := sc.AddSubscribe(ctx, &SubscribeRecord{
				Name:   "手填冷门番",
				Year:   "2026",
				Type:   domain.MediaTypeTV,
				Season: 1,
			}, true, false)
			if err == nil && id > 0 {
				nameSucc.Add(1)
			} else if err != nil && strings.Contains(err.Error(), "已存在订阅") {
				nameDup.Add(1)
			}
		}()
	}
	close(startGate2)
	wg.Wait()
	if nameSucc.Load() != 1 || nameDup.Load() != 7 {
		t.Fatalf("纯名称 8 路并发防重异常: succ=%d dup=%d", nameSucc.Load(), nameDup.Load())
	}
}

func TestBug006And028_AddSubscribeBoundsAndTMDBSeasonValidation(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	mc := NewMediaChain(nil, fixedSeasonsMetaGateway{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: mc,
	})

	badInputs := []struct {
		name string
		rec  *SubscribeRecord
	}{
		{"unknown_type", &SubscribeRecord{Name: "x", Type: "xxx", TMDBID: 550}},
		{"negative_tmdbid", &SubscribeRecord{Name: "x", Type: domain.MediaTypeMovie, TMDBID: -1}},
		{"negative_bangumiid", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, BangumiID: -5}},
		{"negative_season", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, TMDBID: 100088, Season: -5}},
		{"huge_season_999", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, TMDBID: 100088, Season: 999}},
		{"out_of_tmdb_seasons_50", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, TMDBID: 100088, Season: 50}},
		{"negative_start_ep", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, TMDBID: 100088, Season: 1, StartEpisode: -5}},
		{"negative_total_ep", &SubscribeRecord{Name: "x", Type: domain.MediaTypeTV, TMDBID: 100088, Season: 1, TotalEpisode: -1}},
		{"invalid_state", &SubscribeRecord{Name: "x", Type: domain.MediaTypeMovie, TMDBID: 550, State: "INVALID_STATE"}},
		{"traversal_save_path", &SubscribeRecord{Name: "x", Type: domain.MediaTypeMovie, TMDBID: 550, SavePath: "/../etc"}},
		{"relative_save_path", &SubscribeRecord{Name: "x", Type: domain.MediaTypeMovie, TMDBID: 550, SavePath: "relative/path"}},
	}

	for _, tc := range badInputs {
		id, err := sc.AddSubscribe(ctx, tc.rec, true, false)
		if err == nil || !errors.Is(err, ErrInvalidSubscribeParam) {
			t.Fatalf("%s: 期望返回 ErrInvalidSubscribeParam，实际 id=%d err=%v", tc.name, id, err)
		}
	}

	// 验证合法第 1 季正常填充 9 集
	validID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "The Last of Us",
		Type:   domain.MediaTypeTV,
		TMDBID: 100088,
		Season: 1,
	}, true, false)
	if err != nil || validID <= 0 {
		t.Fatalf("合法第 1 季创建失败: id=%d err=%v", validID, err)
	}
	saved, _ := repo.GetSubscribe(ctx, validID)
	if saved.TotalEpisode != 9 || saved.LackEpisode != 9 {
		t.Fatalf("第 1 季集数计算异常: total=%d lack=%d", saved.TotalEpisode, saved.LackEpisode)
	}
}
