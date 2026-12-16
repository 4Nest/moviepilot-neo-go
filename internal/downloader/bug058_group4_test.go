package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestBug133_BencodeOverflowLengthReturnsErrorWithoutPanic 验证 BUG-133：
// 畸形 bencode 字符串长度（MaxInt）不得触发加法溢出 panic，必须优雅返回错误。
func TestBug133_BencodeOverflowLengthReturnsErrorWithoutPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("BUG-133：畸形 bencode 长度触发了 panic: %v", r)
		}
	}()
	payload := []byte(fmt.Sprintf("%d:abc", math.MaxInt))
	if _, err := BencodeDecode(payload); err == nil {
		t.Fatalf("BUG-133：MaxInt 长度 bencode 必须返回错误")
	}
	// 嵌套在字典中（d.pos > 0 触发 d.pos + MaxInt 溢出）
	dictPayload := []byte(fmt.Sprintf("d1:a%d:xe", math.MaxInt))
	if _, err := BencodeDecode(dictPayload); err == nil {
		t.Fatalf("BUG-133：字典中 MaxInt 长度 bencode 必须返回错误")
	}
}

// TestBug139_TransmissionTagFailurePreservesAddedTorrentResult 验证 BUG-139：
// RPC < 17 的 torrent-add 成功后，即使二次标签补写失败，也必须保留 AddResult/Hash 并附带明确 Warning，绝不返回 nil 丢弃已建任务。
func TestBug139_TransmissionTagFailurePreservesAddedTorrentResult(t *testing.T) {
	var addCalls, setCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "session-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":    "success",
				"arguments": map[string]any{"rpc-version": 16},
			})
		case "torrent-add":
			addCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrent-added": map[string]any{
						"id":         42,
						"name":       "Fight.Club.1999.mkv",
						"hashString": "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
					},
				},
			})
		case "torrent-get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result":    "success",
				"arguments": map[string]any{"torrents": []any{}},
			})
		case "torrent-set":
			setCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "labels not supported",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
		}
	}))
	defer srv.Close()

	tr, err := NewTransmissionClient(InstanceConfig{
		Name: "tr-old",
		Type: TypeTransmission,
		Host: srv.URL,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tr.AddTorrent(context.Background(), AddOptions{
		Magnet: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01",
		Tags:   []string{"MOVIEPILOT"},
	})
	if err != nil {
		t.Fatalf("BUG-139：种子已成功创建，标签失败不应将整个 AddTorrent 报错丢弃: err=%v", err)
	}
	if res == nil || res.Hash != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("BUG-139：必须保留已建任务 AddResult/Hash，实际 res=%+v", res)
	}
	if !strings.Contains(res.Warning, "标签失败") || res.TagError == "" {
		t.Fatalf("BUG-139：应附带明确标签失败警告，实际 Warning=%q TagError=%q", res.Warning, res.TagError)
	}
	if addCalls.Load() != 1 || setCalls.Load() < 2 {
		t.Fatalf("期望 torrent-add=1 且标签补写有幂等重试(>=2)，实际 add=%d set=%d", addCalls.Load(), setCalls.Load())
	}
}

// TestBug177_ResolveTargetDoesNotFallbackForMissingExplicitDownloader 验证 BUG-177：
// 显式指定不存在的下载器名时绝不能静默回退默认下载器。
func TestBug177_ResolveTargetDoesNotFallbackForMissingExplicitDownloader(t *testing.T) {
	mgr := NewMultiManager(nil)
	mgr.RegisterDriver(InstanceConfig{Name: "MockQB", Type: TypeQBittorrent, Default: true, Enabled: true}, nil)

	if _, _, err := mgr.ResolveTargetStrict("DoesNotExist", "", false); !errors.Is(err, ErrDownloaderNotFound) {
		t.Fatalf("BUG-177：ResolveTargetStrict 对不存在显式下载器应返回 ErrDownloaderNotFound，实际 err=%v", err)
	}
	dl, _ := mgr.ResolveTarget("DoesNotExist", "", false)
	if dl != "DoesNotExist" {
		t.Fatalf("BUG-177：ResolveTarget 不得回退到 MockQB，实际=%q", dl)
	}
	if _, err := mgr.Get(dl); !errors.Is(err, ErrDownloaderNotFound) {
		t.Fatalf("后续 mgr.Get(%q) 应返回 ErrDownloaderNotFound，实际 err=%v", dl, err)
	}
}
