package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestIssue502_ManagerAndSDK_ConfigCASEndToEnd 验证：
// 1. GetPluginDetail 与 GetPluginConfigWithRevision 准确暴露当前配置 revision；
// 2. SavePluginConfigWithCondition 严格在 configState.mu 临界区内执行 CAS 校验：
//    - 匹配 If-Match / X-Config-Revision 成功落盘、推进版本并触发 Init；
//    - 过期或非法条件头原子拒绝（返回 *ConfigRevisionConflictError），绝不写盘、绝不触发 Init；
//    - 空条件头保持 100% 向后兼容无条件保存；
// 3. 插件真实通过 pluginsdk.HostClient（ConfigGetWithRevision / ConfigSaveIfMatch）与宿主 SavePluginConfigWithCondition
//    交替和并发读写时，过期快照被准确拦截，绝不静默覆盖对方已提交的新字段。
func TestIssue502_ManagerAndSDK_ConfigCASEndToEnd(t *testing.T) {
	const (
		pluginID    = "Issue502CAS"
		pluginToken = "tok-issue502-e2e"
		ns          = pluginID + "_ns"
	)

	var (
		storeWrites atomic.Int32
		initCalls   atomic.Int32
	)
	store := newIssue487ConfigStore(map[string]map[string]any{
		ns: {"enabled": true, "admin_field": "v0", "plugin_field": "p0"},
	})
	store.onSaveBeforeWait = func(_ string, _ map[string]any) {
		storeWrites.Add(1)
	}

	mgr, _, _ := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/_internal/init" {
			initCalls.Add(1)
			return issue487JSONResponse(req, http.StatusOK, pluginsdk.InitResponse{
				OK:      true,
				Enabled: true,
			}), nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	ctx := context.Background()
	sdkClient := pluginsdk.NewHostClient(mgr.hostSocketPath, pluginToken)

	// 1. 初始阶段：Manager 与 SDK 读到同一初始 revision=0
	det0 := mgr.GetPluginDetail(pluginID)
	if det0 == nil || det0.ConfigRevision != "0" {
		t.Fatalf("GetPluginDetail 初始 config_revision 期望 0，实际 detail=%+v", det0)
	}
	cfgL4, revL4, err := mgr.GetPluginConfigWithRevision(ctx, pluginID)
	if err != nil || revL4 != 0 || cfgL4["admin_field"] != "v0" {
		t.Fatalf("GetPluginConfigWithRevision 异常: rev=%d cfg=%v err=%v", revL4, cfgL4, err)
	}
	cfgSDK, revSDK, err := sdkClient.ConfigGetWithRevision(ctx)
	if err != nil || revSDK != "0" || cfgSDK["plugin_field"] != "p0" {
		t.Fatalf("SDK ConfigGetWithRevision 异常: rev=%q cfg=%v err=%v", revSDK, cfgSDK, err)
	}

	// 2. 管理员携带匹配 If-Match（ETag 格式）更新 admin_field -> rev 推进到 1
	l4CfgV1 := map[string]any{"enabled": true, "admin_field": "v1-admin", "plugin_field": "p0"}
	newRev, _, err := mgr.SavePluginConfigWithCondition(ctx, pluginID, l4CfgV1, FormatConfigETag(0), "")
	if err != nil || newRev != 1 {
		t.Fatalf("匹配 If-Match 保存失败: newRev=%d err=%v", newRev, err)
	}
	if det1 := mgr.GetPluginDetail(pluginID); det1 == nil || det1.ConfigRevision != "1" {
		t.Fatalf("保存后 GetPluginDetail config_revision 期望 1，实际=%+v", det1)
	}

	// 3. 插件携带过期 revSDK="0" 调用 SDK ConfigSaveIfMatch -> 必须被 412 拒绝，且不覆盖 admin_field
	writesBefore := storeWrites.Load()
	initsBefore := initCalls.Load()
	cfgSDK["plugin_field"] = "p1-stale"
	_, err = sdkClient.ConfigSaveIfMatch(ctx, cfgSDK, revSDK)
	if !errors.Is(err, pluginsdk.ErrConfigConflict) {
		t.Fatalf("过期快照经 SDK 保存期望 ErrConfigConflict，实际=%v", err)
	}
	var sdkConflict *pluginsdk.ConfigConflictError
	if !errors.As(err, &sdkConflict) || sdkConflict.CurrentRevision != "1" || sdkConflict.CurrentETag != `"cfg-rev-1"` {
		t.Fatalf("SDK 冲突错误应携带服务端最新 revision=1/etag=\"cfg-rev-1\"，实际=%+v", sdkConflict)
	}
	if storeWrites.Load() != writesBefore || initCalls.Load() != initsBefore {
		t.Fatalf("CAS 拒绝后不得落盘或触发 Init: writes %d->%d, inits %d->%d",
			writesBefore, storeWrites.Load(), initsBefore, initCalls.Load())
	}
	if got := store.snapshot(ns); got["admin_field"] != "v1-admin" || got["plugin_field"] != "p0" {
		t.Fatalf("过期 SDK 写入不得覆盖管理员字段: got=%v", got)
	}

	// 4. 插件重新读取最新快照（含 admin_field=v1-admin）合并后以 rev=1 CAS 保存 -> 成功推进到 2
	latestSDKCfg, latestSDKRev, err := sdkClient.ConfigGetWithRevision(ctx)
	if err != nil || latestSDKRev != "1" {
		t.Fatalf("重新读取 SDK 配置失败: rev=%q err=%v", latestSDKRev, err)
	}
	latestSDKCfg["plugin_field"] = "p1-merged"
	afterSDKRev, err := sdkClient.ConfigSaveIfMatch(ctx, latestSDKCfg, latestSDKRev)
	if err != nil || afterSDKRev != "2" {
		t.Fatalf("SDK 合并后 CAS 保存失败: rev=%q err=%v", afterSDKRev, err)
	}

	// 5. 管理员用过期 revision=1（及非法格式）调用 SavePluginConfigWithCondition -> 原子拒绝，无落盘无 Init
	writesBefore = storeWrites.Load()
	initsBefore = initCalls.Load()
	for _, badCond := range []struct {
		name      string
		ifMatch   string
		revHeader string
	}{
		{name: "stale_if_match", ifMatch: `"cfg-rev-1"`},
		{name: "stale_rev_header", revHeader: "1"},
		{name: "malformed_if_match", ifMatch: `"not-a-rev"`},
	} {
		_, curRev, err := mgr.SavePluginConfigWithCondition(ctx, pluginID, map[string]any{"enabled": false}, badCond.ifMatch, badCond.revHeader)
		if !errors.Is(err, ErrConfigRevisionConflict) {
			t.Fatalf("%s 期望 ErrConfigRevisionConflict，实际=%v", badCond.name, err)
		}
		var hostConflict *ConfigRevisionConflictError
		if !errors.As(err, &hostConflict) || hostConflict.Current != 2 || curRev != 2 {
			t.Fatalf("%s 期望返回当前 revision=2，实际 curRev=%d err=%+v", badCond.name, curRev, hostConflict)
		}
	}
	if storeWrites.Load() != writesBefore || initCalls.Load() != initsBefore {
		t.Fatalf("L4 CAS 拒绝后不得落盘或触发 Init: writes %d->%d, inits %d->%d",
			writesBefore, storeWrites.Load(), initsBefore, initCalls.Load())
	}

	// 6. 管理员使用匹配 X-Config-Revision=2 成功写入 -> rev=3；无条件保存同样兼容 -> rev=4
	rev3, _, err := mgr.SavePluginConfigWithCondition(ctx, pluginID, map[string]any{
		"enabled":      true,
		"admin_field":  "v2-admin",
		"plugin_field": "p1-merged",
	}, "", "2")
	if err != nil || rev3 != 3 {
		t.Fatalf("匹配 X-Config-Revision=2 保存失败: rev=%d err=%v", rev3, err)
	}
	if err := mgr.SavePluginConfig(ctx, pluginID, map[string]any{
		"enabled":      true,
		"admin_field":  "v3-unconditional",
		"plugin_field": "p1-merged",
	}); err != nil {
		t.Fatalf("无条件 SavePluginConfig 兼容调用失败: %v", err)
	}
	if det4 := mgr.GetPluginDetail(pluginID); det4 == nil || det4.ConfigRevision != "4" {
		t.Fatalf("无条件保存后期望 revision=4，实际=%+v", det4)
	}

	// 7. 并发 CAS 竞争：L4 与 SDK 同时基于 rev=4 竞争写入，恰好一个成功、一个命中冲突，且最终落盘与获胜者严格一致
	var (
		wg          sync.WaitGroup
		l4Err       error
		sdkErr      error
		l4NewRev    uint64
		sdkNewRev   string
		startSignal = make(chan struct{})
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startSignal
		l4NewRev, _, l4Err = mgr.SavePluginConfigWithCondition(ctx, pluginID, map[string]any{
			"enabled": true,
			"winner":  "l4",
		}, FormatConfigETag(4), "")
	}()
	go func() {
		defer wg.Done()
		<-startSignal
		sdkNewRev, sdkErr = sdkClient.ConfigSaveIfMatch(ctx, map[string]any{
			"enabled": true,
			"winner":  "sdk",
		}, "4")
	}()
	close(startSignal)
	wg.Wait()

	l4Won := l4Err == nil
	sdkWon := sdkErr == nil
	if l4Won == sdkWon {
		t.Fatalf("并发 CAS 必须恰好一方成功、一方冲突: l4=(rev=%d err=%v) sdk=(rev=%q err=%v)", l4NewRev, l4Err, sdkNewRev, sdkErr)
	}
	if l4Won {
		if !errors.Is(sdkErr, pluginsdk.ErrConfigConflict) {
			t.Fatalf("L4 胜出时 SDK 必须返回 ErrConfigConflict，实际=%v", sdkErr)
		}
		if got := store.snapshot(ns); got["winner"] != "l4" {
			t.Fatalf("L4 胜出但落盘配置不符: %v", got)
		}
		if l4NewRev != 5 {
			t.Fatalf("L4 胜出期望 rev=5，实际=%d", l4NewRev)
		}
	} else {
		if !errors.Is(l4Err, ErrConfigRevisionConflict) {
			t.Fatalf("SDK 胜出时 L4 必须返回 ErrConfigRevisionConflict，实际=%v", l4Err)
		}
		if got := store.snapshot(ns); got["winner"] != "sdk" {
			t.Fatalf("SDK 胜出但落盘配置不符: %v", got)
		}
		if sdkNewRev != strconv.FormatUint(5, 10) {
			t.Fatalf("SDK 胜出期望 rev=5，实际=%q", sdkNewRev)
		}
	}
}

// TestIssue502_InvokeActionWithHeaders_StrictWhitelistAndCASPassthrough 验证：
// InvokeActionWithHeaders 严格按白名单透传 If-Match / X-Config-Revision / If-None-Match / Accept，
// 拒绝转发 X-API-KEY / Authorization / X-Forwarded-For / X-Real-IP / 伪造 X-MP-*，
// 并将插件返回的 ETag / X-Config-Revision 与 412 状态码完整回传。
func TestIssue502_InvokeActionWithHeaders_StrictWhitelistAndCASPassthrough(t *testing.T) {
	const (
		pluginID    = "ActionHeaderCAS"
		pluginToken = "tok-issue502-action-hdr"
	)

	var gotHeaders http.Header
	store := newIssue487ConfigStore(nil)
	mgr, _, _ := newIssue487TestHarness(t, store, pluginID, pluginToken, func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/action/config" {
			gotHeaders = req.Header.Clone()
			if req.Header.Get(pluginsdk.HeaderIfMatch) != `"cfg-rev-9"` {
				resp := issue487JSONResponse(req, http.StatusPreconditionFailed, map[string]any{
					"success":          false,
					"message":          "版本冲突",
					"current_revision": "9",
				})
				resp.Header.Set(pluginsdk.HeaderETag, `"cfg-rev-9"`)
				resp.Header.Set(pluginsdk.HeaderConfigRevision, "9")
				return resp, nil
			}
			resp := issue487JSONResponse(req, http.StatusOK, map[string]any{"success": true})
			resp.Header.Set(pluginsdk.HeaderETag, `"cfg-rev-10"`)
			resp.Header.Set(pluginsdk.HeaderConfigRevision, "10")
			return resp, nil
		}
		return issue487JSONResponse(req, http.StatusOK, map[string]any{"ok": true}), nil
	})

	inHeaders := http.Header{
		"If-Match":          []string{`"cfg-rev-8"`},
		"X-Config-Revision": []string{"8"},
		"If-None-Match":     []string{`"cfg-rev-7"`},
		"Accept":            []string{"application/json"},
		"X-Api-Key":         []string{"leaked-secret-key"},
		"Authorization":     []string{"Bearer leaked-jwt"},
		"X-Forwarded-For":   []string{"10.0.0.1"},
		"X-Real-Ip":         []string{"10.0.0.2"},
		"X-Mp-Role":         []string{"spoofed-super"},
	}
	status, _, _, respHdrs, err := mgr.InvokeActionWithHeaders(
		context.Background(),
		pluginID,
		"/config",
		http.MethodPut,
		[]byte(`{"enabled":true}`),
		nil,
		inHeaders,
	)
	if err != nil {
		t.Fatalf("InvokeActionWithHeaders(412) 不应返回传输错误: %v", err)
	}
	if status != http.StatusPreconditionFailed {
		t.Fatalf("期望透传 412 状态码，实际=%d", status)
	}
	if respHdrs.Get(pluginsdk.HeaderETag) != `"cfg-rev-9"` || respHdrs.Get(pluginsdk.HeaderConfigRevision) != "9" {
		t.Fatalf("期望透传 412 响应头 ETag/X-Config-Revision，实际=%v", respHdrs)
	}
	// 校验入站白名单透传与敏感头阻断
	if gotHeaders.Get("If-Match") != `"cfg-rev-8"` ||
		gotHeaders.Get("X-Config-Revision") != "8" ||
		gotHeaders.Get("If-None-Match") != `"cfg-rev-7"` ||
		gotHeaders.Get("Accept") != "application/json" {
		t.Fatalf("白名单入站头未正确透传: %v", gotHeaders)
	}
	for _, forbidden := range []string{"X-Api-Key", "Authorization", "X-Forwarded-For", "X-Real-Ip", "X-Mp-Role"} {
		if v := gotHeaders.Get(forbidden); v != "" {
			t.Fatalf("敏感头 %s 不得透传至插件进程，实际=%q", forbidden, v)
		}
	}

	// 携带匹配 If-Match 重试成功并回传新 ETag / X-Config-Revision
	okStatus, _, _, okRespHdrs, err := mgr.InvokeActionWithHeaders(
		context.Background(),
		pluginID,
		"/config",
		http.MethodPut,
		[]byte(`{"enabled":true}`),
		nil,
		http.Header{"If-Match": []string{`"cfg-rev-9"`}},
	)
	if err != nil || okStatus != http.StatusOK {
		t.Fatalf("匹配 If-Match 动作调用失败: status=%d err=%v", okStatus, err)
	}
	if okRespHdrs.Get(pluginsdk.HeaderETag) != `"cfg-rev-10"` || okRespHdrs.Get(pluginsdk.HeaderConfigRevision) != "10" {
		t.Fatalf("成功响应头未透传最新 ETag/X-Config-Revision: %v", okRespHdrs)
	}
}
