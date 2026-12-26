package strm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestBackfillCloudMediaInfoHTTP416HeadCheck(t *testing.T) {
	cases := []struct {
		name        string
		headStatus  int
		headLength  string
		recFileSize int64
		wantContain string
		notContain  string
		wantStatus  string
	}{
		{
			name:        "true_empty_cloud_file_with_metadata_size",
			headStatus:  http.StatusOK,
			headLength:  "0",
			recFileSize: 595265947,
			wantContain: "567.7 MB",
			wantStatus:  "failed",
		},
		{
			name:        "true_empty_cloud_file_without_metadata_size",
			headStatus:  http.StatusOK,
			headLength:  "0",
			recFileSize: 0,
			wantContain: "云端文件为空（0 字节",
			wantStatus:  "failed",
		},
		{
			name:        "head_403_with_zero_length_not_empty_file",
			headStatus:  http.StatusForbidden,
			headLength:  "0",
			recFileSize: 595265947,
			wantContain: "HEAD 校验返回 HTTP 403",
			notContain:  "云端文件为空",
			wantStatus:  "pending",
		},
		{
			name:        "head_502_with_zero_length_not_empty_file",
			headStatus:  http.StatusBadGateway,
			headLength:  "0",
			recFileSize: 595265947,
			wantContain: "HEAD 校验返回 HTTP 502",
			notContain:  "云端文件为空",
			wantStatus:  "pending",
		},
		{
			name:        "head_200_with_nonzero_length_reports_416",
			headStatus:  http.StatusOK,
			headLength:  "1024",
			recFileSize: 1024,
			wantContain: "云端探测 HTTP 416（文件大小异常或不支持 Range 读取）",
			notContain:  "云端文件为空",
			wantStatus:  "failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", tc.headLength)
					w.WriteHeader(tc.headStatus)
					return
				}
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			}))
			defer srv.Close()

			store := NewMemoryStore()
			prober := &MediaInfoProber{
				Store: store,
				CloudResolver: &mockCloudResolver{fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
					return &domain.CloudDirectLink{
						URL: srv.URL, FileSize: tc.recFileSize, ExpiresAt: time.Now().Add(time.Hour),
					}, nil
				}},
				HTTPClient:     srv.Client(),
				CloudHeadBytes: 1024,
			}
			rec := &domain.StrmRecord{
				StorageSlug:  "u115",
				PickCode:     "pc_" + tc.name,
				MediaRelPath: "Anime/Test.mkv",
				FileSize:     tc.recFileSize,
			}
			_, err := prober.BackfillCloudMediaInfo(context.Background(), rec)
			if err == nil {
				t.Fatalf("期望返回探测错误，实际 nil")
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("错误信息期望包含 %q，实际=%q", tc.wantContain, err.Error())
			}
			if tc.notContain != "" && strings.Contains(err.Error(), tc.notContain) {
				t.Fatalf("错误信息不应包含 %q，实际=%q", tc.notContain, err.Error())
			}
			stored, serr := store.GetStrmMediaInfo(context.Background(), "u115", MediaKeyForRecord(rec))
			if serr != nil || stored == nil || stored.ProbeStatus != tc.wantStatus {
				t.Fatalf("应落库 %s 状态，实际 stored=%+v err=%v", tc.wantStatus, stored, serr)
			}
		})
	}
}
