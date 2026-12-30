package mediaserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var (
	testSamplePNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00, 0x00, 0x00, 0x0D}
	testSampleJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	testSampleWebP = []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	testSampleGIF  = []byte{'G', 'I', 'F', '8', '9', 'a', 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00}
)

func TestIssue591_NormalizeLibraryCollectionTypeAndRasterValidation(t *testing.T) {
	cases := map[string]string{
		"movies":      "movies",
		"TVShows":     "tvshows",
		"boxsets":     "boxsets",
		"music":       "music",
		"musicvideos": "musicvideos",
		"homevideos":  "homevideos",
		"playlists":   "playlists",
		"mixed":       "mixed",
		"":            "mixed",
		"unknown_xyz": "mixed",
	}
	for in, want := range cases {
		if got := NormalizeLibraryCollectionType(in); got != want {
			t.Errorf("NormalizeLibraryCollectionType(%q)=%q, want=%q", in, got, want)
		}
	}

	// 位图魔数与 MIME 一致性校验
	for _, tc := range []struct {
		name string
		data []byte
		ct   string
		ok   bool
	}{
		{"png", testSamplePNG, "image/png", true},
		{"jpeg", testSampleJPEG, "image/jpeg; charset=binary", true},
		{"webp", testSampleWebP, "image/webp", true},
		{"gif", testSampleGIF, "image/gif", true},
		{"mismatch_png_as_jpeg", testSamplePNG, "image/jpeg", false},
		{"svg_rejected", []byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>"), "image/svg+xml", false},
		{"svg_disguised_as_png", []byte("<svg></svg>"), "image/png", false},
		{"html_rejected", []byte("<html><body>hi</body></html>"), "text/html", false},
		{"empty_rejected", nil, "image/png", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateRasterImage(tc.data, tc.ct, true)
			if tc.ok && err != nil {
				t.Fatalf("expected valid, got err=%v", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("expected invalid, got ct=%q", got)
			}
		})
	}
}

func TestIssue591_EmbyAndJellyfinLibraryItemsImageAndPrimaryUpload(t *testing.T) {
	for _, serverType := range []string{ServerTypeEmby, ServerTypeJellyfin} {
		t.Run(serverType, func(t *testing.T) {
			prefix := "/emby"
			if serverType == ServerTypeJellyfin {
				prefix = ""
			}
			const apiKey = "secret-admin-key-591"

			var (
				lastItemsQuery  map[string][]string
				uploadedPath    string
				uploadedCT      string
				uploadedRawBody string
				uploadedToken   string
				uploadedAuth    string
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == prefix+"/Users":
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"Id": "u-1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true, "EnableAllFolders": true}},
					})
				case r.URL.Path == prefix+"/Users/u-1/Views":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items": []map[string]any{
							{"Id": "lib-1", "Name": "电影库", "Type": "CollectionFolder", "CollectionType": "movies"},
							{"Id": "lib-2", "Name": "混排库", "Type": "CollectionFolder", "CollectionType": "custom_type"},
						},
					})
				case r.URL.Path == prefix+"/Library/VirtualFolders/Query" || r.URL.Path == prefix+"/Library/VirtualFolders":
					if serverType == ServerTypeJellyfin {
						_ = json.NewEncoder(w).Encode([]any{})
					} else {
						_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
					}
				case r.URL.Path == prefix+"/Users/u-1/Items":
					lastItemsQuery = r.URL.Query()
					_ = json.NewEncoder(w).Encode(map[string]any{
						"TotalRecordCount": 2,
						"Items": []map[string]any{
							{
								"Id":                "item-100",
								"Name":              "Movie One",
								"ImageTags":         map[string]string{"Primary": "ptag1"},
								"BackdropImageTags": []string{"btag1", "btag2", "btag3"},
							},
							{
								"Id":                "item-200",
								"Name":              "Movie Two",
								"ImageTags":         map[string]string{},
								"BackdropImageTags": []string{},
							},
						},
					})
				case r.URL.Path == prefix+"/Items/item-100/Images/Primary":
					if r.URL.Query().Get("tag") != "ptag1" || r.URL.Query().Get("maxWidth") != "600" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "image/jpeg")
					_, _ = w.Write(testSampleJPEG)
				case r.URL.Path == prefix+"/Items/item-100/Images/Backdrop/0":
					// 模拟 Backdrop/0 404，验证平滑回退到 /Images/Backdrop
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == prefix+"/Items/item-100/Images/Backdrop":
					if r.URL.Query().Get("maxWidth") != "" {
						// maxWidth == 0 时不应传 maxWidth
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "image/webp")
					_, _ = w.Write(testSampleWebP)
				case r.URL.Path == prefix+"/Items/item-huge/Images/Primary":
					w.Header().Set("Content-Type", "image/png")
					buf := make([]byte, int(MaxItemImageBytes)+64)
					copy(buf, testSamplePNG)
					_, _ = w.Write(buf)
				case r.URL.Path == prefix+"/Items/item-svg/Images/Primary":
					w.Header().Set("Content-Type", "image/svg+xml")
					_, _ = w.Write([]byte("<svg><script>alert(1)</script></svg>"))
				case r.Method == http.MethodPost && r.URL.Path == prefix+"/Items/lib-1/Images/Primary":
					uploadedPath = r.URL.Path
					uploadedCT = r.Header.Get("Content-Type")
					uploadedToken = r.Header.Get("X-Emby-Token")
					uploadedAuth = r.Header.Get("Authorization")
					b, _ := io.ReadAll(r.Body)
					uploadedRawBody = string(b)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			cfg := ServerConfig{Name: "ms-" + serverType, Type: serverType, Host: srv.URL, APIKey: apiKey, Enabled: true}
			var cli *EmbyJellyfinClient
			if serverType == ServerTypeEmby {
				cli = NewEmbyClient(cfg)
			} else {
				cli = NewJellyfinClient(cfg)
			}

			// 1. GetLibraries 保留 CollectionType 与 RawType
			libs, err := cli.GetLibraries(context.Background())
			if err != nil {
				t.Fatalf("GetLibraries failed: %v", err)
			}
			if len(libs) != 2 || libs[0].CollectionType != "movies" || libs[0].RawType != "CollectionFolder" {
				t.Fatalf("unexpected libraries metadata: %+v", libs)
			}

			// 2. QueryLibraryItems：支持排序与不支持排序回退
			res, err := cli.QueryLibraryItems(context.Background(), "lib-1", LibraryItemsQuery{
				StartIndex:       5,
				Limit:            20,
				IncludeItemTypes: []string{"Movie", "BoxSet"},
				SortBy:           "DateCreated",
			})
			if err != nil {
				t.Fatalf("QueryLibraryItems failed: %v", err)
			}
			if res.LibraryID != "lib-1" || res.Total != 2 || res.SortBy != "DateCreated" || len(res.Items) != 2 {
				t.Fatalf("unexpected items result: %+v", res)
			}
			if !res.Items[0].HasPrimary || res.Items[0].PrimaryTag != "ptag1" || res.Items[0].BackdropCount != 3 || res.Items[0].BackdropTag != "btag1" {
				t.Fatalf("unexpected item[0]: %+v", res.Items[0])
			}
			if res.Items[1].HasPrimary || res.Items[1].BackdropCount != 0 {
				t.Fatalf("unexpected item[1]: %+v", res.Items[1])
			}
			if gotFields := strings.Join(lastItemsQuery["Fields"], ","); strings.Contains(gotFields, "Path") {
				t.Fatalf("QueryLibraryItems 不应请求 Path 字段: %s", gotFields)
			}
			if strings.Join(lastItemsQuery["SortBy"], "") != "DateCreated" || strings.Join(lastItemsQuery["SortOrder"], "") != "Descending" {
				t.Fatalf("unexpected sort query: %+v", lastItemsQuery)
			}

			// 不支持的 sort_by 应被显式忽略且响应 sort_by=""
			resUnsupportedSort, err := cli.QueryLibraryItems(context.Background(), "lib-1", LibraryItemsQuery{
				SortBy: "CommunityRating",
			})
			if err != nil {
				t.Fatalf("QueryLibraryItems unsupported sort failed: %v", err)
			}
			if resUnsupportedSort.SortBy != "" {
				t.Fatalf("unsupported sort_by should fallback to empty, got=%q", resUnsupportedSort.SortBy)
			}
			if len(lastItemsQuery["SortBy"]) != 0 {
				t.Fatalf("unsupported sort_by should not be sent upstream, got=%v", lastItemsQuery["SortBy"])
			}

			// 非法 include_types 必须拒绝
			if _, err := cli.QueryLibraryItems(context.Background(), "lib-1", LibraryItemsQuery{
				IncludeItemTypes: []string{"Movie", "Episode&Evil=1"},
			}); !errors.Is(err, ErrInvalidQueryParam) {
				t.Fatalf("expected ErrInvalidQueryParam for invalid include_types, got=%v", err)
			}

			// 3. FetchRawImageWithOptions 正常读取 + Backdrop 回退 + 超 8 MiB + SVG 拦截
			imgBytes, imgCT, statusCode, err := cli.FetchRawImageWithOptions(context.Background(), "item-100", "Primary", "ptag1", 600, MaxItemImageBytes)
			if err != nil || statusCode != http.StatusOK || imgCT != "image/jpeg" || !bytes.Equal(imgBytes, testSampleJPEG) {
				t.Fatalf("Primary image fetch unexpected: err=%v code=%d ct=%q len=%d", err, statusCode, imgCT, len(imgBytes))
			}

			bdBytes, bdCT, bdCode, err := cli.FetchRawImageWithOptions(context.Background(), "item-100", "Backdrop", "", 0, MaxItemImageBytes)
			if err != nil || bdCode != http.StatusOK || bdCT != "image/webp" || !bytes.Equal(bdBytes, testSampleWebP) {
				t.Fatalf("Backdrop image fetch unexpected: err=%v code=%d ct=%q len=%d", err, bdCode, bdCT, len(bdBytes))
			}

			if _, _, _, err := cli.FetchRawImageWithOptions(context.Background(), "item-huge", "Primary", "", 0, MaxItemImageBytes); !errors.Is(err, ErrImageTooLarge) {
				t.Fatalf("expected ErrImageTooLarge for >8MiB image, got=%v", err)
			}
			if _, _, _, err := cli.FetchRawImageWithOptions(context.Background(), "item-svg", "Primary", "", 0, MaxItemImageBytes); !errors.Is(err, ErrUnsupportedImageType) {
				t.Fatalf("expected ErrUnsupportedImageType for SVG image, got=%v", err)
			}

			// 4. SetLibraryPrimaryImage（静态 PNG 与动态 GIF，必须发送标准 Base64 请求体 + 正确鉴权头）
			for _, imgCase := range []struct {
				name string
				data []byte
				ct   string
			}{
				{"png", testSamplePNG, "image/png"},
				{"gif", testSampleGIF, "image/gif"},
			} {
				if err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", imgCase.data, imgCase.ct); err != nil {
					t.Fatalf("SetLibraryPrimaryImage(%s) failed: %v", imgCase.name, err)
				}
				if uploadedPath != prefix+"/Items/lib-1/Images/Primary" {
					t.Fatalf("unexpected upload path: %q", uploadedPath)
				}
				if uploadedCT != imgCase.ct {
					t.Fatalf("unexpected upload Content-Type: got=%q want=%q", uploadedCT, imgCase.ct)
				}
				if uploadedToken != apiKey {
					t.Fatalf("missing X-Emby-Token header: got=%q", uploadedToken)
				}
				if serverType == ServerTypeJellyfin && !strings.Contains(uploadedAuth, `Token="`+apiKey+`"`) {
					t.Fatalf("Jellyfin missing Authorization MediaBrowser Token header: %q", uploadedAuth)
				}
				decoded, decErr := base64.StdEncoding.DecodeString(uploadedRawBody)
				if decErr != nil {
					t.Fatalf("upstream body must be valid base64, err=%v", decErr)
				}
				if !bytes.Equal(decoded, imgCase.data) {
					t.Fatalf("base64 decoded body mismatch: got=%x want=%x", decoded, imgCase.data)
				}
			}

			// 5. SetLibraryPrimaryImage 拒绝超 20 MiB 与非位图
			oversized := make([]byte, int(MaxLibraryPrimaryImageBytes)+1)
			copy(oversized, testSamplePNG)
			if err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", oversized, "image/png"); !errors.Is(err, ErrImageTooLarge) {
				t.Fatalf("expected ErrImageTooLarge for >20MiB upload, got=%v", err)
			}
			if err := cli.SetLibraryPrimaryImage(context.Background(), "lib-1", []byte("<svg/>"), "image/svg+xml"); !errors.Is(err, ErrUnsupportedImageType) {
				t.Fatalf("expected ErrUnsupportedImageType for SVG upload, got=%v", err)
			}
		})
	}
}
