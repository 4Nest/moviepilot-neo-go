package downloader

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func parseRTMethodName(raw []byte) string {
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "methodName" {
			var name string
			if err := dec.DecodeElement(&name, &se); err == nil {
				return strings.TrimSpace(name)
			}
			return ""
		}
	}
}

func encodeRTConfirmRowsXML(rows [][]any) []byte {
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><methodResponse><params><param><value><array><data>`)
	for _, row := range rows {
		sb.WriteString(`<value><array><data>`)
		for _, col := range row {
			sb.WriteString(`<value>`)
			switch v := col.(type) {
			case string:
				sb.WriteString(`<string>` + v + `</string>`)
			case int64:
				sb.WriteString(`<i8>`)
				sb.WriteString(strings.TrimSpace(xmlIntString(v)))
				sb.WriteString(`</i8>`)
			}
			sb.WriteString(`</value>`)
		}
		sb.WriteString(`</data></array></value>`)
	}
	sb.WriteString(`</data></array></value></param></params></methodResponse>`)
	return []byte(sb.String())
}

func xmlIntString(v int64) string {
	buf, err := EncodeXMLRPCMethodCall("noop", v)
	if err != nil {
		return "0"
	}
	s := string(buf)
	start := strings.Index(s, "<i8>")
	end := strings.Index(s, "</i8>")
	if start >= 0 && end > start+4 {
		return s[start+4 : end]
	}
	return "0"
}

func TestRTorrentAddTorrent_URLConfirmation(t *testing.T) {
	origIntervals := rtURLConfirmIntervals
	rtURLConfirmIntervals = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	t.Cleanup(func() { rtURLConfirmIntervals = origIntervals })

	t.Run("远程 URL 轮询确认到新任务时返回真实 Hash 与 Name", func(t *testing.T) {
		const newHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		var listCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			method := parseRTMethodName(body)
			w.Header().Set("Content-Type", "text/xml")
			switch method {
			case "d.multicall2":
				n := listCalls.Add(1)
				rows := [][]any{
					{"1111111111111111111111111111111111111111", "Existing.mkv", "/downloads/movies", "MOVIEPILOT", int64(1700000000)},
				}
				if n >= 3 {
					rows = append(rows, []any{strings.ToUpper(newHash), "RT.Public.1080p.mkv", "/downloads/movies", "MOVIEPILOT", int64(1700000010)})
				}
				_, _ = w.Write(encodeRTConfirmRowsXML(rows))
			case "load.start", "load.normal":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-confirmed", Type: TypeRTorrent, BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := rt.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/rt-1001.torrent",
			SavePath: "/downloads/movies",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 失败: %v", err)
		}
		if res == nil || res.Hash != newHash || res.Name != "RT.Public.1080p.mkv" || res.Unconfirmed {
			t.Fatalf("期望返回真实 Hash=%s 且 Unconfirmed=false，实际=%+v", newHash, res)
		}
	})

	t.Run("远程 URL 队列无新任务时标记 Unconfirmed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			method := parseRTMethodName(body)
			w.Header().Set("Content-Type", "text/xml")
			switch method {
			case "d.multicall2":
				_, _ = w.Write(encodeRTConfirmRowsXML([][]any{
					{"1111111111111111111111111111111111111111", "Existing.mkv", "/downloads/movies", "MOVIEPILOT", int64(1700000000)},
				}))
			case "load.start", "load.normal":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-unconfirmed", Type: TypeRTorrent, BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := rt.AddTorrent(context.Background(), AddOptions{
			URL: "https://dl.tracker.example/public/rt-broken.torrent",
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应报错: %v", err)
		}
		if res == nil || res.Hash != "" || !res.Unconfirmed {
			t.Fatalf("未确认创建时应返回 Hash=\"\" 且 Unconfirmed=true，实际=%+v", res)
		}
	})

	t.Run("并发多新增候选且均不命中约束时不盲认首项", func(t *testing.T) {
		const (
			otherA = "2222222222222222222222222222222222222222"
			otherB = "3333333333333333333333333333333333333333"
			target = "4444444444444444444444444444444444444444"
		)
		var (
			listCalls    atomic.Int32
			spawnMatched atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			method := parseRTMethodName(body)
			w.Header().Set("Content-Type", "text/xml")
			switch method {
			case "d.multicall2":
				n := listCalls.Add(1)
				var rows [][]any
				if n >= 2 {
					rows = append(rows,
						[]any{strings.ToUpper(otherA), "Other.A.mkv", "/other/a", "OTHER", int64(1700000100)},
						[]any{strings.ToUpper(otherB), "Other.B.mkv", "/other/b", "OTHER", int64(1700000101)},
					)
				}
				if spawnMatched.Load() && n >= 3 {
					rows = append(rows, []any{strings.ToUpper(target), "Target.RT.mkv", "/downloads/tv", "MOVIEPILOT", int64(1700000102)})
				}
				_, _ = w.Write(encodeRTConfirmRowsXML(rows))
			case "load.start", "load.normal":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-concurrent", Type: TypeRTorrent, BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := rt.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/rt-miss.torrent",
			SavePath: "/downloads/tv",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应报错: %v", err)
		}
		if res == nil || res.Hash != "" || !res.Unconfirmed {
			t.Fatalf("多候选无一命中约束时应返回 Unconfirmed=true 且 Hash 为空，实际=%+v", res)
		}

		listCalls.Store(0)
		spawnMatched.Store(true)
		res, err = rt.AddTorrent(context.Background(), AddOptions{
			URL:      "https://dl.tracker.example/public/rt-hit.torrent",
			SavePath: "/downloads/tv",
			Tags:     []string{"MOVIEPILOT"},
		})
		if err != nil {
			t.Fatalf("AddTorrent 不应报错: %v", err)
		}
		if res == nil || res.Hash != target || res.Unconfirmed {
			t.Fatalf("匹配候选落地后应返回 target=%s 且 Unconfirmed=false，实际=%+v", target, res)
		}
	})

	t.Run("提交 TorrentBytes 时直接返回预计算 Hash 且不触发额外轮询", func(t *testing.T) {
		torrentBytes, err := BencodeEncode(map[string]any{
			"announce": "https://tracker.example/announce",
			"info": map[string]any{
				"name":         "Sample.RT.mkv",
				"length":       int64(4096),
				"piece length": int64(16384),
				"pieces":       "01234567890123456789",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		wantHash, err := ComputeTorrentInfoHash(torrentBytes)
		if err != nil {
			t.Fatal(err)
		}
		var listCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			method := parseRTMethodName(body)
			w.Header().Set("Content-Type", "text/xml")
			switch method {
			case "d.multicall2":
				listCalls.Add(1)
				_, _ = w.Write(encodeRTConfirmRowsXML(nil))
			case "load.raw_start", "load.raw":
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{
			Name: "rt-bytes", Type: TypeRTorrent, BaseURL: srv.URL + "/RPC2",
		}, srv.Client())
		if err != nil {
			t.Fatal(err)
		}

		res, err := rt.AddTorrent(context.Background(), AddOptions{TorrentBytes: torrentBytes})
		if err != nil {
			t.Fatalf("AddTorrent 失败: %v", err)
		}
		if res == nil || res.Hash != wantHash || res.Unconfirmed {
			t.Fatalf("期望返回预计算 Hash=%s 且 Unconfirmed=false，实际=%+v", wantHash, res)
		}
		if listCalls.Load() != 0 {
			t.Fatalf("TorrentBytes 提交不应触发多余 d.multicall2 轮询，实际=%d", listCalls.Load())
		}
	})
}
