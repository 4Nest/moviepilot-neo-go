package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestLastSearchIsolatedPerUserAndAuthMethod(t *testing.T) {
	s := &Server{}
	ctxAdminJWT := context.WithValue(context.Background(), ctxKeyPrincipal, &Principal{
		User:       &db.User{ID: 1, Name: "admin"},
		AuthMethod: "jwt",
	})
	ctxAdminAPIToken := context.WithValue(context.Background(), ctxKeyPrincipal, &Principal{
		User:       &db.User{ID: 1, Name: "admin"},
		AuthMethod: "api_token",
	})
	ctxBob := context.WithValue(context.Background(), ctxKeyPrincipal, &Principal{
		User:       &db.User{ID: 2, Name: "bob"},
		AuthMethod: "jwt",
	})

	itemsAdmin := []indexer.SearchResultItem{{Torrent: domain.TorrentInfo{Title: "Admin.Web.1080p"}}}
	itemsAPIToken := []indexer.SearchResultItem{{Torrent: domain.TorrentInfo{Title: "Script.Token.2160p"}}}
	itemsBob := []indexer.SearchResultItem{{Torrent: domain.TorrentInfo{Title: "Bob.Show.S01E01.2160p"}}}

	s.setLastSearch(ctxAdminJWT, itemsAdmin)
	s.setLastSearch(ctxAdminAPIToken, itemsAPIToken)
	s.setLastSearch(ctxBob, itemsBob)

	if got := s.getLastSearch(ctxAdminJWT); len(got) != 1 || got[0].Torrent.Title != "Admin.Web.1080p" {
		t.Fatalf("交互式 admin 缓存不应被 API_TOKEN 或 bob 覆盖，实际=%+v", got)
	}
	if got := s.getLastSearch(ctxAdminAPIToken); len(got) != 1 || got[0].Torrent.Title != "Script.Token.2160p" {
		t.Fatalf("API_TOKEN 缓存读取异常，实际=%+v", got)
	}
	if got := s.getLastSearch(ctxBob); len(got) != 1 || got[0].Torrent.Title != "Bob.Show.S01E01.2160p" {
		t.Fatalf("bob 缓存读取异常，实际=%+v", got)
	}
	if cnt := s.lastSearchCount(); cnt != 3 {
		t.Fatalf("总缓存计数应为 3，实际=%d", cnt)
	}

	// 验证满容量时更新已有用户不会误驱逐其他用户
	for i := 0; i < maxLastSearchUsers-3; i++ {
		uCtx := context.WithValue(context.Background(), ctxKeyPrincipal, &Principal{
			User:       &db.User{ID: int64(10 + i), Name: fmt.Sprintf("u%d", i)},
			AuthMethod: "jwt",
		})
		s.setLastSearch(uCtx, []indexer.SearchResultItem{{Torrent: domain.TorrentInfo{Title: fmt.Sprintf("U%d.1080p", i)}}})
	}
	s.setLastSearch(ctxBob, []indexer.SearchResultItem{{Torrent: domain.TorrentInfo{Title: "Bob.Updated.2160p"}}})
	if got := s.getLastSearch(ctxAdminJWT); len(got) != 1 || got[0].Torrent.Title != "Admin.Web.1080p" {
		t.Fatalf("更新已有用户缓存不应误驱逐最早的 admin 缓存，实际=%+v", got)
	}

	// 验证过期条目在 lastSearchCount 与 clearLastSearch 口径一致
	s.lastSearchMu.Lock()
	ent := s.lastSearchByUser[lastSearchUserKey(ctxAdminAPIToken)]
	ent.updatedAt = time.Now().Add(-lastSearchTTL - time.Minute)
	s.lastSearchByUser[lastSearchUserKey(ctxAdminAPIToken)] = ent
	s.lastSearchMu.Unlock()

	liveCount := s.lastSearchCount()
	clearedCount := s.clearLastSearch()
	if liveCount != maxLastSearchUsers-1 || clearedCount != liveCount {
		t.Fatalf("过期项计数口径不一致: live=%d cleared=%d", liveCount, clearedCount)
	}
	if len(s.getLastSearch(ctxAdminJWT)) != 0 || len(s.getLastSearch(ctxBob)) != 0 {
		t.Fatal("清理后所有用户缓存应均为空")
	}
}
