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

func TestExtModelV2CapabilitiesBatchRuneAlignmentAndCache(t *testing.T) {
	var v2Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":        "2.1.0",
				"protocol":       "v2",
				"model_hash":     "hash-v2-abc",
				"supports_v2":    true,
				"max_batch_size": 32,
			})
		case "/api/v2/predict/batch":
			v2Calls.Add(1)
			var req struct {
				Items []struct {
					Title    string `json:"title"`
					Subtitle string `json:"subtitle"`
				} `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			respItems := make([]map[string]any, len(req.Items))
			for i, it := range req.Items {
				// 测试含 Emoji + 中文的多字节字符的 []rune 码点偏移精确切片
				runes := []rune(it.Title)
				end := len(runes)
				if end > 5 {
					end = 5
				}
				respItems[i] = map[string]any{
					"confidence": 0.96,
					"entities": []map[string]any{
						{"label": "CN_TITLE", "start": 2, "end": end, "confidence": 0.97, "source": "title"},
						{"label": "SEASON", "start": 0, "end": 0, "text": "S02", "confidence": 0.95, "source": "title"},
						{"label": "EPISODE", "start": 0, "end": 0, "text": "E07", "confidence": 0.95, "source": "title"},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_hash": "hash-v2-abc",
				"items":      respItems,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(Config{
		Endpoint:    srv.URL,
		BearerToken: "test-secret",
		Mode:        ModePreferModel,
		Timeout:     2 * time.Second,
	})

	caps, err := client.ProbeCapabilities(context.Background())
	if err != nil || !caps.SupportsV2 || caps.ModelHash != "hash-v2-abc" {
		t.Fatalf("Capabilities 探测失败: err=%v caps=%+v", err, caps)
	}

	// 含 Emoji (🔥 = 4 字节 1 rune) + 空格 + 中文（葬送的 = 3 rune）-> runes[2:5] == "葬送的"
	titleWithEmoji := "🔥 葬送的芙莉莲 2023"
	pred, err := client.Predict(context.Background(), titleWithEmoji, "")
	if err != nil {
		t.Fatalf("Predict v2 失败: %v", err)
	}
	if pred.Protocol != "tslm_v2" || pred.Entities[0].Text != "葬送的" {
		t.Fatalf("[]rune 偏移切片错位: got %+v", pred.Entities)
	}

	// 二次相同输入必须命中 (sha1, model_hash) 缓存，不发 HTTP 请求
	pred2, err := client.Predict(context.Background(), titleWithEmoji, "")
	if err != nil || !pred2.FromCache {
		t.Fatalf("第二次请求未命中缓存: err=%v pred=%+v", err, pred2)
	}
	if v2Calls.Load() != 1 {
		t.Fatalf("缓存命中不应重复请求上游, calls=%d", v2Calls.Load())
	}

	// 验证 singleflight 并发去重（16 协程同时查询同一未缓存新标题 -> 仅 1 次上游 HTTP）
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = client.Predict(context.Background(), "🌟 进击的巨人 2013", "")
		}()
	}
	wg.Wait()
	if v2Calls.Load() != 2 {
		t.Fatalf("singleflight 未合并并发请求: want 2 total calls, got %d", v2Calls.Load())
	}
}

func TestExtModelV1FallbackAndFiveModes(t *testing.T) {
	var v1Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			w.WriteHeader(http.StatusNotFound) // 触发降级 v1
		case "/api/predict":
			v1Calls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entities": []map[string]any{
					{"label": "CN_TITLE", "text": "模型覆盖标题", "confidence": 0.96, "source": "title"},
					{"label": "YEAR", "text": "2025", "confidence": 0.95, "source": "title"},
					{"label": "SEASON", "text": "S03", "confidence": 0.94, "source": "title"},
					{"label": "EPISODE", "text": "E11", "confidence": 0.94, "source": "title"},
				},
				"confidence": 0.95,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	neolex := metainfo.NewEngine(metainfo.ParseOptions{})

	// 1. ModeOff: 零 HTTP 请求
	cOff := NewClient(Config{Endpoint: srv.URL, Mode: ModeOff})
	hOff := NewHybridRecognizer(neolex, cOff)
	pmOff, err := hOff.Parse(context.Background(), "1917", "", nil, false)
	if err != nil || pmOff.SourceEngine != "neolex_v2" || v1Calls.Load() != 0 {
		t.Fatalf("ModeOff 不应请求模型: err=%v engine=%q calls=%d", err, pmOff.SourceEngine, v1Calls.Load())
	}

	// 2. ModeIngestAndFallback: 对高置信度标准标题不触发外置模型；对低置信歧义标题（纯数字 "1917"）触发 v1 兜底
	cFb := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, ConfidenceThreshold: 0.85})
	hFb := NewHybridRecognizer(neolex, cFb)
	pmHigh, _ := hFb.Parse(context.Background(), "Breaking.Bad.S01E01.1080p.BluRay.x264-GROUP", "", nil, false)
	if pmHigh.SourceEngine != "neolex_v2" || v1Calls.Load() != 0 {
		t.Fatalf("高置信标题不应触发 fallback: engine=%q calls=%d", pmHigh.SourceEngine, v1Calls.Load())
	}
	pmLow, _ := hFb.Parse(context.Background(), "1917", "", nil, false)
	if pmLow.CNName != "模型覆盖标题" || pmLow.SourceEngine != "hybrid" {
		t.Fatalf("低置信标题应触发 v1 兜底融合: %+v", pmLow)
	}

	// 3. ModeShadowCompare: 绝不改变线上返回结果，但后台记录 ShadowDiffs
	cShadow := NewClient(Config{Endpoint: srv.URL, Mode: ModeShadowCompare})
	hShadow := NewHybridRecognizer(neolex, cShadow)
	pmSh, err := hShadow.Parse(context.Background(), "Breaking.Bad.S01E01.1080p.BluRay.x264-GROUP", "", nil, false)
	if err != nil || pmSh.SourceEngine != "neolex_v2" || pmSh.CNName == "模型覆盖标题" {
		t.Fatalf("shadow_compare 严禁污染线上结果: %+v", pmSh)
	}
	// 等待异步 shadow 协程落盘
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cShadow.Metrics().ShadowCompared > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cShadow.Metrics().ShadowDiffs == 0 || len(cShadow.ShadowDiffs()) == 0 {
		t.Fatalf("shadow_compare 应记录 Diff 指标: %+v", cShadow.Metrics())
	}

	// 4. ModeBatchAll: ParseBatch 走批量模型
	cBatch := NewClient(Config{Endpoint: srv.URL, Mode: ModeBatchAll})
	hBatch := NewHybridRecognizer(neolex, cBatch)
	batchRes, err := hBatch.ParseBatch(context.Background(), []domain.RecognizeInput{
		{Title: "Movie.A.2024.1080p"},
		{Title: "Movie.B.2024.1080p"},
	})
	if err != nil || len(batchRes) != 2 || batchRes[0].CNName != "模型覆盖标题" {
		t.Fatalf("batch_all 批量预测异常: err=%v res=%+v", err, batchRes)
	}
}

func TestExtModelCircuitBreakerTripsAndRecovers(t *testing.T) {
	var failMode atomic.Bool
	failMode.Store(true)
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/capabilities" {
			_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "supports_v2": true, "model_hash": "cb-v2"})
			return
		}
		hits.Add(1)
		if failMode.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model_hash": "cb-v2",
			"items": []map[string]any{{
				"confidence": 0.95,
				"entities":   []map[string]any{{"label": "CN_TITLE", "text": "熔断恢复成功", "confidence": 0.95, "source": "title"}},
			}},
		})
	}))
	defer srv.Close()

	client := NewClient(Config{
		Endpoint:         srv.URL,
		Mode:             ModePreferModel,
		CircuitThreshold: 3,
		CircuitCooldown:  120 * time.Millisecond,
	})
	neolex := metainfo.NewEngine(metainfo.ParseOptions{})
	hybrid := NewHybridRecognizer(neolex, client)

	// 连续 3 次 500 触发熔断，HybridRecognizer 全程无感退回 NeoLex v2 且不报错
	for i := 0; i < 3; i++ {
		pm, err := hybrid.Parse(context.Background(), "Dune.2021.2160p.WEB-DL.H265-GRP", "", nil, false)
		if err != nil || pm.SourceEngine != "neolex_v2" || pm.ENName != "Dune" {
			t.Fatalf("模型故障期间应无感退回 NeoLex v2: err=%v pm=%+v", err, pm)
		}
	}
	if !client.Metrics().CircuitOpen {
		t.Fatalf("连续 3 次失败后熔断器应开启")
	}

	// 熔断开启期内直接拒绝 HTTP 调用（hits 不增长）
	hitsBefore := hits.Load()
	_, err := client.Predict(context.Background(), "New.Title.2025", "")
	if err != ErrCircuitOpen || hits.Load() != hitsBefore {
		t.Fatalf("熔断开启期间不应放行上游 HTTP: err=%v before=%d after=%d", err, hitsBefore, hits.Load())
	}

	// 等待冷却后恢复服务，验证自动恢复
	failMode.Store(false)
	time.Sleep(150 * time.Millisecond)
	pmRec, err := hybrid.Parse(context.Background(), "Recovered.Title.2025.1080p", "", nil, false)
	if err != nil || pmRec.CNName != "熔断恢复成功" || client.Metrics().CircuitOpen {
		t.Fatalf("冷却后应自动恢复外置模型: err=%v pm=%+v metrics=%+v", err, pmRec, client.Metrics())
	}
}

func TestProbeCapabilitiesRejects404FalsePositiveAndNonTSLM(t *testing.T) {
	t.Run("404 on both capabilities and predict (e.g. OpenAI proxy) must fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid URL"}}`))
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		caps, err := client.ProbeCapabilities(context.Background())
		if err == nil || caps != nil {
			t.Fatalf("任意 404 路由严禁假连通: err=%v caps=%+v", err, caps)
		}
		if client.Metrics().Failures != 1 {
			t.Fatalf("探测失败应记录失败次数, got %d", client.Metrics().Failures)
		}
	})

	t.Run("404 capabilities with non-TSLM 200 JSON on predict must fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/capabilities" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{}, "error": "not tslm"})
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		if caps, err := client.ProbeCapabilities(context.Background()); err == nil || caps != nil {
			t.Fatalf("非 TSLM JSON 响应严禁通过探活: err=%v caps=%+v", err, caps)
		}
	})

	t.Run("200 non-TSLM JSON on capabilities must fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		if caps, err := client.ProbeCapabilities(context.Background()); err == nil || caps != nil {
			t.Fatalf("缺少 TSLM 能力字段的 200 JSON 严禁通过探活: err=%v caps=%+v", err, caps)
		}
	})

	t.Run("valid v1 server (404 capabilities + valid predict) succeeds with version v1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/capabilities":
				w.WriteHeader(http.StatusNotFound)
			case "/api/predict":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"entities":   []any{},
					"model_hash": "v1-real-hash",
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		caps, err := client.ProbeCapabilities(context.Background())
		if err != nil || caps == nil {
			t.Fatalf("有效 TSLM v1 服务应探测成功: err=%v caps=%+v", err, caps)
		}
		if caps.Version != "v1" || caps.Protocol != "v1" || caps.ModelHash != "v1-real-hash" || caps.SupportsV2 {
			t.Fatalf("TSLM v1 探测元数据异常: %+v", caps)
		}
	})

	t.Run("valid v1 server returning results without model_hash defaults to v1-default", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/capabilities" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		caps, err := client.ProbeCapabilities(context.Background())
		if err != nil || caps == nil || caps.Version != "v1" || caps.Protocol != "v1" || caps.ModelHash != "v1-default" {
			t.Fatalf("TSLM v1 results 格式探测失败: err=%v caps=%+v", err, caps)
		}
	})

	t.Run("404 capabilities + generic results array without entity label must fail", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/capabilities" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 1, "name": "not-an-entity"}},
			})
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		if caps, err := client.ProbeCapabilities(context.Background()); err == nil || caps != nil {
			t.Fatalf("非实体对象数组严禁通过 v1 探活: err=%v caps=%+v", err, caps)
		}
	})

	t.Run("404 capabilities + 401 predict returns auth error instead of invalid service", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/capabilities" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		_, err := client.ProbeCapabilities(context.Background())
		if err == nil || !containsAll(err.Error(), "鉴权失败", "401") {
			t.Fatalf("401 应返回鉴权失败提示, got: %v", err)
		}
	})

	t.Run("redirect 302 is rejected and not followed", func(t *testing.T) {
		var redirectedHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				redirectedHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "supports_v2": true})
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusFound)
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, BearerToken: "secret", Mode: ModeIngestAndFallback, Timeout: 2 * time.Second})
		if caps, err := client.ProbeCapabilities(context.Background()); err == nil || caps != nil {
			t.Fatalf("302 重定向严禁通过探活: err=%v caps=%+v", err, caps)
		}
		if redirectedHits.Load() != 0 {
			t.Fatalf("不应跟随 302 重定向, hits=%d", redirectedHits.Load())
		}
	})

	t.Run("protocol v2 without supports_v2 still enables v2 batch routing", func(t *testing.T) {
		var v2Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/capabilities":
				_ = json.NewEncoder(w).Encode(map[string]any{"protocol": "v2", "version": "v2.0.0", "model_hash": "h2"})
			case "/api/v2/predict/batch":
				v2Hits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model_hash": "h2",
					"items":      []map[string]any{{"confidence": 0.9, "entities": []any{}}},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := NewClient(Config{Endpoint: srv.URL, Mode: ModePreferModel, Timeout: 2 * time.Second})
		caps, err := client.ProbeCapabilities(context.Background())
		if err != nil || !caps.SupportsV2 {
			t.Fatalf("protocol=v2 应自动开启 SupportsV2: err=%v caps=%+v", err, caps)
		}
		if _, err := client.Predict(context.Background(), "Dune.2021.1080p", ""); err != nil || v2Hits.Load() != 1 {
			t.Fatalf("应走 v2 批量接口: err=%v v2Hits=%d", err, v2Hits.Load())
		}
	})

	t.Run("invalid/metadata/query/fragment endpoints are rejected before dialing", func(t *testing.T) {
		badEndpoints := []string{
			"ftp://127.0.0.1:8765",
			"http://169.254.169.254/latest/meta-data",
			"http://metadata.google.internal",
			"http://127.0.0.1:8765?api_key=secret",
			"http://127.0.0.1:8765#frag",
			"http://user:pass@127.0.0.1:8765",
		}
		for _, ep := range badEndpoints {
			client := NewClient(Config{Endpoint: ep, Mode: ModeIngestAndFallback})
			if _, err := client.ProbeCapabilities(context.Background()); err == nil {
				t.Fatalf("非法网关地址应被拒绝: %q", ep)
			}
		}
	})

	t.Run("ensureCapabilities singleflight dedup and single failure per Predict/PredictBatch", func(t *testing.T) {
		var capHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/capabilities" {
				capHits.Add(1)
				time.Sleep(25 * time.Millisecond)
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		client := NewClient(Config{
			Endpoint:         srv.URL,
			Mode:             ModePreferModel,
			CircuitThreshold: 3,
			Timeout:          2 * time.Second,
		})

		// 1. 冷启动 12 并发 Predict 只触发 1 次探活且仅计 1 次失败
		var wg sync.WaitGroup
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = client.Predict(context.Background(), "Title.A.2024", "")
			}()
		}
		wg.Wait()
		if capHits.Load() != 1 || client.Metrics().Failures != 1 || client.Metrics().CircuitOpen {
			t.Fatalf("并发冷启动探活应 singleflight 去重并仅计 1 次失败: capHits=%d metrics=%+v", capHits.Load(), client.Metrics())
		}

		// 2. 单次 PredictBatch 仅计第 2 次失败（不提前击穿 3 次熔断）
		_, err := client.PredictBatch(context.Background(), []domain.RecognizeInput{
			{Title: "Movie.1.2024"},
			{Title: "Movie.2.2024"},
		})
		if err == nil || client.Metrics().Failures != 2 || client.Metrics().CircuitOpen {
			t.Fatalf("单次 PredictBatch 探活失败应仅计 1 次失败: err=%v metrics=%+v", err, client.Metrics())
		}

		// 3. 第 3 次失败后熔断器精准开启
		_, err = client.Predict(context.Background(), "Title.B.2024", "")
		if err == nil || client.Metrics().Failures != 3 || !client.Metrics().CircuitOpen {
			t.Fatalf("第 3 次失败后应精准开启熔断: err=%v metrics=%+v", err, client.Metrics())
		}
	})
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && !containsStr(s, sub) {
			return false
		}
	}
	return true
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
