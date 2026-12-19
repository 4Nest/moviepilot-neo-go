package strm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseMediaInfoAndFFprobeEnrichDisplayFields(t *testing.T) {
	miJSON := []byte(`{
		"media": {
			"track": [
				{"@type": "General", "Format": "Matroska", "FileSize": "1024", "Duration": "120"},
				{"@type": "Video", "Format": "HEVC", "Width": "3840", "Height": "2160", "BitDepth": "10", "HDR_Format": "SMPTE ST 2086", "Default": "Yes"},
				{"@type": "Audio", "Format": "E-AC-3", "Language": "eng", "Channels": "6", "ChannelLayout": "L R C LFE Ls Rs", "SamplingRate": "48000", "Default": "Yes"},
				{"@type": "Text", "Format": "UTF-8", "Language": "eng", "Title": "English SDH"}
			]
		}
	}`)
	mi, err := ParseMediaInfoJSON(miJSON, "test.mkv", 1024)
	if err != nil {
		t.Fatalf("ParseMediaInfoJSON 失败: %v", err)
	}
	if len(mi.Streams) != 3 {
		t.Fatalf("期望 3 条流，实际=%d", len(mi.Streams))
	}
	if mi.Streams[0].VideoRange != "HDR" || mi.Streams[0].VideoRangeType != "HDR10" || mi.Streams[0].DisplayTitle != "4K HEVC HDR10" {
		t.Fatalf("MediaInfo 视频流字段异常: %+v", mi.Streams[0])
	}
	if mi.Streams[1].ChannelLayout == "" || mi.Streams[1].DisplayLanguage != "English" || mi.Streams[1].DisplayTitle == "" {
		t.Fatalf("MediaInfo 音频流字段异常: %+v", mi.Streams[1])
	}
	if !mi.Streams[2].IsHearingImpaired || mi.Streams[2].DisplayTitle == "" {
		t.Fatalf("MediaInfo 字幕流字段异常: %+v", mi.Streams[2])
	}

	ffJSON := []byte(`{
		"format": {"format_name": "matroska,webm", "duration": "120.5", "size": "2048"},
		"streams": [
			{"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080, "pix_fmt": "yuv420p10le", "color_transfer": "smpte2084", "disposition": {"default": 1}},
			{"index": 1, "codec_type": "audio", "codec_name": "eac3", "channels": 6, "channel_layout": "5.1(side)", "sample_rate": "48000", "tags": {"language": "eng"}, "disposition": {"default": 1}},
			{"index": 2, "codec_type": "subtitle", "codec_name": "subrip", "tags": {"language": "zh-cn", "title": "简体"}, "disposition": {"hearing_impaired": 1}}
		]
	}`)
	ffi, err := ParseFFprobeJSON(ffJSON, "test.mkv", 2048)
	if err != nil {
		t.Fatalf("ParseFFprobeJSON 失败: %v", err)
	}
	if ffi.Streams[0].BitDepth != 10 || ffi.Streams[0].VideoRange != "HDR" || ffi.Streams[0].VideoRangeType != "HDR10" || ffi.Streams[0].DisplayTitle != "1080p HEVC HDR10" {
		t.Fatalf("FFprobe 视频流字段异常: %+v", ffi.Streams[0])
	}
	if ffi.Streams[1].DisplayTitle != "English EAC3 5.1(side) (默认)" {
		t.Fatalf("FFprobe 音频流 DisplayTitle 异常: %q", ffi.Streams[1].DisplayTitle)
	}
	if !ffi.Streams[2].IsHearingImpaired || ffi.Streams[2].DisplayLanguage != "Chinese Simplified" || !ffi.Streams[2].IsTextSubtitleStream {
		t.Fatalf("FFprobe 字幕流字段异常: %+v", ffi.Streams[2])
	}
}

type failUpsertMediaInfoStore struct {
	*MemoryStore
	upsertErr error
}

func (f *failUpsertMediaInfoStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return f.upsertErr
}

func TestBackfillCloudMediaInfoReturnsPersistError(t *testing.T) {
	// 最小合法 MP4 ftyp 头部
	mp4Head := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'a', 'v', 'c', '1'}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(mp4Head)
	}))
	defer srv.Close()

	base := NewMemoryStore()
	wantErr := errors.New("sqlite disk full")
	store := &failUpsertMediaInfoStore{MemoryStore: base, upsertErr: wantErr}
	prober := &MediaInfoProber{
		Store: store,
		CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL: srv.URL, FileSize: int64(len(mp4Head)), ExpiresAt: time.Now().Add(time.Hour),
			}, nil
		}},
		HTTPClient:     srv.Client(),
		CloudHeadBytes: 1024,
	}
	rec := &domain.StrmRecord{StorageSlug: "u115", PickCode: "pc1", MediaRelPath: "Movies/Test.mp4"}
	_, err := prober.BackfillCloudMediaInfo(context.Background(), rec)
	if !errors.Is(err, wantErr) {
		t.Fatalf("持久化失败必须返回错误(%v)，实际=%v", wantErr, err)
	}
}
