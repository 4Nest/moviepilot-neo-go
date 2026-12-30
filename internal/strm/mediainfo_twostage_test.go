package strm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBackfillCloudMediaInfo_CK01_TwoStageExpandsTo4MiBWhen256KiBLightweightFallback(t *testing.T) {
	// 构造 1 MiB MKV 文件（EBML 魔数在文件头，模拟 Tracks 位于 256 KiB 之后）
	mkvHead := append([]byte{0x1A, 0x45, 0xDF, 0xA3}, make([]byte, 1024*1024-4)...)

	var (
		mu         sync.Mutex
		rangeHdrs  []string
		rangeCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeCalls.Add(1)
		rng := r.Header.Get("Range")
		mu.Lock()
		rangeHdrs = append(rangeHdrs, rng)
		mu.Unlock()
		w.Header().Set("Content-Type", "video/x-matroska")
		if rng == "bytes=0-262143" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-262143/%d", len(mkvHead)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(mkvHead[:262144])
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(mkvHead)-1, len(mkvHead)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mkvHead)
	}))
	defer srv.Close()

	// 模拟 ffprobe：<=256 KiB 返回空 streams（头部截断），>256 KiB 返回完整 4K HDR10 HEVC 流
	ffScript := filepath.Join(t.TempDir(), "fake-ffprobe.sh")
	scriptBody := `#!/bin/sh
f=""
for arg in "$@"; do f="$arg"; done
sz=$(wc -c < "$f" | tr -d ' ')
if [ "$sz" -le 262144 ]; then
  echo '{"format":{"format_name":"matroska"},"streams":[]}'
  exit 0
fi
echo '{"format":{"format_name":"matroska","duration":"120.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,"color_transfer":"smpte2084"}]}'
`
	if err := os.WriteFile(ffScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	store := NewMemoryStore()
	prober := NewMediaInfoProber(store, &mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:       srv.URL + "/video.mkv",
				FileSize:  int64(len(mkvHead)),
				ExpiresAt: time.Now().Add(time.Hour),
			}, nil
		},
	})
	prober.MediaInfoBin = ""
	prober.FFprobeBin = ffScript
	prober.CloudHeadBytes = 4 * 1024 * 1024

	rec := &domain.StrmRecord{
		StorageSlug:  "guangya",
		RemoteFileID: "f-hdr-ck01",
		MediaRelPath: "Movies/BigHeader.mkv",
		CloudPath:    "/Movies/BigHeader.mkv",
		FileSize:     int64(len(mkvHead)),
	}
	info, err := prober.BackfillCloudMediaInfo(context.Background(), rec)
	if err != nil {
		t.Fatalf("BackfillCloudMediaInfo failed: %v", err)
	}
	if rangeCalls.Load() != 2 {
		t.Fatalf("CK-01: expected 2 Range calls (256KiB -> 4MiB expansion), got %d (%v)", rangeCalls.Load(), rangeHdrs)
	}
	if info.ProbeStatus != "ready" || len(info.Streams) == 0 || info.Streams[0].Width != 3840 || info.Streams[0].Height != 2160 || info.VideoRange != "HDR10" {
		t.Fatalf("CK-01: expected full 4K HDR10 stream after 4MiB expansion, got status=%s range=%s streams=%+v", info.ProbeStatus, info.VideoRange, info.Streams)
	}
}
