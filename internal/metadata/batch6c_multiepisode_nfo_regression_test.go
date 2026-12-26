package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatch6C_H10R24_06_MultiEpisodeNFOKodiEmbyCompatAndStreamReadback(t *testing.T) {
	tmp := t.TempDir()
	seasonDir := filepath.Join(tmp, "Demo Show", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	videoPath := filepath.Join(seasonDir, "Demo Show - S01E01-E02.mkv")
	if err := os.WriteFile(videoPath, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	scraper := NewLocalScraper(LocalScraperDeps{})
	rep, err := scraper.ScrapeLocalMedia(t.Context(), LocalScrapeRequest{
		DestPath:  videoPath,
		Media:     &domain.MediaInfo{Title: "Demo Show", Type: domain.MediaTypeTV},
		Season:    1,
		HasSeason: true,
		Episodes:  []int{1, 2},
		Switches:  DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia err=%v", err)
	}

	nfoPath := strings.TrimSuffix(videoPath, ".mkv") + ".nfo"
	nfoBytes, err := os.ReadFile(nfoPath)
	if err != nil {
		t.Fatalf("read written episode NFO %s: %v (written=%v warnings=%v)", nfoPath, err, rep.WrittenFiles, rep.Warnings)
	}
	nfoStr := string(nfoBytes)

	// Kodi/Emby/Jellyfin 官方多集 NFO 契约：单 XML 声明 + 连续 <episodedetails> 块，严禁套非标准外层容器
	if gotDecls := strings.Count(nfoStr, "<?xml"); gotDecls != 1 {
		t.Fatalf("expected exactly 1 XML declaration, got %d in:\n%s", gotDecls, nfoStr)
	}
	if gotBlocks := strings.Count(nfoStr, "<episodedetails>"); gotBlocks != 2 {
		t.Fatalf("expected 2 <episodedetails> blocks for Kodi/Emby multi-episode NFO, got %d in:\n%s", gotBlocks, nfoStr)
	}

	// 流式解析必须完整回读全部两集，绝不静默丢弃第 2 集
	parsed, err := parseScrapeMultiEpisodeNFOXML(nfoBytes)
	if err != nil {
		t.Fatalf("parseScrapeMultiEpisodeNFOXML failed: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected 2 parsed episodes, got %d: %+v", len(parsed), parsed)
	}
	if parsed[0].Season != 1 || parsed[0].Episode != 1 || parsed[0].Title != "第 1 集" {
		t.Fatalf("unexpected episode 1 readback: %+v", parsed[0])
	}
	if parsed[1].Season != 1 || parsed[1].Episode != 2 || parsed[1].Title != "第 2 集" {
		t.Fatalf("unexpected episode 2 readback: %+v", parsed[1])
	}

	// 严格拒绝重复 XML 声明、非 episodedetails 根标签、空内容与损坏 XML
	invalidSamples := []struct {
		name string
		raw  string
	}{
		{
			name: "duplicate xml declaration",
			raw:  "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<episodedetails><episode>1</episode></episodedetails>\n<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<episodedetails><episode>2</episode></episodedetails>",
		},
		{
			name: "non-standard wrapper root",
			raw:  "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<episodes><episodedetails><episode>1</episode></episodedetails></episodes>",
		},
		{
			name: "malformed xml",
			raw:  "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<episodedetails><episode>1</episodedetails>",
		},
		{
			name: "empty document",
			raw:  "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n   ",
		},
	}
	for _, tc := range invalidSamples {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseScrapeMultiEpisodeNFOXML([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
