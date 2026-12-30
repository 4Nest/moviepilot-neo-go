package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue603_SubscribeTimeoutTriStateSerialization(t *testing.T) {
	// 1. nil（继承默认）省略字段
	inheritItem := SubscribeItem{ID: 1, Name: "Inherit", Type: "电影", BestVersion: true}
	rawInherit, err := json.Marshal(inheritItem)
	if err != nil {
		t.Fatalf("marshal inherit item: %v", err)
	}
	if strings.Contains(string(rawInherit), "best_version_timeout_days") {
		t.Fatalf("nil best_version_timeout_days should be omitted, got %s", string(rawInherit))
	}

	// 2. 显式 0（本订阅不限）必须保留在 JSON 中
	zero := 0
	zeroItem := SubscribeItem{ID: 2, Name: "Zero", Type: "电影", BestVersion: true, BestVersionTimeoutDays: &zero}
	rawZero, err := json.Marshal(zeroItem)
	if err != nil {
		t.Fatalf("marshal zero item: %v", err)
	}
	if !strings.Contains(string(rawZero), `"best_version_timeout_days":0`) {
		t.Fatalf("explicit 0 best_version_timeout_days must serialize as 0, got %s", string(rawZero))
	}

	// 3. 正数与历史/事件 archive_reason 往返一致
	days14 := 14
	ev := SubscribeLifecycleEventData{
		SubscribeID:            3,
		Name:                   "TimedOut",
		Type:                   "电视剧",
		BestVersion:            true,
		BestVersionTimeoutDays: &days14,
		ArchiveReason:          "best_version_timeout",
	}
	rawEv, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal lifecycle event: %v", err)
	}
	var decoded SubscribeLifecycleEventData
	if err := json.Unmarshal(rawEv, &decoded); err != nil {
		t.Fatalf("unmarshal lifecycle event: %v", err)
	}
	if decoded.BestVersionTimeoutDays == nil || *decoded.BestVersionTimeoutDays != 14 {
		t.Fatalf("expected best_version_timeout_days=14, got %v", decoded.BestVersionTimeoutDays)
	}
	if decoded.ArchiveReason != "best_version_timeout" {
		t.Fatalf("expected archive_reason=best_version_timeout, got %q", decoded.ArchiveReason)
	}
}
