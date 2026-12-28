package pluginsdk

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestIssue462_DownloaderTorrentJSONUnmarshalAndOmitEmpty(t *testing.T) {
	const (
		hybridV2Trunc = "4444444444444444444444444444444444444404"
		hybridV1      = "3333333333333333333333333333333333333303"
		hybridV2Full  = "4444444444444444444444444444444444444404fedcba9876543210fedcba98"
	)

	rawHybrid := `{
		"hash": "` + hybridV2Trunc + `",
		"infohash_v1": "` + hybridV1 + `",
		"infohash_v2": "` + hybridV2Full + `",
		"name": "Hybrid.Sample.2026.2160p",
		"size": 1073741824,
		"progress": 100,
		"state": "seeding",
		"raw_state": "uploading",
		"completed": true,
		"queue_waiting": false,
		"tags": ["tag-a", "tag-b"]
	}`
	var got DownloaderTorrent
	if err := json.Unmarshal([]byte(rawHybrid), &got); err != nil {
		t.Fatalf("unmarshal hybrid DownloaderTorrent failed: %v", err)
	}
	if got.Hash != hybridV2Trunc || got.InfoHashV1 != hybridV1 || got.InfoHashV2 != hybridV2Full {
		t.Fatalf("unexpected decoded hashes: %+v", got)
	}
	if got.Name != "Hybrid.Sample.2026.2160p" || !got.Completed || got.QueueWaiting || got.RawState != "uploading" {
		t.Fatalf("unexpected decoded metadata: %+v", got)
	}

	// 验证空值 omitempty 不会输出冗余键
	minimal := DownloaderTorrent{Hash: hybridV1, Name: "V1.Only"}
	encoded, err := json.Marshal(minimal)
	if err != nil {
		t.Fatalf("marshal minimal DownloaderTorrent failed: %v", err)
	}
	if strings.Contains(string(encoded), "infohash_v1") || strings.Contains(string(encoded), "infohash_v2") {
		t.Fatalf("expected empty infohash_v1/infohash_v2 omitted, got %s", string(encoded))
	}
}

func TestIssue462_HashCandidatesDedupTruncationAndNormalization(t *testing.T) {
	const (
		v1       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01"
		v2Full   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb020123456789abcdef01234567"
		v2Trunc  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb02"
		v2Full2  = "cccccccccccccccccccccccccccccccccccccc03abcdef0123456789abcdef01"
		v2Trunc2 = "cccccccccccccccccccccccccccccccccccccc03"
	)

	// 1) BEP-52 Hybrid：hash=v2Trunc 与 infohash_v2[:40] 重合时自动去重，保留有序规范化候选
	hybrid := DownloaderTorrent{
		Hash:       "  " + strings.ToUpper(v2Trunc) + " ",
		InfoHashV1: "\t" + strings.ToUpper(v1) + "\n",
		InfoHashV2: " " + strings.ToUpper(v2Full) + " ",
	}
	wantHybrid := []string{v2Trunc, v1, v2Full}
	if got := hybrid.HashCandidates(); !reflect.DeepEqual(got, wantHybrid) {
		t.Fatalf("hybrid HashCandidates mismatch:\n got=%v\nwant=%v", got, wantHybrid)
	}

	// 2) 仅提供 64 位 SHA-256 v2（主 hash 为空或为不同 v1）：自动派生前 40 位截断形式
	v2OnlyFull := DownloaderTorrent{
		Hash:       v1,
		InfoHashV2: " " + strings.ToUpper(v2Full2) + " ",
	}
	wantV2Derived := []string{v1, v2Full2, v2Trunc2}
	if got := v2OnlyFull.HashCandidates(); !reflect.DeepEqual(got, wantV2Derived) {
		t.Fatalf("v2 derived HashCandidates mismatch:\n got=%v\nwant=%v", got, wantV2Derived)
	}

	// 3) 非十六进制的 64 字符不做 40 位截断；空串、"all"、含 "|" 的哨兵全部忽略
	sentinel := DownloaderTorrent{
		Hash:       "all",
		InfoHashV1: v1 + "|" + v2Trunc,
		InfoHashV2: "   ",
	}
	if got := sentinel.HashCandidates(); got != nil {
		t.Fatalf("expected nil candidates for sentinel inputs, got %v", got)
	}

	nonHex64 := strings.Repeat("z", 64)
	nonHexItem := DownloaderTorrent{InfoHashV2: nonHex64}
	if got := nonHexItem.HashCandidates(); !reflect.DeepEqual(got, []string{nonHex64}) {
		t.Fatalf("non-hex 64 chars should not be truncated to 40, got %v", got)
	}
}

func TestIssue462_CrossDownloaderHybridReconciliation(t *testing.T) {
	const (
		hybridV1      = "11111111111111111111111111111111111111aa"
		hybridV2Full  = "22222222222222222222222222222222222222bb0123456789abcdef01234567"
		hybridV2Trunc = "22222222222222222222222222222222222222bb"
		unrelatedV1   = "99999999999999999999999999999999999999ff"
	)

	// qBittorrent 5.x Hybrid 源种子（主索引为 40 位 v2 截断 hash）
	qbHybrid := DownloaderTorrent{
		Hash:       hybridV2Trunc,
		InfoHashV1: hybridV1,
		InfoHashV2: hybridV2Full,
	}
	// Transmission / rTorrent 目标种子（仅 40 位 v1 主 hash）
	trTarget := DownloaderTorrent{
		Hash: hybridV1,
	}
	// 旧版宿主（未投影 infohash_v1 / infohash_v2，仅有 40 位 v2 截断主 hash）
	legacyQB := DownloaderTorrent{
		Hash: hybridV2Trunc,
	}
	unrelated := DownloaderTorrent{
		Hash: unrelatedV1,
	}

	// 单 hash 匹配（含大小写与首尾空白）
	for _, query := range []string{
		hybridV1,
		"  " + strings.ToUpper(hybridV1) + "  ",
		hybridV2Trunc,
		hybridV2Full,
		" " + strings.ToUpper(hybridV2Full) + "\t",
	} {
		if !qbHybrid.MatchesHash(query) {
			t.Fatalf("qbHybrid should match query=%q", query)
		}
	}
	for _, invalid := range []string{"", "   ", "all", hybridV1 + "|" + hybridV2Trunc, unrelatedV1} {
		if qbHybrid.MatchesHash(invalid) {
			t.Fatalf("qbHybrid should NOT match query=%q", invalid)
		}
	}

	// 跨下载器对称匹配：qB Hybrid ↔ Transmission / rTorrent v1
	if !qbHybrid.MatchesTorrent(trTarget) || !trTarget.MatchesTorrent(qbHybrid) {
		t.Fatalf("expected symmetric match between qB Hybrid and Transmission v1")
	}
	if qbHybrid.MatchesTorrent(unrelated) || unrelated.MatchesTorrent(qbHybrid) {
		t.Fatalf("expected unrelated torrent not to match")
	}

	// 旧宿主仅有 40 位 v2 截断 hash 时，传入完整 64 位 v2 hash 依然命中
	if !legacyQB.MatchesHash(hybridV2Full) {
		t.Fatalf("legacy 40-char v2 truncated hash should match full 64-char v2 target")
	}

	// 直接基于 DownloaderSnapshot.Torrents (map[string]any) 的辅助函数验证
	rowMap := map[string]any{
		"hash":        hybridV2Trunc,
		"infohash_v1": " " + strings.ToUpper(hybridV1) + " ",
		"infohash_v2": hybridV2Full,
	}
	wantMapCands := []string{hybridV2Trunc, hybridV1, hybridV2Full}
	if got := TorrentMapHashCandidates(rowMap); !reflect.DeepEqual(got, wantMapCands) {
		t.Fatalf("TorrentMapHashCandidates mismatch: got=%v want=%v", got, wantMapCands)
	}
	if !TorrentMapMatchesHash(rowMap, trTarget.Hash) {
		t.Fatalf("TorrentMapMatchesHash should match Transmission v1 hash")
	}
	if TorrentMapMatchesHash(nil, hybridV1) || TorrentMapMatchesHash(rowMap, unrelatedV1) {
		t.Fatalf("TorrentMapMatchesHash unexpected match")
	}
}
