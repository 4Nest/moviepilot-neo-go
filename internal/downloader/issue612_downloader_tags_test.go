package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestIssue612_TransmissionTagsPreserveCommasAndCase(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	var (
		mu      sync.Mutex
		labels  []string
		setHits int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Transmission-Session-Id") == "" {
			w.Header().Set("X-Transmission-Session-Id", "tr-sess-612")
			w.WriteHeader(http.StatusConflict)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case "torrent-get":
			cur := append([]string(nil), labels...)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": "success",
				"arguments": map[string]any{
					"torrents": []map[string]any{
						{"hashString": hash, "name": "Example.Title", "labels": cur},
					},
				},
			})
		case "torrent-set":
			setHits++
			if raw, ok := req.Arguments["labels"].([]any); ok {
				next := make([]string, 0, len(raw))
				for _, x := range raw {
					if s, ok := x.(string); ok {
						next = append(next, s)
					}
				}
				labels = next
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
		}
	}))
	defer srv.Close()

	tr, err := NewTransmissionClient(InstanceConfig{Name: "tr-612", Type: TypeTransmission, Host: srv.URL}, nil)
	if err != nil {
		t.Fatalf("NewTransmissionClient failed: %v", err)
	}

	// 1. mode=set：原样保留含逗号与大小写不同标签，同时过滤空白与控制字符
	if err := tr.SetTorrentTags(ctx, []string{hash}, []string{"Foo, Inc.", "HD", "hd", "HD", "  ", "bad\r\ntag", "站点标签"}, false); err != nil {
		t.Fatalf("TR set tags failed: %v", err)
	}
	wantSet := []string{"Foo, Inc.", "HD", "hd", "站点标签"}
	items, err := tr.ListTorrents(ctx, ListFilter{Hashes: []string{hash}})
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Tags, wantSet) {
		t.Fatalf("TR ListTorrents after set got=%#v err=%v want=%#v", items, err, wantSet)
	}

	// 2. mode=append：保留原有逗号与大小写标签并精确去重追加
	if err := tr.SetTorrentTags(ctx, []string{hash}, []string{"Bar, Baz", "hd", "Hd"}, true); err != nil {
		t.Fatalf("TR append tags failed: %v", err)
	}
	wantAppend := []string{"Foo, Inc.", "HD", "hd", "站点标签", "Bar, Baz", "Hd"}
	mu.Lock()
	gotAfterAppend := append([]string(nil), labels...)
	mu.Unlock()
	if !slices.Equal(gotAfterAppend, wantAppend) {
		t.Fatalf("TR labels after append got=%#v want=%#v", gotAfterAppend, wantAppend)
	}

	// 3. mode=remove：精确移除含逗号标签与区分大小写标签，子片段不误删
	if err := RemoveTorrentTags(ctx, tr, []string{hash}, []string{"Foo, Inc.", "hd"}); err != nil {
		t.Fatalf("TR remove tags failed: %v", err)
	}
	wantAfterRemove := []string{"HD", "站点标签", "Bar, Baz", "Hd"}
	mu.Lock()
	gotAfterRemove := append([]string(nil), labels...)
	hitsBeforeNoop := setHits
	mu.Unlock()
	if !slices.Equal(gotAfterRemove, wantAfterRemove) {
		t.Fatalf("TR labels after remove got=%#v want=%#v", gotAfterRemove, wantAfterRemove)
	}

	// 4. 移除不匹配的逗号碎片或不同大小写时零副作用
	if err := RemoveTorrentTags(ctx, tr, []string{hash}, []string{"Bar", "hd"}); err != nil {
		t.Fatalf("TR noop remove failed: %v", err)
	}
	mu.Lock()
	hitsAfterNoop := setHits
	mu.Unlock()
	if hitsAfterNoop != hitsBeforeNoop {
		t.Fatalf("TR unmatched remove should not call torrent-set: before=%d after=%d", hitsBeforeNoop, hitsAfterNoop)
	}

	// 5. mode=set 传空切片清空标签
	if err := tr.SetTorrentTags(ctx, []string{hash}, nil, false); err != nil {
		t.Fatalf("TR clear tags failed: %v", err)
	}
	mu.Lock()
	gotCleared := append([]string(nil), labels...)
	mu.Unlock()
	if len(gotCleared) != 0 {
		t.Fatalf("TR clear tags expected empty labels, got=%#v", gotCleared)
	}
}

func TestIssue612_RTorrentTagsPreserveCommasAndCase(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	var (
		mu       sync.Mutex
		custom1  string
		setCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(body, "<methodName>d.custom1</methodName>"):
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>` + custom1 + `</string></value></param></params></methodResponse>`))
		case strings.Contains(body, "<methodName>d.custom1.set</methodName>"):
			setCalls++
			start := strings.LastIndex(body, "<string>")
			end := strings.LastIndex(body, "</string>")
			if start >= 0 && end > start {
				custom1 = body[start+len("<string>") : end]
			}
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
		case strings.Contains(body, "<methodName>d.multicall2</methodName>"):
			row := `<value><array><data>` +
				`<value><string>` + strings.ToUpper(hash) + `</string></value>` +
				`<value><string>Example.Title</string></value>` +
				`<value><i8>1024</i8></value>` +
				`<value><i8>1024</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i8>0</i8></value>` +
				`<value><i4>1</i4></value>` +
				`<value><i4>1</i4></value>` +
				`<value><string>/downloads</string></value>` +
				`<value><string>` + custom1 + `</string></value>` +
				`<value><string></string></value>` +
				`<value><i4>0</i4></value>` +
				`<value><i4>1000</i4></value>` +
				`<value><string>/downloads/Example.Title</string></value>` +
				`</data></array></value>`
			_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><array><data>` + row + `</data></array></value></param></params></methodResponse>`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-612", Type: TypeRTorrent, Host: srv.URL}, nil)
	if err != nil {
		t.Fatalf("NewRTorrentClient failed: %v", err)
	}

	// 1. 普通标签保持原生逗号格式，不破坏既有兼容
	if err := rt.SetTorrentTags(ctx, []string{hash}, []string{"MOVIEPILOT", "Anime"}, false); err != nil {
		t.Fatalf("rT plain set failed: %v", err)
	}
	mu.Lock()
	plainRaw := custom1
	mu.Unlock()
	if plainRaw != "MOVIEPILOT,Anime" {
		t.Fatalf("rT plain tags custom1 got=%q want=%q", plainRaw, "MOVIEPILOT,Anime")
	}

	// 2. mode=set：含逗号、百分号与大小写不同标签无损往返
	if err := rt.SetTorrentTags(ctx, []string{hash}, []string{"Foo, Inc.", "HD", "hd", "HD", "100%, Deal", "bad\x00tag"}, false); err != nil {
		t.Fatalf("rT set failed: %v", err)
	}
	wantSet := []string{"Foo, Inc.", "HD", "hd", "100%, Deal"}
	items, err := rt.ListTorrents(ctx, ListFilter{Hashes: []string{hash}})
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Tags, wantSet) {
		t.Fatalf("rT ListTorrents after set got=%#v err=%v want=%#v", items, err, wantSet)
	}

	// 3. mode=append：追加含逗号标签与区分大小写去重
	if err := rt.SetTorrentTags(ctx, []string{hash}, []string{"Bar, Baz", "hd", "Hd"}, true); err != nil {
		t.Fatalf("rT append failed: %v", err)
	}
	wantAppend := []string{"Foo, Inc.", "HD", "hd", "100%, Deal", "Bar, Baz", "Hd"}
	items, err = rt.ListTorrents(ctx, ListFilter{Hashes: []string{hash}})
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Tags, wantAppend) {
		t.Fatalf("rT ListTorrents after append got=%#v err=%v want=%#v", items, err, wantAppend)
	}

	// 4. mode=remove：精确移除含逗号标签与区分大小写标签
	if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{"Foo, Inc.", "hd"}); err != nil {
		t.Fatalf("rT remove failed: %v", err)
	}
	wantRemove := []string{"HD", "100%, Deal", "Bar, Baz", "Hd"}
	items, err = rt.ListTorrents(ctx, ListFilter{Hashes: []string{hash}})
	if err != nil || len(items) != 1 || !slices.Equal(items[0].Tags, wantRemove) {
		t.Fatalf("rT ListTorrents after remove got=%#v err=%v want=%#v", items, err, wantRemove)
	}

	// 5. 未命中移除（逗号碎片或不同大小写）保持零副作用
	mu.Lock()
	callsBeforeNoop := setCalls
	mu.Unlock()
	if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{"Bar", "hd"}); err != nil {
		t.Fatalf("rT noop remove failed: %v", err)
	}
	mu.Lock()
	callsAfterNoop := setCalls
	mu.Unlock()
	if callsAfterNoop != callsBeforeNoop {
		t.Fatalf("rT unmatched remove should not write custom1: before=%d after=%d", callsBeforeNoop, callsAfterNoop)
	}

	// 6. mode=set 清空标签
	if err := rt.SetTorrentTags(ctx, []string{hash}, nil, false); err != nil {
		t.Fatalf("rT clear failed: %v", err)
	}
	mu.Lock()
	clearedRaw := custom1
	mu.Unlock()
	if clearedRaw != "" {
		t.Fatalf("rT clear expected empty custom1, got=%q", clearedRaw)
	}
}

func TestIssue612_QBittorrentCommaSplitCompatAndControlFilter(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	var (
		mu          sync.Mutex
		currentTags = "old-tag,keep-tag"
		lastAdded   string
		lastRemoved string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-612"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"hash": hash, "name": "Example.QB", "tags": currentTags},
			})
		case "/api/v2/torrents/addTags":
			_ = r.ParseForm()
			lastAdded = r.FormValue("tags")
			w.WriteHeader(http.StatusOK)
		case "/api/v2/torrents/removeTags":
			_ = r.ParseForm()
			lastRemoved = r.FormValue("tags")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-612", Type: TypeQBittorrent, Host: srv.URL}, nil)
	if err != nil {
		t.Fatalf("NewQBittorrentClient failed: %v", err)
	}

	// 1. append：逗号拼接向后兼容 + 小写去重 + 控制字符过滤
	if err := qb.SetTorrentTags(ctx, []string{hash}, []string{"a,b", "A", "c\r\nd", " , "}, true); err != nil {
		t.Fatalf("qB append failed: %v", err)
	}
	mu.Lock()
	gotAdd := lastAdded
	mu.Unlock()
	if gotAdd != "a,b" {
		t.Fatalf("qB append tags got=%q want=%q", gotAdd, "a,b")
	}

	// 2. set：按逗号拆分并与旧标签差集移除
	if err := qb.SetTorrentTags(ctx, []string{hash}, []string{"keep-tag,new-a,new-b", "NEW-A"}, false); err != nil {
		t.Fatalf("qB set failed: %v", err)
	}
	mu.Lock()
	gotSetRemoved := lastRemoved
	gotSetAdded := lastAdded
	mu.Unlock()
	if gotSetRemoved != "old-tag" || gotSetAdded != "keep-tag,new-a,new-b" {
		t.Fatalf("qB set mismatch: removed=%q added=%q", gotSetRemoved, gotSetAdded)
	}

	// 3. remove：逗号拼接向后兼容 + 控制字符过滤
	if err := RemoveTorrentTags(ctx, qb, []string{hash}, []string{"rm1,rm2", "RM1", "bad\x00tag"}); err != nil {
		t.Fatalf("qB remove failed: %v", err)
	}
	mu.Lock()
	gotRm := lastRemoved
	mu.Unlock()
	if gotRm != "rm1,rm2" {
		t.Fatalf("qB remove tags got=%q want=%q", gotRm, "rm1,rm2")
	}
}

type issue612FallbackNonQBDriver struct {
	Downloader
	tags     []string
	setCalls int
}

func (d *issue612FallbackNonQBDriver) Name() string { return "custom-non-qb" }
func (d *issue612FallbackNonQBDriver) Type() string { return "custom" }
func (d *issue612FallbackNonQBDriver) ListTorrents(_ context.Context, filter ListFilter) ([]TorrentItem, error) {
	if len(filter.Hashes) == 0 {
		return nil, nil
	}
	return []TorrentItem{{Hash: filter.Hashes[0], Tags: append([]string(nil), d.tags...)}}, nil
}
func (d *issue612FallbackNonQBDriver) SetTorrentTags(_ context.Context, _ []string, tags []string, _ bool) error {
	d.setCalls++
	d.tags = append([]string(nil), tags...)
	return nil
}

func TestIssue612_RemoveTorrentTagsFallbackPreservesNonQBExactSemantics(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	drv := &issue612FallbackNonQBDriver{tags: []string{"Foo, Inc.", "HD", "hd"}}

	if err := RemoveTorrentTags(context.Background(), drv, []string{hash}, []string{"Foo, Inc.", "hd"}); err != nil {
		t.Fatalf("fallback RemoveTorrentTags failed: %v", err)
	}
	if drv.setCalls != 1 || !slices.Equal(drv.tags, []string{"HD"}) {
		t.Fatalf("fallback exact remove mismatch: calls=%d tags=%#v", drv.setCalls, drv.tags)
	}
}
