package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func setWordsSyncLookupForTest(t *testing.T, fn func(ctx context.Context, host string) ([]net.IPAddr, error)) {
	t.Helper()
	wordsSyncLookupMu.Lock()
	prev := wordsSyncLookupIPAddr
	wordsSyncLookupIPAddr = fn
	wordsSyncLookupMu.Unlock()
	t.Cleanup(func() {
		wordsSyncLookupMu.Lock()
		wordsSyncLookupIPAddr = prev
		wordsSyncLookupMu.Unlock()
	})
}

func TestSyncRemoteWordsSources_BlocksInternalIMDSAndPreventsExfilWriteback(t *testing.T) {
	const canary = "INTERNAL_METADATA_PLACEHOLDER_CANARY"
	var internalHits atomic.Int32

	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		_, _ = w.Write([]byte("# secret\n" + canary + "\n"))
	}))
	defer internalSrv.Close()

	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "words_ssrf.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 即使历史 DB 中已写入回环/IMDS/十六进制 IPv4/非 http(s) 同步源，同步器也必须在拉取层全部拦截
	if err := database.SetConfig(ctx, "WordsSyncSources", []metainfo.WordsSyncSource{
		{ID: "s-loopback", Name: "loopback", URL: internalSrv.URL + "/latest/meta-data/", Enabled: true, IntervalDays: 1},
		{ID: "s-imds", Name: "imds", URL: "http://169.254.169.254/latest/meta-data/", Enabled: true, IntervalDays: 1},
		{ID: "s-hex", Name: "hex", URL: "http://0x7f000001/words.txt", Enabled: true, IntervalDays: 1},
		{ID: "s-file", Name: "file", URL: "file:///etc/hosts", Enabled: true, IntervalDays: 1},
	}); err != nil {
		t.Fatalf("seed WordsSyncSources: %v", err)
	}

	updated, total := syncRemoteWordsSources(ctx, database, nil)
	if updated != 0 || total != 0 {
		t.Fatalf("受限目标不得同步成功，实际 updated=%d total=%d", updated, total)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("回环内网目标命中次数必须为 0，实际=%d", internalHits.Load())
	}

	raw, ok, err := database.GetConfig(ctx, "WordsSyncSources")
	if err != nil || !ok {
		t.Fatalf("read back WordsSyncSources: ok=%v err=%v", ok, err)
	}
	rawBytes, _ := json.Marshal(raw)
	if strings.Contains(string(rawBytes), canary) {
		t.Fatalf("数据库绝不可回存内网响应内容: %s", string(rawBytes))
	}
}

func TestSyncRemoteWordsSources_BlocksDNSRebindingAndUnsafeRedirect(t *testing.T) {
	ctx := context.Background()

	t.Run("DNSRebindingTOCTOUBlockedAtDial", func(t *testing.T) {
		var lookupCalls atomic.Int32
		setWordsSyncLookupForTest(t, func(_ context.Context, host string) ([]net.IPAddr, error) {
			if !strings.EqualFold(host, "rebind-words.example.invalid") {
				return nil, errors.New("unexpected host: " + host)
			}
			if lookupCalls.Add(1) == 1 {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		})

		var dialHits atomic.Int32
		cli, closeIdle := newWordsSyncSafeHTTPClient(5*time.Second, func(_ context.Context, _, _ string) (net.Conn, error) {
			dialHits.Add(1)
			return nil, errors.New("should never dial rebinding target")
		})
		defer closeIdle()

		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "words_rebind.db"), WALEnable: true})
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		t.Cleanup(func() { _ = database.Close() })

		if err := database.SetConfig(ctx, "WordsSyncSources", []metainfo.WordsSyncSource{
			{ID: "s-rebind", Name: "rebind", URL: "http://rebind-words.example.invalid/words.txt", Enabled: true, IntervalDays: 1},
		}); err != nil {
			t.Fatalf("seed db: %v", err)
		}

		updated, total := syncRemoteWordsSourcesWithClient(ctx, database, nil, cli)
		if updated != 0 || total != 0 {
			t.Fatalf("DNS Rebinding 目标不得同步成功，实际 updated=%d total=%d", updated, total)
		}
		if lookupCalls.Load() < 2 {
			t.Fatalf("期望前置校验与拨号层均解析 DNS（>=2 次），实际=%d", lookupCalls.Load())
		}
		if dialHits.Load() != 0 {
			t.Fatalf("DNS Rebinding 拦截后底层 TCP 拨号必须为 0，实际=%d", dialHits.Load())
		}
	})

	t.Run("PublicHTTPSSourceSyncsAndRedirectToInternalBlocked", func(t *testing.T) {
		setWordsSyncLookupForTest(t, func(_ context.Context, host string) ([]net.IPAddr, error) {
			switch strings.ToLower(host) {
			case "public-words.example.invalid", "redir-evil.example.invalid":
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			default:
				return nil, errors.New("unexpected host: " + host)
			}
		})

		var dialedPinnedIP atomic.Value
		dialedPinnedIP.Store("")
		cli, closeIdle := newWordsSyncSafeHTTPClient(5*time.Second, func(_ context.Context, _, addr string) (net.Conn, error) {
			dialedPinnedIP.Store(addr)
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				_ = serverConn.SetDeadline(time.Now().Add(2 * time.Second))
				br := bufio.NewReader(serverConn)
				req, rerr := http.ReadRequest(br)
				if rerr != nil {
					return
				}
				_, _ = io.ReadAll(req.Body)
				_ = req.Body.Close()
				if strings.EqualFold(req.Host, "redir-evil.example.invalid") {
					_, _ = serverConn.Write([]byte("HTTP/1.1 302 Found\r\nLocation: http://169.254.169.254/latest/meta-data/\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
					return
				}
				body := "# public custom words\nRuleAlpha => TargetAlpha\nRuleBeta => TargetBeta\n"
				_, _ = serverConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n" + body))
			}()
			return clientConn, nil
		})
		defer closeIdle()

		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "words_ok.db"), WALEnable: true})
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		t.Cleanup(func() { _ = database.Close() })

		if err := database.SetConfig(ctx, "WordsSyncSources", []metainfo.WordsSyncSource{
			{ID: "s-redir", Name: "evil-redirect", URL: "http://redir-evil.example.invalid/words.txt", Enabled: true, IntervalDays: 1},
			{ID: "s-public", Name: "github-public", URL: "http://public-words.example.invalid/words.txt", Enabled: true, IntervalDays: 7},
		}); err != nil {
			t.Fatalf("seed db: %v", err)
		}

		updated, total := syncRemoteWordsSourcesWithClient(ctx, database, nil, cli)
		if updated != 1 || total != 2 {
			t.Fatalf("期望仅合法公网源同步成功（updated=1 total=2），实际 updated=%d total=%d", updated, total)
		}
		if gotAddr := dialedPinnedIP.Load().(string); gotAddr != "93.184.216.34:80" {
			t.Fatalf("拨号层应固定已校验公网 IP 93.184.216.34:80，实际=%q", gotAddr)
		}

		raw, ok, err := database.GetConfig(ctx, "WordsSyncSources")
		if err != nil || !ok {
			t.Fatalf("read back WordsSyncSources failed: ok=%v err=%v", ok, err)
		}
		b, _ := json.Marshal(raw)
		var out []metainfo.WordsSyncSource
		if err := json.Unmarshal(b, &out); err != nil || len(out) != 2 {
			t.Fatalf("unmarshal WordsSyncSources failed: err=%v out=%+v", err, out)
		}
		if len(out[0].Words) != 0 || out[0].LastSyncAt != "" {
			t.Fatalf("恶意 302 重定向到 IMDS 的源不得回存词条或更新时间，实际=%+v", out[0])
		}
		if len(out[1].Words) != 2 || out[1].Words[0] != "RuleAlpha => TargetAlpha" || out[1].LastSyncAt == "" {
			t.Fatalf("合法公网词表源未正确落库: %+v", out[1])
		}
	})
}
