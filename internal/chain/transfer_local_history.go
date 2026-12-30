package chain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// 对只提供写入能力的历史仓储维持原行为。下载 hash 只是来源关联，不能用它判断文件是否相同。
type localTransferHistoryStore interface {
	latestLocalTransfer(ctx context.Context, src string) (*localTransferHistory, error)
	fillMissingDownloadHash(ctx context.Context, id int64, hash string) error
}

type localTransferHistory struct {
	id                     int64
	dest, mode, hash, date string
	tmdbID                 int
	mediaType              string
	srcItem, destItem      []byte
}

func (s *DBTransferHistoryStore) latestLocalTransfer(ctx context.Context, src string) (*localTransferHistory, error) {
	// 先取同源最新记录再判断结果，不能穿透最近一次失败去复用更早的成功记录。
	var h localTransferHistory
	var status bool
	var storage string
	err := s.db.QueryRow(ctx, `SELECT id, COALESCE(status, ?), COALESCE(dest_storage,''), COALESCE(dest,''),
		COALESCE(mode,''), COALESCE(download_hash,''), COALESCE(date,''), COALESCE(tmdbid,0), COALESCE(type,''),
		src_fileitem, dest_fileitem FROM transferhistory
		WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = 'local'
		ORDER BY id DESC LIMIT 1`, false, src).Scan(
		&h.id, &status, &storage, &h.dest, &h.mode, &h.hash, &h.date, &h.tmdbID, &h.mediaType, &h.srcItem, &h.destItem,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询本地整理历史: %w", err)
	}
	if !status || !strings.EqualFold(firstNonEmptyStr(storage, "local"), "local") {
		return nil, nil
	}
	return &h, nil
}

func (s *DBTransferHistoryStore) fillMissingDownloadHash(ctx context.Context, id int64, hash string) error {
	_, err := s.db.Exec(ctx, `UPDATE transferhistory SET download_hash = ? WHERE id = ? AND status = ? AND COALESCE(TRIM(download_hash),'') = ''`, hash, id, true)
	return err
}

type localHistoryFile struct {
	Size          int64                    `json:"size"`
	Mtime         int64                    `json:"mtime_unix_nano"`
	Skipped       bool                     `json:"overwrite_skipped"`
	RequestedMode TransferMode             `json:"requested_mode"`
	Companions    []localCompanionSnapshot `json:"companion_files"`
}

type localCompanionSnapshot struct {
	Source    string `json:"source"`
	Target    string `json:"target"`
	Size      int64  `json:"size"`
	SrcMtime  int64  `json:"src_mtime"`
	DestMtime int64  `json:"dest_mtime"`
}

// 不能仅凭主片未变化吞掉新增/更新的字幕和音轨。文件不可读时不复用。
func localCompanionSnapshots(files []CompanionFile, dest string) []localCompanionSnapshot {
	result := make([]localCompanionSnapshot, 0, len(files))
	for _, f := range files {
		name := filepath.Base(f.TargetName)
		src, srcErr := os.Stat(f.SrcPath)
		dst, dstErr := os.Stat(filepath.Join(filepath.Dir(dest), name))
		if srcErr != nil || dstErr != nil || !src.Mode().IsRegular() || !dst.Mode().IsRegular() || src.Size() != dst.Size() {
			return nil
		}
		result = append(result, localCompanionSnapshot{
			Source: filepath.Base(f.SrcPath), Target: name, Size: src.Size(),
			SrcMtime: src.ModTime().UnixNano(), DestMtime: dst.ModTime().UnixNano(),
		})
	}
	return result
}

func (c *TransferChain) recordLocalHistory(ctx context.Context, task TransferTask, dest string, requested TransferMode, skipped bool, errMsg string) (int64, error) {
	if c.deps.HistoryStore == nil {
		return 0, nil
	}
	rec := BuildTransferHistoryRecord(task, dest, "local", errMsg == "", errMsg)
	if skipped {
		rec.DestFileItem["overwrite_skipped"] = true
	} else if errMsg == "" && task.Mode != TransferModeLocalMove {
		// 跨盘硬链降级为复制时，保留请求模式以区分相同任务和用户主动切换模式。
		if requested != task.Mode {
			rec.DestFileItem["requested_mode"] = requested
		}
		if len(task.CompanionFiles) > 0 {
			rec.DestFileItem["companion_files"] = localCompanionSnapshots(task.CompanionFiles, dest)
		}
	}
	return c.deps.HistoryStore.InsertTransferHistory(ctx, rec)
}

// reuseLocalTransfer 只用于自动本地整理。命中时直接返回原 ID，避免删旧插新、重复刮削和再次广播完成事件。
func (c *TransferChain) reuseLocalTransfer(ctx context.Context, task TransferTask, dest string, skip bool) (int64, error) {
	store, ok := c.deps.HistoryStore.(localTransferHistoryStore)
	if !ok || task.TransferSource != "organize" || task.Manual || task.DeleteSource || task.Mode == TransferModeLocalMove ||
		task.ReplaceReason != "" || len(task.ReplaceOldTargets) > 0 || len(task.ReplaceLogIDs) > 0 || task.ForceStrmOverwrite {
		return 0, nil
	}
	// size/never 已经检查过目标。允许继续时目标缺失或需换成更大的源，避免再次 stat。
	if !skip {
		switch strings.ToLower(strings.TrimSpace(task.OverwriteMode)) {
		case "size", "never", "ignore", "skip":
			return 0, nil
		}
	}
	// 新目标不查库。复制/硬链不能把旧的软链当作已经落盘的文件。
	dst, err := os.Lstat(dest)
	if err != nil {
		return 0, nil
	}
	if task.Mode == TransferModeLocalSoftlink {
		if dst.Mode()&os.ModeSymlink == 0 {
			return 0, nil
		}
		dst, err = os.Stat(dest)
	}
	if err != nil || !dst.Mode().IsRegular() || dst.Size() <= 0 {
		return 0, nil
	}
	src, err := os.Stat(task.SrcPath)
	if err != nil || !src.Mode().IsRegular() || src.Size() <= 0 {
		return 0, nil
	}
	h, err := store.latestLocalTransfer(ctx, task.SrcPath)
	if err != nil || h == nil {
		return 0, err
	}
	if !sameLocalPathString(h.dest, dest) {
		return 0, nil
	}
	if m := task.Media; m != nil && h.tmdbID > 0 && m.TMDBID > 0 && (h.tmdbID != m.TMDBID || h.mediaType != string(m.Type)) {
		return 0, nil
	}
	if !c.matchesLocalFiles(ctx, h, task, src, dst, skip) {
		return 0, nil
	}
	if hash := strings.ToLower(strings.TrimSpace(task.DownloadHash)); hash != "" && strings.TrimSpace(h.hash) == "" {
		if err := store.fillMissingDownloadHash(ctx, h.id, hash); err != nil {
			return 0, fmt.Errorf("补齐整理历史下载关联: %w", err)
		}
	}
	return h.id, nil
}

func (c *TransferChain) matchesLocalFiles(ctx context.Context, h *localTransferHistory, task TransferTask, src, dst os.FileInfo, skip bool) bool {
	var oldSrc, oldDest localHistoryFile
	if json.Unmarshal(h.srcItem, &oldSrc) != nil || json.Unmarshal(h.destItem, &oldDest) != nil ||
		oldSrc.Size != src.Size() || oldDest.Size != dst.Size() {
		return false
	}
	if h.mode != string(task.Mode) && oldDest.RequestedMode != task.Mode {
		return false
	}
	// 上次仅按策略跳过的目标，不得阻止用户改用允许覆盖的策略。
	if !skip && (oldDest.Skipped || src.Size() != dst.Size()) {
		return false
	}
	if !skip && h.mode != string(TransferModeLocalCopy) && !os.SameFile(src, dst) {
		return false
	}
	if oldSrc.Mtime != 0 && oldDest.Mtime != 0 {
		if oldSrc.Mtime != src.ModTime().UnixNano() || oldDest.Mtime != dst.ModTime().UnixNano() {
			return false
		}
	} else {
		// 旧版历史只有秒级日期和大小。允许覆盖时还必须有未跳过的成功指纹佐证。
		recorded, valid := db.ParseTransferHistoryDate(h.date)
		if !valid || src.ModTime().Unix() > recorded.Unix() || dst.ModTime().Unix() > recorded.Unix() {
			return false
		}
		if !skip && (c.deps.MatchesLocalSource == nil || !c.deps.MatchesLocalSource(ctx, task.SrcPath, src.Size(), src.ModTime().UnixNano())) {
			return false
		}
	}
	if !skip && len(task.CompanionFiles) > 0 {
		current := localCompanionSnapshots(task.CompanionFiles, h.dest)
		if current == nil || !slices.Equal(current, oldDest.Companions) {
			return false
		}
	}
	return true
}
