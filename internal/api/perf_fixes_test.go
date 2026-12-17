package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandleGetSettingsBatchSecurityAndParity(t *testing.T) {
	srv, database, _, cleanup := newAuditSecServer(t, "batch_api_tok_123", nil, nil, nil)
	defer cleanup()

	ctx := context.Background()
	if err := database.SetConfig(ctx, "Downloaders", []map[string]any{
		{"name": "qB", "type": "qbittorrent", "config": map[string]any{"host": "http://qb:8080", "password": "secret-qb-password"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "CustomIdentifiers", []string{"foo => bar"}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwtTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	// 1. 交互式超管 reveal=1 可一次读取多个配置键原文（含存在的列表、规则与缺失键）
	req := mustNewReq(t, http.MethodGet, ts.URL+"/api/v1/system/settings/batch?keys=Downloaders,CustomIdentifiers,MissingKey&reveal=1", nil, map[string]string{
		"Authorization": "Bearer " + jwtTok,
	})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("期望 batch 返回 200，实际=%d", resp.StatusCode)
	}
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Values map[string]any `json:"values"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	dls, ok := body.Data.Values["Downloaders"].([]any)
	if !ok || len(dls) != 1 {
		t.Fatalf("Downloaders 回显异常: %+v", body.Data.Values)
	}
	dlCfg := dls[0].(map[string]any)["config"].(map[string]any)
	if dlCfg["password"] != "secret-qb-password" {
		t.Fatalf("reveal=1 应返回原文密码，实际=%v", dlCfg["password"])
	}
	if ci, ok := body.Data.Values["CustomIdentifiers"].([]any); !ok || len(ci) != 1 || ci[0] != "foo => bar" {
		t.Fatalf("CustomIdentifiers 回显异常: %+v", body.Data.Values["CustomIdentifiers"])
	}
	if v, exists := body.Data.Values["MissingKey"]; !exists || v != nil {
		t.Fatalf("MissingKey 应显式返回 key 且值为 nil: exists=%v val=%v", exists, v)
	}

	// 2. 不带 reveal 时密码字段必须自动脱敏
	reqMasked := mustNewReq(t, http.MethodGet, ts.URL+"/api/v1/system/settings/batch?keys=Downloaders", nil, map[string]string{
		"Authorization": "Bearer " + jwtTok,
	})
	respMasked, err := http.DefaultClient.Do(reqMasked)
	if err != nil {
		t.Fatal(err)
	}
	defer respMasked.Body.Close()
	if respMasked.StatusCode != http.StatusOK {
		t.Fatalf("期望脱敏 batch 返回 200，实际=%d", respMasked.StatusCode)
	}
	var bodyMasked struct {
		Data struct {
			Values map[string]any `json:"values"`
		} `json:"data"`
	}
	if err := json.NewDecoder(respMasked.Body).Decode(&bodyMasked); err != nil {
		t.Fatal(err)
	}
	maskedCfg := bodyMasked.Data.Values["Downloaders"].([]any)[0].(map[string]any)["config"].(map[string]any)
	if maskedCfg["password"] == "secret-qb-password" {
		t.Fatalf("未传 reveal 时 batch 不得暴露明文密码")
	}

	// 3. 非交互式 API_TOKEN 读取凭证配置必须 403，且黑名单安全配置必须 403
	reqTokenForbidden := mustNewReq(t, http.MethodGet, ts.URL+"/api/v1/system/settings/batch?keys=Downloaders&apikey=batch_api_tok_123", nil, nil)
	respTF, err := http.DefaultClient.Do(reqTokenForbidden)
	if err != nil {
		t.Fatal(err)
	}
	respTF.Body.Close()
	if respTF.StatusCode != http.StatusForbidden {
		t.Fatalf("API_TOKEN 批量读取 Downloaders 必须返回 403，实际=%d", respTF.StatusCode)
	}

	reqSensitive := mustNewReq(t, http.MethodGet, ts.URL+"/api/v1/system/settings/batch?keys=SECRET_KEY", nil, map[string]string{
		"Authorization": "Bearer " + jwtTok,
	})
	respSens, err := http.DefaultClient.Do(reqSensitive)
	if err != nil {
		t.Fatal(err)
	}
	respSens.Body.Close()
	if respSens.StatusCode != http.StatusForbidden {
		t.Fatalf("批量读取敏感安全键 SECRET_KEY 必须返回 403，实际=%d", respSens.StatusCode)
	}
}

func TestHandleSystemImageProxySingleflightAndCache(t *testing.T) {
	srv, _, _, cleanup := newAuditSecServer(t, "img_sf_tok", map[string]string{
		"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": `["127.0.0.1/32"]`,
	}, nil, nil)
	defer cleanup()
	t.Cleanup(func() { srv.ClearRuntimeCaches() })

	var upstreamHits atomic.Int32
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	var closeGateOnce sync.Once
	releaseGate := func() { closeGateOnce.Do(func() { close(gate) }) }
	t.Cleanup(releaseGate)

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNG_SINGLEFLIGHT_OK"))
	}))
	defer imgSrv.Close()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwtTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	targetURL := imgSrv.URL + "/poster-sf-" + time.Now().Format("150405.000000000") + ".png"
	proxyURL := ts.URL + "/api/v1/system/img/0?imgurl=" + url.QueryEscape(targetURL)

	const concurrency = 6
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, proxyURL, nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("Authorization", "Bearer "+jwtTok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rerr != nil {
				errCh <- rerr
				return
			}
			if resp.StatusCode != http.StatusOK || string(body) != "PNG_SINGLEFLIGHT_OK" {
				errCh <- fmt.Errorf("unexpected status=%d body=%q", resp.StatusCode, string(body))
			}
		}()
	}
	// 确定性等待首请求进入上游处理，再短暂让其余并发方挂到 singleflight 上
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		releaseGate()
		t.Fatalf("等待图片代理首请求进入上游超时")
	}
	time.Sleep(20 * time.Millisecond)
	releaseGate()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发图片代理请求失败: %v", err)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("期望 6 路并发图片代理经 singleflight 仅回源 1 次，实际=%d", upstreamHits.Load())
	}

	// 再次请求应命中内存热缓存且不回源，带匹配 ETag 时返回 304
	req2 := mustNewReq(t, http.MethodGet, proxyURL, nil, map[string]string{"Authorization": "Bearer " + jwtTok})
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	etag := resp2.Header.Get("ETag")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "PNG_SINGLEFLIGHT_OK" || upstreamHits.Load() != 1 || etag == "" {
		t.Fatalf("热缓存命中异常: status=%d body=%q hits=%d etag=%q", resp2.StatusCode, string(body2), upstreamHits.Load(), etag)
	}

	req304 := mustNewReq(t, http.MethodGet, proxyURL, nil, map[string]string{
		"Authorization": "Bearer " + jwtTok,
		"If-None-Match": etag,
	})
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified || upstreamHits.Load() != 1 {
		t.Fatalf("期望 ETag 命中返回 304 且不回源，实际 status=%d hits=%d", resp304.StatusCode, upstreamHits.Load())
	}

	// 验证缺失的带哈希 /assets/* 路径返回 404 而非 200 index.html（避免 SW CacheFirst 缓存毒化）
	missingAssetResp, err := http.Get(ts.URL + "/assets/nonexistent-chunk-abc123.js")
	if err != nil {
		t.Fatal(err)
	}
	missingAssetResp.Body.Close()
	if missingAssetResp.StatusCode != http.StatusNotFound {
		t.Fatalf("缺失的 /assets/* 路径必须返回 404，实际=%d", missingAssetResp.StatusCode)
	}
}
