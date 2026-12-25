package extmodel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestRecC02_SingleflightDetachAndCancelDoesNotTripCircuit(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var predictHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "supports_v2": true, "model_hash": "h1"})
			return
		}
		n := predictHits.Add(1)
		if n == 1 {
			close(entered)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model_hash": "h1",
			"items": []map[string]any{
				{"entities": []map[string]any{{"label": "TITLE", "start": 0, "end": 4, "text": "Dune", "source": "title"}}, "confidence": 0.95},
			},
		})
	}))
	defer srv.Close()

	cli := NewClient(Config{Endpoint: srv.URL, Mode: ModePreferModel, CircuitThreshold: 3})
	// 1. 并发：取消首调用方不应连坐健康等待者
	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var err1, err2 error
	var pred2 *Prediction
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = cli.Predict(ctx1, "Dune.2021.mkv", "")
	}()
	<-entered
	go func() {
		defer wg.Done()
		pred2, err2 = cli.Predict(context.Background(), "Dune.2021.mkv", "")
	}()
	time.Sleep(25 * time.Millisecond)
	cancel1()
	close(release)
	wg.Wait()

	if err1 == nil {
		t.Fatalf("expected canceled caller1 error")
	}
	if err2 != nil || pred2 == nil {
		t.Fatalf("healthy waiter2 must succeed when caller1 cancels, got pred=%+v err=%v", pred2, err2)
	}

	// 2. 连续 3 次本地取消绝不应触发熔断器打开
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "supports_v2": true, "model_hash": "h2"})
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer slowSrv.Close()

	cli2 := NewClient(Config{Endpoint: slowSrv.URL, Mode: ModePreferModel, CircuitThreshold: 3})
	for i := 0; i < 4; i++ {
		c, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, _ = cli2.Predict(c, "SlowTitle-"+string(rune('A'+i)), "")
		cancel()
	}
	if cli2.Metrics().CircuitOpen {
		t.Fatalf("caller context cancellations must not trip extmodel circuit breaker")
	}
}

func TestRecC03_AnchorAndOverlayProtectedAndSeasonEpisodeRefreshed(t *testing.T) {
	eng := metainfo.NewEngine(metainfo.ParseOptions{
		CustomIdentifiers: []string{`EP(\d+) => EP05 {[tmdbid=12345;s=2;e=5]}`},
	})
	pm, err := eng.Parse(context.Background(), "Show EP01 1080p {[tmdbid=12345;s=2;e=5]}.mkv", "", nil, true)
	if err != nil || pm == nil {
		t.Fatalf("parse failed: %v", err)
	}
	// 模型企图把锚定的 S02E05 覆盖为 S01E01
	mergePredictionIntoMedia(pm, &Prediction{
		Protocol:   "tslm_v2",
		Confidence: 0.96,
		Entities: []EntitySpan{
			{Label: "SEASON", Text: "S01", Source: "title"},
			{Label: "EPISODE", Text: "E01", Source: "title"},
		},
	}, true)
	if pm.BeginSeason == nil || *pm.BeginSeason != 2 || pm.BeginEpisode == nil || *pm.BeginEpisode != 5 {
		t.Fatalf("explicit anchor S02E05 must not be overwritten by extmodel: S=%v E=%v", pm.BeginSeason, pm.BeginEpisode)
	}

	// 普通未锁定条目经模型补全季集后必须同步刷新 SeasonEpisode
	plain := &domain.ParsedMedia{Title: "Demo", OrgString: "Demo S03E09"}
	mergePredictionIntoMedia(plain, &Prediction{
		Protocol:   "tslm_v2",
		Confidence: 0.95,
		Entities: []EntitySpan{
			{Label: "SEASON", Text: "S03", Source: "title"},
			{Label: "EPISODE", Text: "E09", Source: "title"},
		},
	}, true)
	if plain.SeasonEpisode != "S03E09" {
		t.Fatalf("SeasonEpisode must be refreshed after merge, got %q", plain.SeasonEpisode)
	}
}

func TestRecC09_UpdateConfigClearsCacheAndKeysIncludeEndpoint(t *testing.T) {
	makeSrv := func(titleOut string, hits *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/capabilities" {
				_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "supports_v2": true})
				return
			}
			hits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"entities": []map[string]any{{"label": "TITLE", "start": 0, "end": len(titleOut), "text": titleOut, "source": "title"}}, "confidence": 0.9},
				},
			})
		}))
	}
	var hitsA, hitsB atomic.Int32
	srvA := makeSrv("AAA", &hitsA)
	defer srvA.Close()
	srvB := makeSrv("AAA", &hitsB)
	defer srvB.Close()

	cli := NewClient(Config{Endpoint: srvA.URL, Mode: ModePreferModel})
	p1, err := cli.Predict(context.Background(), "AAA.mkv", "")
	if err != nil || p1 == nil || hitsA.Load() != 1 {
		t.Fatalf("srvA predict failed: p=%+v err=%v hitsA=%d", p1, err, hitsA.Load())
	}
	cli.UpdateConfig(Config{Endpoint: srvB.URL, Mode: ModePreferModel})
	p2, err := cli.Predict(context.Background(), "AAA.mkv", "")
	if err != nil || p2 == nil || p2.FromCache || hitsB.Load() != 1 {
		t.Fatalf("after UpdateConfig to srvB must not reuse srvA cache: fromCache=%v hitsB=%d err=%v", p2 != nil && p2.FromCache, hitsB.Load(), err)
	}
}

func TestRecC14_AlignRuneSpansRejectsOutOfBoundsAndPicksNearestDuplicate(t *testing.T) {
	spans := alignRuneSpans("Foo Bar Foo", "", []EntitySpan{
		{Label: "TITLE", Start: -5, End: 999, Text: "InjectedFakeTitleNotInSource", Source: "title"},
		{Label: "YEAR", Start: 100, End: 200, Text: "2099", Source: "title"},
		// 重复子串 "Foo" 出现在 0 和 8；偏移 7 离 8 更近，应定位到 8..11 而非 0..3
		{Label: "TITLE", Start: 7, End: 10, Text: "Foo", Source: "title"},
	})
	if len(spans) != 1 {
		t.Fatalf("out-of-bounds forged spans must be dropped, got %+v", spans)
	}
	if spans[0].Start != 8 || spans[0].End != 11 {
		t.Fatalf("duplicate substring must relocate to nearest occurrence 8..11, got %d..%d", spans[0].Start, spans[0].End)
	}
}

func TestRecC15_ValidateEndpointBlocksNonCanonicalLinkLocalIPv4(t *testing.T) {
	blocked := []string{
		"http://169.254.169.254",
		"http://0xa9fea9fe",
		"http://2852039166",
		"http://0251.0376.0251.0376",
		"http://169.254.43518",
		"http://metadata.google.internal",
	}
	for _, ep := range blocked {
		if err := validateEndpoint(ep); err == nil {
			t.Fatalf("expected endpoint %q to be blocked", ep)
		}
	}
}
