package api

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

const issue337TVRenameFormat = "{{title}} ({{year}})/Season {{season}}/{{title}} {{season_episode}} {{videoFormat}}{% if webSource or releaseGroup %}.{% if webSource %}{{webSource}}{% endif %}{% if webSource and releaseGroup %}@{% endif %}{% if releaseGroup %}{{releaseGroup}}{% endif %}{% endif %}{{fileExt}}"

const issue337MovieRenameFormat = "{{title}} ({{year}})/{{title}} ({{year}}) - {{videoFormat}}{% if videoCodec %}.{{videoCodec}}{% endif %}{% if audioCodec %}.{{audioCodec}}{% endif %}{% if webSource or releaseGroup %}.{% if webSource %}{{webSource}}{% endif %}{% if webSource and releaseGroup %}@{% endif %}{% if releaseGroup %}{{releaseGroup}}{% endif %}{% endif %}{{fileExt}}"

// Issue #337：目录名被改成规范名（丢失 Sxx 季线索）后，目录级识别会命中同名电影，
// 目录递归重命名随即按电影模板渲染剧集文件，且片名被换成电影条目名。
func TestIssue337_AutoRenameDirFilesLocal_PrefersFileSeasonEvidenceOverMovieRootMedia(t *testing.T) {
	const (
		dirName = "GROTESQQQUE (2026)"
		e01     = "GROTESQQQUE.S01E01.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
		e02     = "GROTESQQQUE.S01E02.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
	)
	// 目录级识别（按目录名 GROTESQQQUE (2026) 查 TMDB）命中同名电影条目
	movieMedia := &domain.MediaInfo{
		Title: "GROTESQQQUE -怪异-",
		Year:  "2026",
		Type:  domain.MediaTypeMovie,
	}
	stubMeta := &issue258StubMetadata{media: movieMedia}
	srv, _ := newIssue258TestServer(t, issue337TVRenameFormat, stubMeta)
	if err := srv.deps.DB.SetConfig(context.Background(), "MOVIE_RENAME_FORMAT", issue337MovieRenameFormat); err != nil {
		t.Fatalf("写入 MOVIE_RENAME_FORMAT 失败: %v", err)
	}

	workRoot := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{e01, e02} {
		if err := os.WriteFile(filepath.Join(workRoot, name), []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, dirName)
	if summary.RenamedFiles != 2 || summary.FailedFiles != 0 {
		t.Fatalf("批量重命名汇总不符预期: %+v", summary)
	}

	entries, err := os.ReadDir(workRoot)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	joined := strings.Join(names, "|")
	// 文件自带 S01E01/S01E02，必须按剧集模板渲染：保留季集号且不得套用电影条目的片名与电影模板尾缀
	for _, want := range []string{"S01E01", "S01E02"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("剧集文件未保留季集标记 %s: %v", want, names)
		}
	}
	if strings.Contains(joined, " - 1080p") {
		t.Fatalf("剧集文件被按电影模板渲染: %v", names)
	}
	if strings.Contains(joined, "GROTESQQQUE -怪异-") {
		t.Fatalf("剧集文件被套用同名电影条目片名: %v", names)
	}
}

// 目录名自带季线索时（原始发布目录名），目录级识别为剧集，行为不得回归。
func TestIssue337_AutoRenameDirFilesLocal_OriginalReleaseDirStillRenames(t *testing.T) {
	const (
		dirName = "GROTESQQQUE.S01.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb"
		e01     = "GROTESQQQUE.S01E01.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
	)
	stubMeta := &issue258StubMetadata{media: &domain.MediaInfo{
		Title: "GROTESQQQUE",
		Year:  "2026",
		Type:  domain.MediaTypeTV,
	}}
	srv, _ := newIssue258TestServer(t, issue337TVRenameFormat, stubMeta)
	if err := srv.deps.DB.SetConfig(context.Background(), "MOVIE_RENAME_FORMAT", issue337MovieRenameFormat); err != nil {
		t.Fatalf("写入 MOVIE_RENAME_FORMAT 失败: %v", err)
	}
	workRoot := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workRoot, e01), []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, dirName)
	if summary.RenamedFiles != 1 || summary.FailedFiles != 0 {
		t.Fatalf("批量重命名汇总不符预期: %+v", summary)
	}
	if _, err := os.Stat(filepath.Join(workRoot, "GROTESQQQUE S01E01 1080p.NF@ADWeb.mkv")); err != nil {
		t.Fatalf("期望剧集命名产物缺失: %v", err)
	}
}

// 真正的电影（无季集证据）仍走电影模板。
func TestIssue337_AutoRenameDirFilesLocal_RealMovieKeepsMovieTemplate(t *testing.T) {
	const (
		dirName = "Some Movie (2024)"
		movie   = "Some.Movie.2024.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
	)
	stubMeta := &issue258StubMetadata{media: &domain.MediaInfo{
		Title: "Some Movie",
		Year:  "2024",
		Type:  domain.MediaTypeMovie,
	}}
	srv, _ := newIssue258TestServer(t, issue337TVRenameFormat, stubMeta)
	if err := srv.deps.DB.SetConfig(context.Background(), "MOVIE_RENAME_FORMAT", issue337MovieRenameFormat); err != nil {
		t.Fatalf("写入 MOVIE_RENAME_FORMAT 失败: %v", err)
	}
	workRoot := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workRoot, movie), []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, dirName)
	if summary.RenamedFiles != 1 || summary.FailedFiles != 0 {
		t.Fatalf("批量重命名汇总不符预期: %+v", summary)
	}
	entries, err := os.ReadDir(workRoot)
	if err != nil {
		t.Fatal(err)
	}
	got := entries[0].Name()
	if !strings.Contains(got, " - 1080p") {
		t.Fatalf("电影文件未按电影模板渲染: %q", got)
	}
}

func TestDirRenameHasSeasonEpisodeEvidence(t *testing.T) {
	season, episode := 1, 2
	cases := []struct {
		name   string
		parsed *domain.ParsedMedia
		want   bool
	}{
		{"nil", nil, false},
		{"无季集线索", &domain.ParsedMedia{Title: "Some Movie"}, false},
		{"仅季号", &domain.ParsedMedia{BeginSeason: &season}, true},
		{"仅集号", &domain.ParsedMedia{BeginEpisode: &episode}, true},
		{"季集号", &domain.ParsedMedia{SeasonEpisode: "S01E02"}, true},
		{"集号列表", &domain.ParsedMedia{EpisodeList: []int{1, 2}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dirRenameHasSeasonEpisodeEvidence(tc.parsed); got != tc.want {
				t.Fatalf("dirRenameHasSeasonEpisodeEvidence = %v, want %v", got, tc.want)
			}
		})
	}
}

type issue337DynamicStubMetadata struct {
	recognizeFn func(parsed *domain.ParsedMedia) *domain.MediaInfo
	calls       int
}

func (m *issue337DynamicStubMetadata) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (m *issue337DynamicStubMetadata) RecognizeMedia(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	m.calls++
	if m.recognizeFn == nil {
		return nil, nil
	}
	res := m.recognizeFn(parsed)
	if res == nil {
		return nil, nil
	}
	cp := *res
	return &cp, nil
}

func (m *issue337DynamicStubMetadata) GetMediaDetail(context.Context, string, string, domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}

func (m *issue337DynamicStubMetadata) GetEpisodeAirDates(context.Context, int, int, int, string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (m *issue337DynamicStubMetadata) GetEpisodeGroups(context.Context, int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (m *issue337DynamicStubMetadata) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func newIssue337DynamicTestServer(t *testing.T, meta chain.MetadataGateway) *Server {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue337.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.SetConfig(ctx, "TV_RENAME_FORMAT", issue337TVRenameFormat); err != nil {
		t.Fatalf("写入 TV_RENAME_FORMAT 失败: %v", err)
	}
	if err := database.SetConfig(ctx, "MOVIE_RENAME_FORMAT", issue337MovieRenameFormat); err != nil {
		t.Fatalf("写入 MOVIE_RENAME_FORMAT 失败: %v", err)
	}
	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	return NewServer(Dependencies{
		DB:         database,
		Recognizer: engine,
		LexEngine:  engine,
		MediaChain: chain.NewMediaChain(engine, meta),
	})
}

// 回归验证：多作品聚合目录（resolveRootMedia == nil）下，首个文件的文件级识别结果不得回填 c.rootMedia 污染后续不同作品。
func TestIssue337_AutoRenameDirFilesLocal_MultiWorkDirectoryDoesNotPolluteRootMedia(t *testing.T) {
	const (
		dirName = "InboxCollection"
		fileA   = "AlphaShow.S01E01.2025.1080p.WEB-DL.x264-GroupA.mkv"
		fileB   = "BetaShow.S01E02.2025.1080p.WEB-DL.x264-GroupB.mkv"
	)
	meta := &issue337DynamicStubMetadata{
		recognizeFn: func(parsed *domain.ParsedMedia) *domain.MediaInfo {
			if parsed == nil {
				return nil
			}
			low := strings.ToLower(parsed.OrgString + " " + parsed.Title)
			switch {
			case strings.Contains(low, "alphashow"):
				return &domain.MediaInfo{Title: "Alpha Show", Year: "2025", Type: domain.MediaTypeTV}
			case strings.Contains(low, "betashow"):
				return &domain.MediaInfo{Title: "Beta Show", Year: "2025", Type: domain.MediaTypeTV}
			default:
				// 聚合目录名本身无法匹配到单一作品，resolveRootMedia 返回 nil
				return nil
			}
		},
	}
	srv := newIssue337DynamicTestServer(t, meta)

	workRoot := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{fileA, fileB} {
		if err := os.WriteFile(filepath.Join(workRoot, name), []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, dirName)
	if summary.RenamedFiles != 2 || summary.FailedFiles != 0 {
		t.Fatalf("多作品目录重命名汇总不符预期: %+v", summary)
	}
	if _, err := os.Stat(filepath.Join(workRoot, "Alpha Show S01E01 1080p.GroupA.mkv")); err != nil {
		t.Fatalf("作品 A 重命名结果缺失: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workRoot, "Beta Show S01E02 1080p.GroupB.mkv")); err != nil {
		t.Fatalf("作品 B 被作品 A 污染或缺失: %v", err)
	}
}

// 回归验证：目录级电影元数据因季集冲突被清除后，首集文件级识别返回的 TV 元数据应回填 c.rootMedia 供同目录后续集复用。
func TestIssue337_AutoRenameDirFilesLocal_ConflictFallbackReusesTVRootMedia(t *testing.T) {
	const (
		dirName = "GROTESQQQUE (2026)"
		e01     = "GROTESQQQUE.S01E01.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
		e02     = "GROTESQQQUE.S01E02.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
		e03     = "GROTESQQQUE.S01E03.2026.1080p.NF.WEB-DL.x264.DDP5.1-ADWeb.mkv"
	)
	meta := &issue337DynamicStubMetadata{
		recognizeFn: func(parsed *domain.ParsedMedia) *domain.MediaInfo {
			if parsed != nil && dirRenameHasSeasonEpisodeEvidence(parsed) {
				return &domain.MediaInfo{Title: "怪异剧集", Year: "2026", Type: domain.MediaTypeTV}
			}
			// 目录名丢失 Sxx 线索后命中同名电影
			return &domain.MediaInfo{Title: "GROTESQQQUE -怪异-", Year: "2026", Type: domain.MediaTypeMovie}
		},
	}
	srv := newIssue337DynamicTestServer(t, meta)

	workRoot := filepath.Join(t.TempDir(), dirName)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{e01, e02, e03} {
		if err := os.WriteFile(filepath.Join(workRoot, name), []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	summary := srv.autoRenameDirFilesLocal(context.Background(), workRoot, dirName)
	if summary.RenamedFiles != 3 || summary.FailedFiles != 0 {
		t.Fatalf("冲突回落复用重命名汇总不符预期: %+v", summary)
	}
	for _, ep := range []string{"S01E01", "S01E02", "S01E03"} {
		wantPath := filepath.Join(workRoot, "怪异剧集 "+ep+" 1080p.NF@ADWeb.mkv")
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("期望复用 TV 元数据产物缺失 %s: %v", wantPath, err)
		}
	}
	// 目录级识别 1 次 + 首集冲突回落识别 1 次 = 2 次；第 2、3 集直接复用回填后的 c.rootMedia
	if meta.calls != 2 {
		t.Fatalf("期望冲突回填后仅查询 2 次元数据（目录1次+首集1次），实际 calls=%d", meta.calls)
	}
}
