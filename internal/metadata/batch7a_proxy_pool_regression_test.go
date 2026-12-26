package metadata

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batch7aConnTracker struct {
	mu     sync.Mutex
	active map[net.Conn]http.ConnState
}

func newBatch7AConnTracker() *batch7aConnTracker {
	return &batch7aConnTracker{
		active: make(map[net.Conn]http.ConnState),
	}
}

func (ct *batch7aConnTracker) onState(c net.Conn, st http.ConnState) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	switch st {
	case http.StateClosed, http.StateHijacked:
		delete(ct.active, c)
	default:
		ct.active[c] = st
	}
}

func (ct *batch7aConnTracker) countIdle() int {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	n := 0
	for _, st := range ct.active {
		if st == http.StateIdle {
			n++
		}
	}
	return n
}

func waitUntilIdleZero(tracker *batch7aConnTracker, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if tracker.countIdle() == 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return tracker.countIdle() == 0
}

func newMetadataProbeServer(tracker *batch7aConnTracker) *httptest.Server {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v0/subjects/1":
			_, _ = w.Write([]byte(`{"id":1,"name":"Test","type":2}`))
		case "/login":
			_, _ = w.Write([]byte(`{"status":"success","data":{"token":"jwt-ok"}}`))
		case "/movie/100/alternative_titles":
			_, _ = w.Write([]byte(`{"id":100,"titles":[{"iso_3166_1":"CN","title":"测试"}]}`))
		case "/movie/1292052":
			_, _ = w.Write([]byte(`{"id":"1292052","title":"Test Douban","type":"movie"}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"Media":{"id":1,"title":{"native":"Test"}}}}`))
		}
	}))
	srv.Config.ConnState = tracker.onState
	srv.Start()
	return srv
}

func TestBatch7A_MetadataSetHTTPClientClosesOldIdleConnections(t *testing.T) {
	ctx := context.Background()

	checkReplacedClosed := func(name string, doRequestAndReplace func(baseURL string, hc1, hc2 *http.Client)) {
		t.Run(name, func(t *testing.T) {
			tracker := newBatch7AConnTracker()
			srv := newMetadataProbeServer(tracker)
			defer srv.Close()

			tr1 := &http.Transport{IdleConnTimeout: 90 * time.Second}
			defer tr1.CloseIdleConnections()
			hc1 := &http.Client{Timeout: 5 * time.Second, Transport: tr1}

			tr2 := &http.Transport{IdleConnTimeout: 90 * time.Second}
			defer tr2.CloseIdleConnections()
			hc2 := &http.Client{Timeout: 5 * time.Second, Transport: tr2}

			doRequestAndReplace(srv.URL, hc1, hc2)

			if !waitUntilIdleZero(tracker, 500*time.Millisecond) {
				t.Fatalf("%s: expected old transport idle connections to be closed after SetHTTPClient (idle=%d)", name, tracker.countIdle())
			}
		})
	}

	checkReplacedClosed("TMDB", func(baseURL string, hc1, hc2 *http.Client) {
		c := NewTMDBClient(TMDBConfig{
			APIKeyOrToken: "test-v3-key",
			BaseURL:       baseURL,
			HTTPClient:    hc1,
		})
		defer c.Close()
		_, _ = c.GetAlternativeTitles(ctx, domain.MediaTypeMovie, 100)
		c.SetHTTPClient(hc2)
	})

	checkReplacedClosed("Douban", func(baseURL string, hc1, hc2 *http.Client) {
		c := NewDoubanClient(DoubanConfig{
			RexxarBaseURL: baseURL,
			WebBaseURL:    baseURL,
			HTTPClient:    hc1,
		})
		defer c.Close()
		_, _ = c.GetSubject(ctx, "1292052")
		c.SetHTTPClient(hc2)
	})

	checkReplacedClosed("Bangumi", func(baseURL string, hc1, hc2 *http.Client) {
		c := NewBangumiClient(BangumiConfig{
			BaseURL:    baseURL,
			HTTPClient: hc1,
		})
		_, _ = c.GetSubject(ctx, 1)
		c.SetHTTPClient(hc2)
	})

	checkReplacedClosed("AniList", func(baseURL string, hc1, hc2 *http.Client) {
		c := NewAniListClient(AniListConfig{
			Endpoint:   baseURL,
			HTTPClient: hc1,
		})
		_, _, _ = c.GetMedia(ctx, 1)
		c.SetHTTPClient(hc2)
	})

	checkReplacedClosed("TVDB", func(baseURL string, hc1, hc2 *http.Client) {
		c := NewTVDBClient(TVDBConfig{
			APIKey:     "tvdb-key",
			BaseURL:    baseURL,
			HTTPClient: hc1,
		})
		_, _ = c.ensureToken(ctx, true)
		c.SetHTTPClient(hc2)
	})
}

func TestBatch7A_MetadataSetHTTPClientKeepsSameOrSharedTransportIdle(t *testing.T) {
	ctx := context.Background()
	tracker := newBatch7AConnTracker()
	srv := newMetadataProbeServer(tracker)
	defer srv.Close()

	tr := &http.Transport{IdleConnTimeout: 90 * time.Second}
	defer tr.CloseIdleConnections()
	hc1 := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	hcShared := &http.Client{Timeout: 10 * time.Second, Transport: tr}

	c := NewBangumiClient(BangumiConfig{BaseURL: srv.URL, HTTPClient: hc1})
	if _, err := c.GetSubject(ctx, 1); err != nil {
		t.Fatalf("GetSubject: %v", err)
	}

	// 同指针复用与共享同一 Transport 均不得误关闭当前仍活跃的空闲连接池
	c.SetHTTPClient(hc1)
	c.SetHTTPClient(hcShared)
	time.Sleep(60 * time.Millisecond)
	if idle := tracker.countIdle(); idle == 0 {
		t.Fatalf("expected shared transport idle connection to remain open, got idle=%d", idle)
	}

	// 并发 SetHTTPClient + GetSubject 无竞态
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				nextTr := &http.Transport{IdleConnTimeout: 30 * time.Second}
				c.SetHTTPClient(&http.Client{Timeout: 5 * time.Second, Transport: nextTr})
				_, _ = c.GetSubject(ctx, 1)
			}
		}()
	}
	wg.Wait()
	// 最后换成一个全新客户端收尾释放最后一次创建的连接
	c.SetHTTPClient(&http.Client{Timeout: 5 * time.Second})
}
