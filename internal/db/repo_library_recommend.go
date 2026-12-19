package db

import (
	"context"
	"strings"
)

const defaultLibraryCandidateLimit = 50000

// TransferLibraryCandidate 表示 transferhistory 中已成功整理入库的精简投影，供仪表板本地媒体库推荐聚合使用（零扫盘）。
type TransferLibraryCandidate struct {
	ID          int64
	Dest        string
	DestStorage string
	Type        string
	Category    string
	Title       string
	Year        string
	TMDBID      int
	IMDBID      string
	TVDBID      int
	DoubanID    string
	BangumiID   int
	AniListID   int
	MediaSource string
	MediaID     string
	Image       string
	Date        string
}

// MediaServerLibraryCandidate 表示 mediaserveritem 中已同步媒体服务器条目的精简投影，供本地媒体库推荐补充存量作品与海报（零扫盘）。
type MediaServerLibraryCandidate struct {
	ID            int64
	Server        string
	Library       string
	ItemID        string
	ItemType      string
	Title         string
	OriginalTitle string
	Year          string
	TMDBID        int
	IMDBID        string
	TVDBID        string // 存量 Python PG 库可能为 INTEGER，新建表为 VARCHAR，统一通过 CAST(... AS TEXT) 读取
	Path          string
	Note          string
	LstModDate    string
}

// ListSuccessfulTransferLibraryCandidates 只读查询 transferhistory 中已成功入库的记录，按最新入库时间降序返回。
func (d *DB) ListSuccessfulTransferLibraryCandidates(ctx context.Context, limit int) ([]TransferLibraryCandidate, error) {
	if d == nil {
		return []TransferLibraryCandidate{}, nil
	}
	if limit <= 0 || limit > defaultLibraryCandidateLimit {
		limit = defaultLibraryCandidateLimit
	}
	rows, err := d.Query(ctx, `
		SELECT id,
		       COALESCE(dest, ''),
		       COALESCE(dest_storage, ''),
		       COALESCE(type, ''),
		       COALESCE(category, ''),
		       COALESCE(title, ''),
		       COALESCE(year, ''),
		       COALESCE(tmdbid, 0),
		       COALESCE(imdbid, ''),
		       COALESCE(tvdbid, 0),
		       COALESCE(doubanid, ''),
		       COALESCE(bangumiid, 0),
		       COALESCE(anilistid, 0),
		       COALESCE(media_source, ''),
		       COALESCE(media_id, ''),
		       COALESCE(image, ''),
		       COALESCE(date, '')
		FROM transferhistory
		WHERE status = ?
		ORDER BY COALESCE(date, '') DESC, id DESC
		LIMIT ?
	`, true, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TransferLibraryCandidate, 0, 128)
	for rows.Next() {
		var item TransferLibraryCandidate
		if serr := rows.Scan(
			&item.ID,
			&item.Dest,
			&item.DestStorage,
			&item.Type,
			&item.Category,
			&item.Title,
			&item.Year,
			&item.TMDBID,
			&item.IMDBID,
			&item.TVDBID,
			&item.DoubanID,
			&item.BangumiID,
			&item.AniListID,
			&item.MediaSource,
			&item.MediaID,
			&item.Image,
			&item.Date,
		); serr != nil {
			continue
		}
		item.Dest = strings.TrimSpace(item.Dest)
		item.Title = strings.TrimSpace(item.Title)
		if item.Dest == "" || item.Title == "" {
			continue
		}
		item.DestStorage = strings.TrimSpace(item.DestStorage)
		item.Type = strings.TrimSpace(item.Type)
		item.Category = strings.TrimSpace(item.Category)
		item.Year = strings.TrimSpace(item.Year)
		item.IMDBID = strings.TrimSpace(item.IMDBID)
		item.DoubanID = strings.TrimSpace(item.DoubanID)
		item.MediaSource = strings.TrimSpace(item.MediaSource)
		item.MediaID = strings.TrimSpace(item.MediaID)
		item.Image = strings.TrimSpace(item.Image)
		item.Date = strings.TrimSpace(item.Date)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListMediaServerLibraryCandidates 只读查询 mediaserveritem 中已同步的媒体服务器条目，按最近同步时间降序返回。
func (d *DB) ListMediaServerLibraryCandidates(ctx context.Context, limit int) ([]MediaServerLibraryCandidate, error) {
	if d == nil {
		return []MediaServerLibraryCandidate{}, nil
	}
	if limit <= 0 || limit > defaultLibraryCandidateLimit {
		limit = defaultLibraryCandidateLimit
	}
	rows, err := d.Query(ctx, `
		SELECT id,
		       COALESCE(server, ''),
		       COALESCE(library, ''),
		       COALESCE(item_id, ''),
		       COALESCE(item_type, ''),
		       COALESCE(title, ''),
		       COALESCE(original_title, ''),
		       COALESCE(year, ''),
		       COALESCE(tmdbid, 0),
		       COALESCE(imdbid, ''),
		       COALESCE(CAST(tvdbid AS TEXT), ''),
		       COALESCE(path, ''),
		       COALESCE(CAST(note AS TEXT), ''),
		       COALESCE(lst_mod_date, '')
		FROM mediaserveritem
		ORDER BY COALESCE(lst_mod_date, '') DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]MediaServerLibraryCandidate, 0, 128)
	for rows.Next() {
		var item MediaServerLibraryCandidate
		if serr := rows.Scan(
			&item.ID,
			&item.Server,
			&item.Library,
			&item.ItemID,
			&item.ItemType,
			&item.Title,
			&item.OriginalTitle,
			&item.Year,
			&item.TMDBID,
			&item.IMDBID,
			&item.TVDBID,
			&item.Path,
			&item.Note,
			&item.LstModDate,
		); serr != nil {
			continue
		}
		item.Title = strings.TrimSpace(item.Title)
		if item.Title == "" {
			continue
		}
		item.Server = strings.TrimSpace(item.Server)
		item.Library = strings.TrimSpace(item.Library)
		item.ItemID = strings.TrimSpace(item.ItemID)
		item.ItemType = strings.TrimSpace(item.ItemType)
		item.OriginalTitle = strings.TrimSpace(item.OriginalTitle)
		item.Year = strings.TrimSpace(item.Year)
		item.IMDBID = strings.TrimSpace(item.IMDBID)
		item.TVDBID = strings.TrimSpace(item.TVDBID)
		item.Path = strings.TrimSpace(item.Path)
		item.Note = strings.TrimSpace(item.Note)
		item.LstModDate = strings.TrimSpace(item.LstModDate)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
