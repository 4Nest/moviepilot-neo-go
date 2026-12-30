package strm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type syncCleanRefreshSpy struct {
	servers []string
	paths   []string
}

func (s *syncCleanRefreshSpy) ScheduleRefresh(_ context.Context, serverName, targetPath string, _ domain.MediaType) error {
	s.servers = append(s.servers, serverName)
	s.paths = append(s.paths, targetPath)
	return nil
}

func (s *syncCleanRefreshSpy) ScheduleDeleteRefresh(_ context.Context, serverName, targetPath string, _ domain.MediaType) error {
	s.servers = append(s.servers, serverName)
	s.paths = append(s.paths, targetPath)
	return nil
}

func TestSyncCleanDeleteRefreshUsesOwnerEmbyServer(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	strmRoot := filepath.Join(tmp, "strm")
	sub := filepath.Join(strmRoot, "strmav", "欧美视频")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(sub, "orphan.strm")
	if err := os.WriteFile(orphan, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewMemoryStore()
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath: orphan, StorageSlug: "u115", RemoteFileID: "fid-orphan",
		PickCode: "pc-orphan", MediaRelPath: "欧美视频/orphan.mkv",
		CloudPath: "/porn/porn已整理/欧美视频/orphan.mkv",
	}); err != nil {
		t.Fatal(err)
	}
	spy := &syncCleanRefreshSpy{}
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://127.0.0.1:4500/redirect",
		Store:           store,
		Refresher:       spy,
		ServerName:      "Emby",
	})
	gen := NewGenerator(writer, store, func(context.Context, string, string, string) ([]CloudEntry, error) {
		return nil, nil
	}, nil, nil, nil)
	m := SyncMapping{
		ID: "m-porn", StorageSlug: "u115", CloudDir: "/porn/porn已整理/欧美视频",
		StrmDir: strmRoot, Enabled: true, EmbyServer: "PornEmby",
	}
	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode: GenerateModeSyncClean, Mappings: []SyncMapping{m}, AllMappings: []SyncMapping{m},
	})
	if err != nil {
		t.Fatalf("RunSync: %v", err)
	}
	if st.CleanedOrphans != 1 {
		t.Fatalf("应清理 1 条孤儿，st=%+v", st)
	}
	if len(spy.servers) != 1 || spy.servers[0] != "PornEmby" {
		t.Fatalf("sync_clean 删除刷新应只发给归属映射的 EmbyServer=PornEmby，实际=%v", spy.servers)
	}
	if len(spy.paths) != 1 || spy.paths[0] != orphan {
		t.Fatalf("刷新路径异常: %v", spy.paths)
	}
}
