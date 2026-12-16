package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestNotificationReadStatePersistenceAndClearPagination(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()

	// 创建一个普通用户用于验证多用户已读状态完全隔离
	aliceHash, err := auth.HashPassword("AlicePass123!")
	if err != nil {
		t.Fatalf("hash alice password: %v", err)
	}
	if _, err := env.db.CreateUser(ctx, &db.User{
		Name:           "alice",
		Email:          "alice@example.com",
		HashedPassword: aliceHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("创建测试普通用户失败: %v", err)
	}
	userJWT, _ := loginUserTokens(t, env.ts.URL, "alice", "AlicePass123!")

	// 1. 插入 3 条较早的「告警」系统通知与 22 条较新的媒体通知，模拟按分类清理后的真实分页场景
	baseTime := time.Now().Add(-2 * time.Hour)
	for i := 1; i <= 3; i++ {
		if err := env.db.InsertMessage(ctx, &db.MessageRow{
			Channel: "system",
			MType:   "告警",
			Title:   fmt.Sprintf("站点健康告警 #%d", i),
			Text:    "连接超时",
			RegTime: baseTime.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05"),
			Action:  1,
		}); err != nil {
			t.Fatalf("写入系统告警失败: %v", err)
		}
	}
	for i := 1; i <= 22; i++ {
		if err := env.db.InsertMessage(ctx, &db.MessageRow{
			Channel: "telegram",
			MType:   "整理入库",
			Title:   fmt.Sprintf("已入库1个文件\n[测试剧集 #%d (2026)](https://www.themoviedb.org/tv/%d)", i, 1000+i),
			Text:    "集数：S01 E01",
			Image:   "https://image.tmdb.org/t/p/w500/demo.jpg",
			RegTime: baseTime.Add(time.Duration(10+i) * time.Minute).Format("2006-01-02 15:04:05"),
			Action:  1,
		}); err != nil {
			t.Fatalf("写入媒体通知失败: %v", err)
		}
	}

	type notifItem struct {
		ID    int64  `json:"id"`
		MType string `json:"mtype"`
		Title string `json:"title"`
		Read  bool   `json:"read"`
	}
	fetchList := func(tok string, page, count int) []notifItem {
		t.Helper()
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+tok, "", http.MethodGet,
			fmt.Sprintf("/api/v1/message/notification?page=%d&count=%d", page, count), "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /message/notification 失败: %d body=%s", resp.StatusCode, string(body))
		}
		var list []notifItem
		if err := json.Unmarshal(body, &list); err != nil {
			t.Fatalf("解析通知列表失败: %v body=%s", err, string(body))
		}
		return list
	}

	// 2. 初始全部未读
	initial := fetchList(env.adminJWT, 1, 20)
	if len(initial) != 20 {
		t.Fatalf("期望首页返回 20 条通知，实际=%d", len(initial))
	}
	for _, it := range initial {
		if it.Read {
			t.Fatalf("初始通知不应为已读: %+v", it)
		}
	}

	// 3. 单条标记已读：仅该条在当前用户下变 read=true，普通用户视角仍为未读
	targetID := initial[0].ID
	resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		"/api/v1/message/notification/read", fmt.Sprintf(`{"id":%d}`, targetID))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("单条标记已读失败: %d body=%s", resp.StatusCode, string(body))
	}
	afterSingleAdmin := fetchList(env.adminJWT, 1, 20)
	if !afterSingleAdmin[0].Read || afterSingleAdmin[1].Read {
		t.Fatalf("单条标记已读结果异常: first=%v second=%v", afterSingleAdmin[0].Read, afterSingleAdmin[1].Read)
	}
	afterSingleUser := fetchList(userJWT, 1, 20)
	if afterSingleUser[0].Read {
		t.Fatalf("管理员标记已读不应影响普通用户的未读状态")
	}

	// 4. 一键全部已读：持久化水位线后全部变 read=true，但后续新到达通知仍为 read=false
	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		"/api/v1/message/notification/read", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("全部已读失败: %d body=%s", resp.StatusCode, string(body))
	}
	afterAll := fetchList(env.adminJWT, 1, 20)
	for _, it := range afterAll {
		if !it.Read {
			t.Fatalf("全部已读后仍存在未读项: %+v", it)
		}
	}
	// 新增一条按时间严格早于当前时刻（ts <= ReadAt）但 ID > read_before_id 的新通知，
	// 确定性验证按 ID 水位线判定未读，不受墙钟跨秒边界影响
	if err := env.db.InsertMessage(ctx, &db.MessageRow{
		Channel: "telegram",
		MType:   "订阅",
		Title:   "全新剧集到达",
		Text:    "S01 E02",
		RegTime: baseTime.Add(60 * time.Minute).Format("2006-01-02 15:04:05"),
		Action:  1,
	}); err != nil {
		t.Fatal(err)
	}
	afterNew := fetchList(env.adminJWT, 1, 20)
	if afterNew[0].Title != "全新剧集到达" || afterNew[0].Read {
		t.Fatalf("全部已读后新增通知应为未读: %+v", afterNew[0])
	}
	if !afterNew[1].Read {
		t.Fatalf("既有通知应持续保持已读: %+v", afterNew[1])
	}

	// 普通用户标记全部已读不影响管理员视角
	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+userJWT, "", http.MethodPost,
		"/api/v1/message/notification/read", `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("普通用户全部已读失败: %d body=%s", resp.StatusCode, string(body))
	}
	if afterAliceAll := fetchList(env.adminJWT, 1, 20); afterAliceAll[0].Read {
		t.Fatalf("普通用户标记已读不应影响管理员的新通知未读状态")
	}

	// 5. 清理全部「媒体消息」后，第 1 页仍应穿透扫描返回较早的 3 条「告警」系统通知（不出现空页截断）
	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete,
		"/api/v1/message/notification?scope=media", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清理媒体通知失败: %d body=%s", resp.StatusCode, string(body))
	}
	afterClearMedia := fetchList(env.adminJWT, 1, 20)
	if len(afterClearMedia) != 3 {
		t.Fatalf("清理媒体消息后应返回较早的 3 条告警通知，实际=%d items=%+v", len(afterClearMedia), afterClearMedia)
	}
	// 启用水位线时极大 page 溢出仍须安全返回 200 空数组
	overflowList := fetchList(env.adminJWT, 9223372036854775807, 200)
	if len(overflowList) != 0 {
		t.Fatalf("极大 page 溢出应返回空页，实际=%d", len(overflowList))
	}
	// 清理「系统消息」应正确覆盖「告警」类型
	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete,
		"/api/v1/message/notification?scope=system", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清理系统通知失败: %d body=%s", resp.StatusCode, string(body))
	}
	afterClearSys := fetchList(env.adminJWT, 1, 20)
	if len(afterClearSys) != 0 {
		t.Fatalf("清理系统消息后告警通知应被清空，实际剩余=%d", len(afterClearSys))
	}
}

func TestNotificationReadStateBoundsSecurityAndDeepScanPagination(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()
	baseTime := time.Now().Add(-3 * time.Hour)

	// 1. 敏感内部配置键禁止通过通用 /system/setting/{key} 读写
	for _, key := range []string{"NotificationReadState", "NotificationClearBefore", "notificationreadstate"} {
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet,
			"/api/v1/system/setting/"+key, "")
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /system/setting/%s 应返回 403，实际=%d body=%s", key, resp.StatusCode, string(body))
		}
		resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
			"/api/v1/system/setting/"+key, `{}`)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /system/setting/%s 应返回 403，实际=%d body=%s", key, resp.StatusCode, string(body))
		}
	}

	// 2. 非法载荷与负数 ID 必须返回 400
	for _, badBody := range []string{`{invalid`, `{"id":-1}`, `{"up_to_id":-5}`} {
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
			"/api/v1/message/notification/read", badBody)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /notification/read(%s) 应返回 400，实际=%d body=%s", badBody, resp.StatusCode, string(body))
		}
	}

	// 3. 写入 5 条系统告警（较早）+ 55 条媒体通知（较新，确保清理媒体后 page=2 穿透多个 50 条批次）
	for i := 1; i <= 5; i++ {
		if err := env.db.InsertMessage(ctx, &db.MessageRow{
			Channel: "system",
			MType:   "告警",
			Title:   fmt.Sprintf("深度扫描告警 #%d", i),
			Text:    "内容",
			RegTime: baseTime.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05"),
			Action:  1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 55; i++ {
		if err := env.db.InsertMessage(ctx, &db.MessageRow{
			Channel: "telegram",
			MType:   "整理入库",
			Title:   fmt.Sprintf("媒体通知 #%d", i),
			Text:    "内容",
			RegTime: baseTime.Add(time.Duration(10+i) * time.Minute).Format("2006-01-02 15:04:05"),
			Action:  1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	type notifItem struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
		Read  bool   `json:"read"`
	}
	fetchList := func(page, count int) []notifItem {
		t.Helper()
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet,
			fmt.Sprintf("/api/v1/message/notification?page=%d&count=%d", page, count), "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET page=%d count=%d 失败: %d body=%s", page, count, resp.StatusCode, string(body))
		}
		var out []notifItem
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("解析失败: %v", err)
		}
		return out
	}

	// 4. 较小 up_to_id 仅标记客户端已见水位线，不误标较新未见消息；超大 up_to_id 钳位到 maxVisibleID，不静音未来消息
	page1 := fetchList(1, 5)
	secondNewestID := page1[1].ID
	resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		"/api/v1/message/notification/read", fmt.Sprintf(`{"up_to_id":%d}`, secondNewestID))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("较小 up_to_id 标记失败: %d %s", resp.StatusCode, string(body))
	}
	afterPartial := fetchList(1, 5)
	if afterPartial[0].Read || !afterPartial[1].Read {
		t.Fatalf("较小 up_to_id 应保留更新未见项未读并标记 <=up_to_id 为已读: newest=%v second=%v", afterPartial[0].Read, afterPartial[1].Read)
	}

	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		"/api/v1/message/notification/read", `{"up_to_id":999999}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("超大 up_to_id 标记失败: %d %s", resp.StatusCode, string(body))
	}
	if err := env.db.InsertMessage(ctx, &db.MessageRow{
		Channel: "telegram",
		MType:   "订阅",
		Title:   "钳位后新消息",
		Text:    "新到达",
		RegTime: baseTime.Add(120 * time.Minute).Format("2006-01-02 15:04:05"),
		Action:  1,
	}); err != nil {
		t.Fatal(err)
	}
	afterClamp := fetchList(1, 5)
	if afterClamp[0].Title != "钳位后新消息" || afterClamp[0].Read {
		t.Fatalf("超大 up_to_id 钳位后新到达消息不得被静默标为已读: %+v", afterClamp[0])
	}

	// 5. 清理媒体消息后，跨越 >50 条被过滤记录的 page=2&count=2 仍可正确扫描出第 3~4 条告警
	resp, body = doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete,
		"/api/v1/message/notification?scope=media", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清理媒体消息失败: %d %s", resp.StatusCode, string(body))
	}
	p1Alerts := fetchList(1, 2)
	p2Alerts := fetchList(2, 2)
	p3Alerts := fetchList(3, 2)
	if len(p1Alerts) != 2 || len(p2Alerts) != 2 || len(p3Alerts) != 1 {
		t.Fatalf("跨批次穿透分页数量异常: p1=%d p2=%d p3=%d", len(p1Alerts), len(p2Alerts), len(p3Alerts))
	}
	if p1Alerts[0].Title != "深度扫描告警 #5" || p2Alerts[0].Title != "深度扫描告警 #3" || p3Alerts[0].Title != "深度扫描告警 #1" {
		t.Fatalf("跨批次穿透分页顺序异常: p1=%+v p2=%+v p3=%+v", p1Alerts, p2Alerts, p3Alerts)
	}
}
