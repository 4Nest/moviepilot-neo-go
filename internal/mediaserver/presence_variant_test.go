package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestEmbyAndBatchEpisodesFilterDerivativeVariants(t *testing.T) {
	SetEpisodeVariantPathMatcher(nil)
	t.Cleanup(func() { SetEpisodeVariantPathMatcher(nil) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Shows/tv1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					// S03E01: 正片（保留）
					{"ParentIndexNumber": 3, "IndexNumber": 1, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E01 - 1080p.mkv"},
					// S03E02: 仅有 Pure 与 Plus 衍生变体（必须排除！）
					{"ParentIndexNumber": 3, "IndexNumber": 2, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E02 - 1080p [Pure].mkv"},
					{"ParentIndexNumber": 3, "IndexNumber": 2, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E02[Plus].mkv"},
					// S03E03: 同时存在正片和 Pure（必须保留！）
					{"ParentIndexNumber": 3, "IndexNumber": 3, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E03 - 1080p [Pure].mkv"},
					{"ParentIndexNumber": 3, "IndexNumber": 3, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E03 - 1080p.mkv"},
					// S03E04: 剧名自带 Pure + @制作组 Pure@UBWEB + HDR10+（均不可误伤，必须保留！）
					{"ParentIndexNumber": 3, "IndexNumber": 4, "LocationType": "FileSystem", "Path": "/media/Pure Love/Season 03/Pure Love - S03E04 - 2160p HDR10+ - Pure@UBWEB.mkv"},
				},
			})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 4,
				"Items": []map[string]any{
					{"Type": "Episode", "SeriesId": "tv1", "ParentIndexNumber": 3, "IndexNumber": 1, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E01 - 1080p.mkv"},
					{"Type": "Episode", "SeriesId": "tv1", "ParentIndexNumber": 3, "IndexNumber": 2, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E02 - 1080p [加更].mkv"},
					{"Type": "Episode", "SeriesId": "tv1", "ParentIndexNumber": 3, "IndexNumber": 3, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E03 - 1080p.mkv"},
					{"Type": "Episode", "SeriesId": "tv1", "ParentIndexNumber": 3, "IndexNumber": 3, "LocationType": "FileSystem", "Path": "/media/Show/Season 03/Show - S03E03 - 1080p [纯享].mkv"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k", Enabled: true})
	eps, err := cli.GetSeriesSeasonEpisodes(context.Background(), "tv1")
	if err != nil {
		t.Fatalf("GetSeriesSeasonEpisodes 失败: %v", err)
	}
	want := []int{1, 3, 4}
	if !reflect.DeepEqual(eps[3], want) {
		t.Fatalf("GetSeriesSeasonEpisodes S03 got=%v want=%v", eps[3], want)
	}

	batch, ok, err := cli.getLibraryEpisodesBatch(context.Background(), "lib1")
	if err != nil || !ok {
		t.Fatalf("getLibraryEpisodesBatch 失败: ok=%v err=%v", ok, err)
	}
	wantBatch := []int{1, 3}
	if !reflect.DeepEqual(batch["tv1"][3], wantBatch) {
		t.Fatalf("getLibraryEpisodesBatch S03 got=%v want=%v", batch["tv1"][3], wantBatch)
	}
}

func TestPlexShowEpisodesFilterDerivativeVariants(t *testing.T) {
	SetEpisodeVariantPathMatcher(nil)
	t.Cleanup(func() { SetEpisodeVariantPathMatcher(nil) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/library/metadata/100/allLeaves" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{
							"type": "episode", "parentIndex": 3, "index": 1,
							"Media": []map[string]any{{"Part": []map[string]any{{"file": "/media/Show/Season 03/Show - S03E01 - 1080p [Pure].mkv"}}}},
						},
						{
							"type": "episode", "parentIndex": 3, "index": 2,
							"Media": []map[string]any{
								{"Part": []map[string]any{{"file": "/media/Show/Season 03/Show - S03E02 - 1080p [Plus].mkv"}}},
								{"Part": []map[string]any{{"file": "/media/Show/Season 03/Show - S03E02 - 1080p.mkv"}}},
							},
						},
						{
							"type": "episode", "parentIndex": 3, "index": 3,
						},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cli := NewPlexClient(ServerConfig{Name: "Plex", Type: ServerTypePlex, Host: srv.URL, APIKey: "t", Enabled: true})
	eps, err := cli.GetShowSeasonEpisodes(context.Background(), "100")
	if err != nil {
		t.Fatalf("GetShowSeasonEpisodes 失败: %v", err)
	}
	want := []int{2, 3}
	if !reflect.DeepEqual(eps[3], want) {
		t.Fatalf("Plex GetShowSeasonEpisodes S03 got=%v want=%v", eps[3], want)
	}
}

func TestUgreenInternalEpisodesIgnoreTitleAndFilterPath(t *testing.T) {
	SetEpisodeVariantPathMatcher(nil)
	t.Cleanup(func() { SetEpisodeVariantPathMatcher(nil) })

	priv, pubPEM := generateTestRSAKeyPair(t)
	cr, err := NewUgreenCrypto(pubPEM, "tok-test", "cid-test", "1.0.0", "ug-test", "zh-CN")
	if err != nil {
		t.Fatalf("NewUgreenCrypto 失败: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aesKey := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
		payload := map[string]any{
			"code": 200,
			"data": map[string]any{
				"season_info": []map[string]any{{"category_id": "s1", "season_num": 1}},
				"tv_info": []map[string]any{
					// 元数据标题含“加更/纯享”但无 path/file_name 变体标记：必须保留为正片
					{"category_id": "s1", "episode": 1, "name": "第一期 加更版 纯享", "title": "S01E01 加更版"},
					// 真实 path 含 [Pure]：必须排除
					{"category_id": "s1", "episode": 2, "path": "/media/Show/Season 01/Show - S01E02 - 1080p [Pure].mkv"},
					// 真实 file_name 含 [Plus]：必须排除
					{"category_id": "s1", "episode": 3, "file_name": "Show - S01E03 - 1080p [Plus].mkv"},
				},
			},
		}
		plain, _ := json.Marshal(payload)
		enc, encErr := UgreenAESGCMEncrypt(string(plain), aesKey)
		if encErr != nil {
			http.Error(w, encErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
	}))
	defer srv.Close()

	cli := NewUgreenClient(ServerConfig{Name: "UG", Type: ServerTypeUgreen, Host: srv.URL, Username: "u", Password: "p", Enabled: true})
	cli.activeMode = UgreenModeInternal
	cli.loggedIn = true
	cli.crypto = cr
	eps, err := cli.getInternalSeriesEpisodes(context.Background(), "item1")
	if err != nil {
		t.Fatalf("getInternalSeriesEpisodes 失败: %v", err)
	}
	want := []int{1}
	if !reflect.DeepEqual(eps[1], want) {
		t.Fatalf("Ugreen getInternalSeriesEpisodes S01 got=%v want=%v", eps[1], want)
	}
}
