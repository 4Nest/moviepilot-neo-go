package chain

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestBatch6C_H10R24_02_PureV2FileTreeEpisodeGuardAndPartialSkip(t *testing.T) {
	v2SeasonPack, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"file tree": map[string]any{
				"TestShow.S01E01.2160p.WEB-DL.mkv": map[string]any{
					"": map[string]any{
						"length":      int64(1073741824),
						"pieces root": strings.Repeat("a", 32),
					},
				},
				"TestShow.S01E02.2160p.WEB-DL.mkv": map[string]any{
					"": map[string]any{
						"length":      int64(1073741824),
						"pieces root": strings.Repeat("b", 32),
					},
				},
				"TestShow.S01E03.2160p.WEB-DL.mkv": map[string]any{
					"": map[string]any{
						"length":      int64(1073741824),
						"pieces root": strings.Repeat("c", 32),
					},
				},
			},
			"meta version": int64(2),
			"name":         "TestShow.S01.2160p.WEB-DL",
			"piece length": int64(262144),
		},
	})
	if err != nil {
		t.Fatalf("encode pure v2 torrent: %v", err)
	}

	hashes, err := downloader.ComputeTorrentInfoHashes(v2SeasonPack)
	if err != nil || hashes.V2Truncated == "" {
		t.Fatalf("expected valid BEP-52 pure v2 infohash, got hashes=%+v err=%v", hashes, err)
	}

	sub := &SubscribeRecord{
		ID:     1,
		Name:   "TestShow",
		Type:   domain.MediaTypeTV,
		Season: 1,
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	eps := extractTVEpisodesFromTorrentBytes(context.Background(), v2SeasonPack, sub, rec, nil)
	wantEps := []int{1, 2, 3}
	if !reflect.DeepEqual(eps, wantEps) {
		t.Fatalf("expected episodes %v from pure v2 file tree, got %v", wantEps, eps)
	}

	plan := planPartialTVTorrentSkip(
		context.Background(),
		v2SeasonPack,
		sub,
		rec,
		nil,
		map[int]bool{1: true, 2: true},
		map[int]bool{3: true},
		1,
	)
	if plan == nil {
		t.Fatal("expected partial skip plan for pure v2 season pack when E01-E02 already covered")
	}
	if !reflect.DeepEqual(plan.excludedEpisodes, []int{1, 2}) || !reflect.DeepEqual(plan.wantedEpisodes, []int{3}) {
		t.Fatalf("unexpected partial skip plan: excluded=%v wanted=%v", plan.excludedEpisodes, plan.wantedEpisodes)
	}
}
