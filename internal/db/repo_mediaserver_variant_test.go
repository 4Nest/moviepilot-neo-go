package db

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestQueryRecentTransferPresenceFiltersDerivativeVariants(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "test.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = d.Close() }()

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	insert := func(src, dest, seasons, episodes string) {
		_, err := d.Exec(ctx, `INSERT INTO transferhistory (src, dest, type, tmdbid, seasons, episodes, status, date) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			src, dest, string(domain.MediaTypeTV), 99001, seasons, episodes, true, nowStr)
		if err != nil {
			t.Fatalf("insert history: %v", err)
		}
	}

	// S03E01: 正片（保留）
	insert("/dl/Show.S03E01.1080p.mkv", "/media/Show/Season 03/Show - S03E01 - 1080p.mkv", "S03", "E01")
	// S03E02: 仅 Pure 衍生变体（排除！）
	insert("/dl/Show.S03E02.Pure.1080p.mkv", "/media/Show/Season 03/Show - S03E02 - 1080p [Pure].mkv", "S03", "E02")
	// S03E03: dest 没标变体但 src 含加更版（排除！）
	insert("/dl/Show.S03E03.加更版.1080p.mkv", "/media/Show/Season 03/Show - S03E03.mkv", "S03", "E03")
	// S03E04: 正片 + Pure 并存（保留！）
	insert("/dl/Show.S03E04.Pure.1080p.mkv", "/media/Show/Season 03/Show - S03E04 - 1080p [Pure].mkv", "S03", "E04")
	insert("/dl/Show.S03E04.1080p.mkv", "/media/Show/Season 03/Show - S03E04 - 1080p.mkv", "S03", "E04")
	// S03E05: 剧名含 Pure + HDR10+（不误伤，保留！）
	insert("/dl/Pure.Love.S03E05.2160p.HDR10+.mkv", "/media/Pure Love/Season 03/Pure Love - S03E05 - 2160p HDR10+.mkv", "S03", "E05")

	res, err := d.QueryRecentTransferPresence(ctx, domain.MediaTypeTV, 99001, time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("QueryRecentTransferPresence: %v", err)
	}
	want := []int{1, 4, 5}
	if !reflect.DeepEqual(res.SeasonEpisodes[3], want) {
		t.Fatalf("SeasonEpisodes[3] got=%v want=%v", res.SeasonEpisodes[3], want)
	}
	if !res.HasRows {
		t.Fatalf("expected HasRows=true")
	}

	// 仅包含衍生变体的剧集：SeasonEpisodes 为空且 HasRows=false
	_, err = d.Exec(ctx, `INSERT INTO transferhistory (src, dest, type, tmdbid, seasons, episodes, status, date) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"/dl/OnlyVar.S01E01.Plus.mkv", "/media/OnlyVar/Season 01/OnlyVar - S01E01 - 1080p [Plus].mkv", string(domain.MediaTypeTV), 99002, "S01", "E01", true, nowStr)
	if err != nil {
		t.Fatalf("insert only-variant: %v", err)
	}
	onlyRes, err := d.QueryRecentTransferPresence(ctx, domain.MediaTypeTV, 99002, time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("QueryRecentTransferPresence only-variant: %v", err)
	}
	if len(onlyRes.SeasonEpisodes[1]) != 0 || onlyRes.HasRows {
		t.Fatalf("仅衍生变体不应返回正片存在: %+v", onlyRes)
	}
}
