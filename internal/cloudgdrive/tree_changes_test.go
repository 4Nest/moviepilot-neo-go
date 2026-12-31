package cloudgdrive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestCloudGDrive_ExportCloudTree_And_ChangesCursorSafety(t *testing.T) {
	ctx := context.Background()

	// 1. ExportCloudTree 多页翻页 + RootID 子树剪枝 + 防环 + 剔除无父链悬空共享孤儿 + Shortcut 透明解析
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drive/v3/files":
			pt := r.URL.Query().Get("pageToken")
			if pt == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "page-2",
					"files": []map[string]any{
						{"id": "d-movies", "name": "Movies", "mimeType": FolderMimeType, "parents": []string{"safe-root"}},
						{"id": "f-1", "name": "Film1.mkv", "mimeType": "video/x-matroska", "size": "1000", "parents": []string{"d-movies"}},
						// 越界根外节点与无父链悬空孤儿（Shared with me）
						{"id": "f-outside", "name": "SecretOutside.mkv", "mimeType": "video/x-matroska", "size": "1000", "parents": []string{"other-root"}},
						{"id": "f-orphan", "name": "SharedOrphan.mkv", "mimeType": "video/x-matroska", "size": "1000"},
						// 环目录 A <-> B
						{"id": "d-loop-a", "name": "LoopA", "mimeType": FolderMimeType, "parents": []string{"d-loop-b"}},
						{"id": "d-loop-b", "name": "LoopB", "mimeType": FolderMimeType, "parents": []string{"d-loop-a"}},
						// 已在回收站文件
						{"id": "f-trashed", "name": "Trash.mkv", "mimeType": "video/x-matroska", "size": "1000", "trashed": true, "parents": []string{"d-movies"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": []map[string]any{
					{"id": "d-s1", "name": "Season 1", "mimeType": FolderMimeType, "parents": []string{"d-movies"}},
					{"id": "f-2", "name": "Film2.mkv", "mimeType": "video/x-matroska", "size": "2000", "parents": []string{"d-s1"}},
					// 视频快捷方式指向 f-target
					{"id": "f-target", "name": "TargetReal.mkv", "mimeType": "video/x-matroska", "size": "9999", "md5Checksum": "abc123", "parents": []string{"other-root"}},
					{
						"id": "sc-1", "name": "LinkedMovie.mkv", "mimeType": ShortcutMimeType, "parents": []string{"d-movies"},
						"shortcutDetails": map[string]any{"targetId": "f-target", "targetMimeType": "video/x-matroska"},
					},
				},
			})

		case "/drive/v3/changes/startPageToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"startPageToken": "100"})

		case "/drive/v3/changes":
			pt := r.URL.Query().Get("pageToken")
			switch pt {
			case "100":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "101",
					"changes": []map[string]any{
						{
							"fileId": "f-new-1", "time": "2026-12-30T10:00:00Z",
							"file": map[string]any{"id": "f-new-1", "name": "New1.mkv", "mimeType": "video/x-matroska", "size": "500", "parents": []string{"d-movies"}},
						},
					},
				})
			case "101":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"newStartPageToken": "102",
					"changes": []map[string]any{
						{"fileId": "f-del-1", "removed": true, "time": "2026-12-30T10:01:00Z"},
					},
				})
			case "200":
				// 模拟第 1 页成功、第 2 页失败：游标严禁推进
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "201",
					"changes": []map[string]any{
						{"fileId": "f-partial", "time": "2026-12-30T10:00:00Z", "file": map[string]any{"id": "f-partial", "name": "P.mkv", "mimeType": "video/x-matroska", "size": "100"}},
					},
				})
			case "201":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"backend error"}}`))
			default:
				// 模拟无限页截断（超过 maxChangePages=20）
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "loop-more",
					"changes": []map[string]any{
						{"fileId": "f-x", "time": "2026-12-30T10:00:00Z", "file": map[string]any{"id": "f-x", "name": "X.mkv", "mimeType": "video/x-matroska", "size": "10"}},
					},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{APIBaseURL: srv.URL, AllowAnyHost: true, APIQPS: -1})
	cli.SyncCredential(Credential{
		AuthMode:    AuthModeOAuth2,
		AccessToken: "at-tree",
		TokenExpiry: time.Now().Add(time.Hour).Unix(),
		RootID:      "safe-root",
	})

	items, err := cli.ExportCloudTree(ctx, "", "/")
	if err != nil {
		t.Fatalf("ExportCloudTree failed: %v", err)
	}
	byPath := make(map[string]domain.CloudItem, len(items))
	for _, it := range items {
		byPath[it.Path] = it
	}
	for _, want := range []string{"/Movies", "/Movies/Film1.mkv", "/Movies/Season 1/Film2.mkv", "/Movies/LinkedMovie.mkv"} {
		if _, ok := byPath[want]; !ok {
			t.Fatalf("missing expected item %s in exported tree: %+v", want, byPath)
		}
	}
	if sc := byPath["/Movies/LinkedMovie.mkv"]; sc.FileID != "sc-1" || sc.Size != 9999 {
		t.Fatalf("expected shortcut keeping own fileId=sc-1 and backfilled target size=9999, got %+v", sc)
	}
	for _, forbidden := range []string{"/SecretOutside.mkv", "/SharedOrphan.mkv", "/LoopA", "/LoopB", "/Movies/Trash.mkv"} {
		if _, leaked := byPath[forbidden]; leaked {
			t.Fatalf("forbidden/outside/orphan/loop/trashed item leaked: %s", forbidden)
		}
	}

	// 2. PollCloudChangesByToken 完整翻页成功推进游标至 102
	changes, nextTok, needFull, err := cli.PollCloudChangesByToken(ctx, "100")
	if err != nil || len(changes) != 2 || nextTok != "102" || needFull {
		t.Fatalf("unexpected changes result: len=%d next=%q needFull=%v err=%v", len(changes), nextTok, needFull, err)
	}
	if !changes[1].Deleted || changes[1].FileID != "f-del-1" {
		t.Fatalf("expected second change deleted f-del-1, got %+v", changes[1])
	}

	// 3. 中途第 2 页 500 失败：严禁推进游标（保持 "200"）
	_, errTok, _, err := cli.PollCloudChangesByToken(ctx, "200")
	if err == nil || errTok != "200" {
		t.Fatalf("CK-08: mid-pagination error must NOT advance token, got next=%q err=%v", errTok, err)
	}

	// 4. 超过最大页上限截断：保持原游标 "loop-start" 不前推且置 needFullResync=true
	_, truncTok, truncNeedFull, err := cli.PollCloudChangesByToken(ctx, "loop-start")
	if err != nil || truncTok != "loop-start" || !truncNeedFull {
		t.Fatalf("CK-08: truncated changes scan must keep cursor & set needFullResync=true, got tok=%q needFull=%v err=%v", truncTok, truncNeedFull, err)
	}
}
