package strm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue327_MediaInfoProberRejectsStrmWithoutNetworkOrProcess(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	strmPath := filepath.Join(t.TempDir(), "Demo.Show.S01E01.STRM")
	if err := os.WriteFile(strmPath, []byte(srv.URL+"/stream/ep01.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prober := NewMediaInfoProber(nil, nil)
	info, err := prober.ProbeFile(context.Background(), strmPath)
	if err == nil || info != nil {
		t.Fatalf("期望 MediaInfoProber 拒绝探测 .strm，实际 info=%+v err=%v", info, err)
	}
	if !strings.Contains(err.Error(), ".strm") {
		t.Fatalf("期望错误信息显式说明跳过 .strm，实际=%v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("探测 .strm 时严禁请求内部 URL（防 SSRF），实际命中=%d", hits.Load())
	}
}
