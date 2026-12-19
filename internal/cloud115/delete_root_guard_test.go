package cloud115

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestClientDeleteRejectsRootFileIDZero(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":true}`))
	}))
	defer srv.Close()

	cli := NewClient(Config{
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "tok_test_guard"},
	})

	for _, item := range []FileItem{
		{FileID: "0"},
		{FileID: " 0 "},
		{FileID: ""},
		{Path: "/"},
		{Path: "/Downloads/../etc"},
	} {
		err := cli.Delete(context.Background(), item)
		if !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Delete(%+v) 期望返回 ErrInvalidPath，实际 err=%v", item, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("非法根目录/空ID删除严禁发出远端 HTTP 请求，实际 hits=%d", hits.Load())
	}
}
