package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue612_BridgeSetTorrentTagsPreservesCommasCaseAndValidation(t *testing.T) {
	tmpDir := t.TempDir()
	const sampleHash = "0123456789abcdef0123456789abcdef01234567"

	var (
		gotTagsReq     pluginsdk.SetTorrentTagsRequest
		tagsCalls      int
		gotAddReq      pluginsdk.AddTorrentRequest
		gotTransferReq pluginsdk.TransferTorrentRequest
	)
	gw := &stubDownloaderControlGateway{
		tagsFn: func(_ context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error) {
			tagsCalls++
			gotTagsReq = req
			return &pluginsdk.SetTorrentTagsResponse{
				Success:    true,
				Downloader: req.Downloader,
				Affected:   len(req.Hashes),
			}, nil
		},
		addFn: func(_ context.Context, req pluginsdk.AddTorrentRequest, _ []byte) (*pluginsdk.AddTorrentResponse, error) {
			gotAddReq = req
			return &pluginsdk.AddTorrentResponse{
				Success:    true,
				Downloader: req.Downloader,
				Hash:       sampleHash,
			}, nil
		},
		transferFn: func(_ context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
			gotTransferReq = req
			return &pluginsdk.TransferTorrentResponse{
				Success:          true,
				SourceDownloader: req.SourceDownloader,
				TargetDownloader: req.TargetDownloader,
				SourceHash:       req.Hash,
			}, nil
		},
	}

	mgr, err := NewManager(Config{PluginsDir: tmpDir, ConfigDir: tmpDir}, Capabilities{
		Downloader: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	registerBridgeTestPlugin(mgr, "Issue612WriterPlug", "tok-write", []string{pluginsdk.PermDownloaderWrite}, []string{pluginsdk.PermDownloaderWrite})
	handler := mgr.buildHostBridgeHandler()

	postJSON := func(path string, payload any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "http://plugin-host"+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(pluginsdk.HeaderPluginToken, "tok-write")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("preserves_commas_distinct_case_and_filters_control_chars", func(t *testing.T) {
		tagsCalls = 0
		gotTagsReq = pluginsdk.SetTorrentTagsRequest{}
		rec := postJSON("/host/v1/downloaders/tags", map[string]any{
			"downloader": "tr-main",
			"hashes":     []string{sampleHash},
			"mode":       pluginsdk.TorrentTagModeSet,
			"tags": []string{
				"  Foo, Inc.  ",
				"HD",
				"hd",
				" HD ",
				"站点标签",
				"   ",
				"bad\x00tag",
				"bad\rtag",
				"bad\ntag",
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		want := []string{"Foo, Inc.", "HD", "hd", "站点标签"}
		if tagsCalls != 1 || !slices.Equal(gotTagsReq.Tags, want) {
			t.Fatalf("bridge mutated tags: calls=%d got=%#v want=%#v", tagsCalls, gotTagsReq.Tags, want)
		}
	})

	t.Run("append_and_remove_reject_tags_emptied_after_sanitization", func(t *testing.T) {
		for _, mode := range []string{pluginsdk.TorrentTagModeAppend, pluginsdk.TorrentTagModeRemove} {
			for _, badTags := range [][]string{
				{},
				{"   ", "\t"},
				{"bad\x00tag", "bad\r\ntag"},
			} {
				tagsCalls = 0
				rec := postJSON("/host/v1/downloaders/tags", map[string]any{
					"downloader": "tr-main",
					"hashes":     []string{sampleHash},
					"mode":       mode,
					"tags":       badTags,
				})
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("mode=%s tags=%#v expected 400, got %d: %s", mode, badTags, rec.Code, rec.Body.String())
				}
				if tagsCalls != 0 {
					t.Fatalf("mode=%s tags=%#v should not reach gateway", mode, badTags)
				}
				var apiResp pluginsdk.APIResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
					t.Fatalf("unmarshal 400 body failed: %v", err)
				}
				if !strings.Contains(apiResp.Message, "tags") || !strings.Contains(apiResp.Message, mode) {
					t.Fatalf("400 message should clearly explain mode/tags field: %q", apiResp.Message)
				}
				if len(badTags) > 0 && !strings.Contains(apiResp.Message, "清洗") {
					t.Fatalf("sanitized-to-empty 400 message should mention filtering: %q", apiResp.Message)
				}
			}
		}
	})

	t.Run("mode_empty_with_filtered_tags_still_requires_mode", func(t *testing.T) {
		tagsCalls = 0
		cat := "movies"
		rec := postJSON("/host/v1/downloaders/tags", map[string]any{
			"downloader": "tr-main",
			"hashes":     []string{sampleHash},
			"tags":       []string{"bad\x00tag"},
			"category":   cat,
		})
		if rec.Code != http.StatusBadRequest || tagsCalls != 0 {
			t.Fatalf("tags without mode expected 400, got %d calls=%d body=%s", rec.Code, tagsCalls, rec.Body.String())
		}
	})

	t.Run("set_allows_empty_tags_to_clear", func(t *testing.T) {
		tagsCalls = 0
		gotTagsReq = pluginsdk.SetTorrentTagsRequest{}
		rec := postJSON("/host/v1/downloaders/tags", map[string]any{
			"downloader": "tr-main",
			"hashes":     []string{sampleHash},
			"mode":       pluginsdk.TorrentTagModeSet,
			"tags":       []string{},
		})
		if rec.Code != http.StatusOK || tagsCalls != 1 || len(gotTagsReq.Tags) != 0 {
			t.Fatalf("mode=set empty tags expected 200 clear, got code=%d calls=%d tags=%#v body=%s", rec.Code, tagsCalls, gotTagsReq.Tags, rec.Body.String())
		}
	})

	t.Run("add_and_transfer_preserve_commas_and_case", func(t *testing.T) {
		rawTags := []string{"Foo, Inc.", "HD", "hd", "HD", "bad\ntag"}
		want := []string{"Foo, Inc.", "HD", "hd"}

		recAdd := postJSON("/host/v1/downloaders/add", map[string]any{
			"downloader": "tr-main",
			"magnet":     "magnet:?xt=urn:btih:" + sampleHash,
			"tags":       rawTags,
		})
		if recAdd.Code != http.StatusOK || !slices.Equal(gotAddReq.Tags, want) {
			t.Fatalf("add tags mismatch: code=%d got=%#v want=%#v body=%s", recAdd.Code, gotAddReq.Tags, want, recAdd.Body.String())
		}

		recXfer := postJSON("/host/v1/downloaders/transfer", map[string]any{
			"source_downloader": "qb-main",
			"target_downloader": "tr-main",
			"hash":              sampleHash,
			"tags":              rawTags,
		})
		if recXfer.Code != http.StatusOK || !slices.Equal(gotTransferReq.Tags, want) {
			t.Fatalf("transfer tags mismatch: code=%d got=%#v want=%#v body=%s", recXfer.Code, gotTransferReq.Tags, want, recXfer.Body.String())
		}
	})
}
