package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue592_TransferAndWorkflowScrapePublishSanitizedDetails(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmp, "issue592_app.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	bus := eventbus.New(16)
	defer bus.Close()

	var (
		mu      sync.Mutex
		gotEvts []domain.Event
	)
	unsub := bus.Subscribe(domain.EventMediaScraped, func(_ context.Context, ev domain.Event) {
		mu.Lock()
		gotEvts = append(gotEvts, ev)
		mu.Unlock()
	})
	defer unsub()

	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{})
	adapter := &transferScraperAdapter{
		scraper:  localScraper,
		database: database,
		events:   bus,
	}

	movieFile := filepath.Join(tmp, "library", "Movies", "Dune (2024)", "Dune (2024).mkv")
	if err := os.MkdirAll(filepath.Dir(movieFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(movieFile, []byte("fake-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := adapter.ScrapeAfterTransfer(ctx, chain.TransferTask{
		Media: &domain.MediaInfo{
			Type:     domain.MediaTypeMovie,
			TMDBID:   693134,
			Title:    "沙丘2",
			Year:     "2024",
			Overview: "Dune Part Two",
		},
		Scraping: true,
	}, &chain.TransferOutcome{
		Status:      true,
		DestPath:    movieFile,
		DestStorage: "local",
	}); err != nil {
		t.Fatalf("ScrapeAfterTransfer failed: %v", err)
	}

	epFile := filepath.Join(tmp, "library", "TV", "Frieren (2023)", "Season 01", "Frieren - S01E03.mkv")
	if err := os.MkdirAll(filepath.Dir(epFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(epFile, []byte("fake-tv-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1, e3 := 1, 3
	wfGW := &workflowMediaGateway{
		localScraper: localScraper,
		database:     database,
		events:       bus,
	}
	if err := wfGW.ScrapeMetadata(ctx, workflow.FileItem{Storage: "local", Path: epFile}, &domain.ParsedMedia{
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		BeginEpisode: &e3,
	}, &domain.MediaInfo{
		Type:   domain.MediaTypeTV,
		TMDBID: 209867,
		Title:  "葬送的芙莉莲",
		Year:   "2023",
	}); err != nil {
		t.Fatalf("workflow ScrapeMetadata failed: %v", err)
	}

	bus.WaitIdle(ctx)
	mu.Lock()
	captured := append([]domain.Event(nil), gotEvts...)
	mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("期望收到 2 条 media.scraped 事件，实际=%d", len(captured))
	}

	for idx, ev := range captured {
		raw, _ := json.Marshal(ev.Payload)
		var dto pluginsdk.MediaScrapedEventData
		if err := json.Unmarshal(raw, &dto); err != nil {
			t.Fatalf("事件 #%d 反序列化失败: %v", idx, err)
		}
		if dto.MediaSource != "tmdb" || dto.MediaID == "" || len(dto.Items) != 1 {
			t.Fatalf("事件 #%d 缺少规范身份或 items: %+v", idx, dto)
		}
		if len(dto.GeneratedFiles) == 0 {
			t.Fatalf("事件 #%d 期望 generated_files 非空: %+v", idx, dto)
		}
		for _, gf := range dto.GeneratedFiles {
			if strings.ContainsAny(gf, `/\`) || strings.Contains(gf, tmp) {
				t.Fatalf("事件 #%d generated_files 不得含路径: %q", idx, gf)
			}
		}
	}
}
