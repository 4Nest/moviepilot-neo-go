package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug223TransferGW struct {
	failPaths map[string]error
	called    []string
}

func (g *bug223TransferGW) IsTransferred(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (g *bug223TransferGW) Transfer(_ context.Context, item FileItem) error {
	g.called = append(g.called, item.Path)
	if err, ok := g.failPaths[item.Path]; ok {
		return err
	}
	return nil
}

type bug223SubscribeGW struct {
	failTitles map[string]error
	nextID     int64
}

func (g *bug223SubscribeGW) Exists(_ context.Context, _ domain.MediaInfo) (bool, error) {
	return false, nil
}

func (g *bug223SubscribeGW) Add(_ context.Context, req SubscribeAddRequest) (*SubscribeItem, error) {
	if err, ok := g.failTitles[req.Media.Title]; ok {
		return nil, err
	}
	g.nextID++
	return &SubscribeItem{ID: g.nextID, Name: req.Media.Title}, nil
}

type bug223MediaGW struct {
	failScrape map[string]error
}

func (g *bug223MediaGW) RecognizeByMeta(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return &domain.MediaInfo{Title: "ok", Type: domain.MediaTypeMovie}, nil
}
func (g *bug223MediaGW) RecognizeByPath(_ context.Context, filePath string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	return &domain.ParsedMedia{Title: filePath}, &domain.MediaInfo{Title: filePath, Type: domain.MediaTypeMovie}, nil
}
func (g *bug223MediaGW) ScrapeMetadata(_ context.Context, file FileItem, _ *domain.ParsedMedia, _ *domain.MediaInfo) error {
	if err, ok := g.failScrape[file.Path]; ok {
		return err
	}
	return nil
}
func (g *bug223MediaGW) MediaExists(_ context.Context, _ *domain.MediaInfo) (*ExistMediaInfo, error) {
	return &ExistMediaInfo{Exists: false}, nil
}
func (g *bug223MediaGW) FetchRanking(_ context.Context, _ string) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *bug223MediaGW) FetchCustomAPI(_ context.Context, _ string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type bug223DownloadGW struct {
	failTitles map[string]error
}

func (g *bug223DownloadGW) DownloadSingle(_ context.Context, req DownloadAddRequest) (string, error) {
	if err, ok := g.failTitles[req.Torrent.TorrentInfo.Title]; ok {
		return "", err
	}
	return "hash-" + req.Torrent.TorrentInfo.Title, nil
}

func (g *bug223DownloadGW) ListTorrents(_ context.Context, _ []string, _ string) ([]DownloadTask, error) {
	return nil, nil
}

func TestBug223_PartialFailureMarksActionFailedAndKeepsSucceededOutputs(t *testing.T) {
	ctx := context.Background()

	t.Run("TransferFileAction_fileitems_partial_failure", func(t *testing.T) {
		state := NewStateAccess(nil)
		ac := NewActionContext()
		ac.FileItems = []FileItem{
			{Storage: "local", Path: "/dl/good.mkv", Name: "good.mkv"},
			{Storage: "local", Path: "/dl/bad.mkv", Name: "bad.mkv"},
		}
		res := (transferFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "tr1", Type: "TransferFileAction", Data: map[string]any{"source": "fileitems"}},
			Context: ac,
			State:   state,
			Deps: &ActionDeps{
				Transfer: &bug223TransferGW{failPaths: map[string]error{"/dl/bad.mkv": errors.New("disk full")}},
			},
		})
		if res.Success {
			t.Fatalf("期望部分失败返回 Success=false，实际 true: msg=%q", res.Message)
		}
		if !strings.Contains(res.Message, "成功 1 个") || !strings.Contains(res.Message, "失败 1 个") {
			t.Fatalf("摘要消息应保留成功与失败计数，实际=%q", res.Message)
		}
		outFiles, _ := res.Outputs["fileitems"].([]FileItem)
		if len(outFiles) != 1 || outFiles[0].Path != "/dl/good.mkv" {
			t.Fatalf("应保留已成功输出文件，实际=%+v", outFiles)
		}
		if !state.CheckCache("tr1", "/dl/good.mkv") || state.CheckCache("tr1", "/dl/bad.mkv") {
			t.Fatalf("缓存应仅记录成功项")
		}
	})

	t.Run("TransferFileAction_downloads_partial_failure", func(t *testing.T) {
		state := NewStateAccess(nil)
		ac := NewActionContext()
		ac.Downloads = []DownloadTask{
			{DownloadID: "h1", Path: "/dl/ok.mkv", Completed: true},
			{DownloadID: "h2", Path: "/dl/fail.mkv", Completed: true},
		}
		res := (transferFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "tr2", Type: "TransferFileAction", Data: map[string]any{"source": "downloads"}},
			Context: ac,
			State:   state,
			Deps: &ActionDeps{
				Transfer: &bug223TransferGW{failPaths: map[string]error{"/dl/fail.mkv": errors.New("io error")}},
			},
		})
		if res.Success {
			t.Fatalf("downloads 来源部分失败应返回 Success=false，实际 true: msg=%q", res.Message)
		}
		outFiles, _ := res.Outputs["fileitems"].([]FileItem)
		if len(outFiles) != 1 || outFiles[0].Path != "/dl/ok.mkv" {
			t.Fatalf("应保留成功整理输出，实际=%+v", outFiles)
		}
	})

	t.Run("AddSubscribeAction_partial_failure", func(t *testing.T) {
		state := NewStateAccess(nil)
		ac := NewActionContext()
		ac.Medias = []domain.MediaInfo{
			{Type: domain.MediaTypeMovie, Title: "Good Movie", Year: "2024"},
			{Type: domain.MediaTypeMovie, Title: "Bad Movie", Year: "2024"},
		}
		res := (addSubscribeAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "sub1", Type: "AddSubscribeAction"},
			Context: ac,
			State:   state,
			Deps: &ActionDeps{
				Subscribe: &bug223SubscribeGW{failTitles: map[string]error{"Bad Movie": errors.New("db error")}},
			},
		})
		if res.Success {
			t.Fatalf("添加订阅部分失败应返回 Success=false，实际 true: msg=%q", res.Message)
		}
		if !strings.Contains(res.Message, "已添加 1 个订阅") || !strings.Contains(res.Message, "失败 1") {
			t.Fatalf("摘要消息应包含成功与失败计数，实际=%q", res.Message)
		}
		outSubs, _ := res.Outputs["subscribes"].([]SubscribeItem)
		if len(outSubs) != 1 || outSubs[0].Name != "Good Movie" {
			t.Fatalf("应保留已成功添加的订阅输出，实际=%+v", outSubs)
		}
	})

	t.Run("ScrapeFileAction_partial_failure", func(t *testing.T) {
		state := NewStateAccess(nil)
		ac := NewActionContext()
		ac.FileItems = []FileItem{
			{Storage: "local", Path: "/lib/ok.mkv"},
			{Storage: "local", Path: "/lib/bad.mkv"},
		}
		res := (scrapeFileAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "sc1", Type: "ScrapeFileAction"},
			Context: ac,
			State:   state,
			Deps: &ActionDeps{
				Media: &bug223MediaGW{failScrape: map[string]error{"/lib/bad.mkv": errors.New("nfo write failed")}},
			},
		})
		if res.Success {
			t.Fatalf("刮削部分失败应返回 Success=false，实际 true: msg=%q", res.Message)
		}
		outFiles, _ := res.Outputs["fileitems"].([]FileItem)
		if len(outFiles) != 1 || outFiles[0].Path != "/lib/ok.mkv" {
			t.Fatalf("应保留已成功刮削输出，实际=%+v", outFiles)
		}
	})

	t.Run("AddDownloadAction_partial_failure", func(t *testing.T) {
		state := NewStateAccess(nil)
		ac := NewActionContext()
		ac.Torrents = []TorrentContext{
			{TorrentInfo: &domain.TorrentInfo{SiteID: 1, Title: "Good.Release.mkv"}, MediaInfo: &domain.MediaInfo{Title: "Good", Type: domain.MediaTypeMovie}},
			{TorrentInfo: &domain.TorrentInfo{SiteID: 1, Title: "Bad.Release.mkv"}, MediaInfo: &domain.MediaInfo{Title: "Bad", Type: domain.MediaTypeMovie}},
		}
		res := (addDownloadAction{}).Execute(ctx, ActionRequest{
			Action:  Action{ID: "dl1", Type: "AddDownloadAction"},
			Context: ac,
			State:   state,
			Deps: &ActionDeps{
				Download: &bug223DownloadGW{failTitles: map[string]error{"Bad.Release.mkv": errors.New("qb timeout")}},
			},
		})
		if res.Success {
			t.Fatalf("添加下载部分失败应返回 Success=false，实际 true: msg=%q", res.Message)
		}
		if !strings.Contains(res.Message, "已添加 1 个下载任务") || !strings.Contains(res.Message, "推送失败 1") {
			t.Fatalf("部分失败消息应准确体现成功 1 + 推送失败 1，实际=%q", res.Message)
		}
		outDls, _ := res.Outputs["downloads"].([]DownloadTask)
		if len(outDls) != 1 || outDls[0].Title != "Good.Release.mkv" {
			t.Fatalf("应保留已成功添加的下载任务，实际=%+v", outDls)
		}
	})
}
