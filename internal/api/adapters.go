package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// ==================== 1. MCP KeyStore 适配器（直连 db.mcpapikey + db.user） ====================

type dbMCPKeyStore struct {
	db        *db.DB
	superuser string
}

// NewDBMCPKeyStore 构建对接真实数据库的 mcp.KeyStore。
func NewDBMCPKeyStore(database *db.DB, superuser string) mcp.KeyStore {
	return &dbMCPKeyStore{db: database, superuser: superuser}
}

func userOwnerIdentity(u *db.User) string {
	return db.UserOwnerIdentity(u)
}

func (s *dbMCPKeyStore) LookupByHash(ctx context.Context, keyHash string) (*mcp.PersonalKeyAuthRecord, error) {
	k, err := s.db.GetMcpApiKeyByHash(ctx, keyHash)
	if err != nil || k == nil {
		return nil, err
	}
	u, err := s.db.GetUserByID(ctx, k.UserID)
	if err != nil || u == nil {
		return nil, err
	}
	curOwnerID := userOwnerIdentity(u)
	// 强绑定 owner_identity，防止删号重建继承旧个人令牌
	if k.OwnerIdentity != "" && curOwnerID != "" && k.OwnerIdentity != curOwnerID {
		return nil, nil
	}
	// 保持非 nil 空切片语义，防止 append([]string(nil), []string{}...) 退化为 nil 导致鉴权层误走默认全量 scopes 分支。
	scopesCopy := make([]string, len(k.Scopes))
	copy(scopesCopy, k.Scopes)
	return &mcp.PersonalKeyAuthRecord{
		KeyID:             k.KeyID,
		KeyHash:           k.KeyHash,
		KeyPrefix:         k.KeyPrefix,
		Name:              k.Name,
		Scopes:            scopesCopy,
		OwnerIdentity:     k.OwnerIdentity,
		CreatedAt:         k.CreatedAt,
		ExpiresAt:         k.ExpiresAt,
		LastUsedAt:        k.LastUsedAt,
		UserID:            u.ID,
		Username:          u.Name,
		UserActive:        u.IsActive,
		UserSuperuser:     u.IsSuperuser && u.Name == s.superuser,
		UserOwnerIdentity: curOwnerID,
	}, nil
}

func (s *dbMCPKeyStore) TouchLastUsed(ctx context.Context, keyID string, usedAt time.Time) error {
	return s.db.TouchMcpApiKeyLastUsed(ctx, keyID, usedAt)
}

// ==================== 2. Scheduler HistoryStore 适配器 ====================

type dbSchedulerHistoryStore struct {
	db *db.DB
}

// NewDBSchedulerHistoryStore 构建对接存量 schedulerhistory 表的持久化存储（按 job_id 滚动留 20 条）。
func NewDBSchedulerHistoryStore(database *db.DB) scheduler.HistoryStore {
	return &dbSchedulerHistoryStore{db: database}
}

func (s *dbSchedulerHistoryStore) Record(ctx context.Context, rec scheduler.HistoryRecord, keepPerJob int) (scheduler.HistoryRecord, error) {
	err := s.db.RecordSchedulerHistory(ctx, db.SchedulerHistoryRecord{
		JobID:      rec.JobID,
		Name:       rec.Name,
		Provider:   rec.Provider,
		Status:     rec.Status,
		Success:    rec.Success,
		StartedAt:  rec.StartedAt,
		FinishedAt: rec.FinishedAt,
		Error:      rec.Error,
	}, keepPerJob)
	return rec, err
}

func (s *dbSchedulerHistoryStore) ListRecent(ctx context.Context, limit int, failedOnly bool) ([]scheduler.HistoryRecord, error) {
	rows, err := s.db.ListSchedulerHistory(ctx, limit, failedOnly)
	if err != nil {
		return nil, err
	}
	out := make([]scheduler.HistoryRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, scheduler.HistoryRecord{
			ID:         r.ID,
			JobID:      r.JobID,
			Name:       r.Name,
			Provider:   r.Provider,
			Status:     r.Status,
			Success:    r.Success,
			StartedAt:  r.StartedAt,
			FinishedAt: r.FinishedAt,
			Error:      r.Error,
		})
	}
	return out, nil
}

func (s *dbSchedulerHistoryStore) ListByJob(ctx context.Context, jobID string, limit int) ([]scheduler.HistoryRecord, error) {
	all, err := s.ListRecent(ctx, 500, false)
	if err != nil {
		return nil, err
	}
	out := make([]scheduler.HistoryRecord, 0, limit)
	for _, r := range all {
		if r.JobID == jobID {
			out = append(out, r)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// ==================== 3. Emby DeleteConfirmStore 适配器 ====================

type dbDeleteConfirmStore struct {
	db *db.DB
}

// NewDBDeleteConfirmStore 构建对接 emby_delete_confirm 扩展表的持久化存储。
func NewDBDeleteConfirmStore(database *db.DB) mediaserver.DeleteConfirmStore {
	return &dbDeleteConfirmStore{db: database}
}

func (s *dbDeleteConfirmStore) Create(ctx context.Context, rec *mediaserver.DeleteConfirmRecord) (int64, error) {
	row := &db.EmbyDeleteConfirmRecord{
		ServerName: rec.ServerName,
		ItemID:     rec.ItemID,
		ItemName:   rec.ItemName,
		ItemPath:   rec.ItemPath,
		CloudPath:  rec.CloudPath,
		StrmPath:   rec.StrmPath,
		EventRaw:   rec.EventRaw,
		Status:     rec.Status,
		TGMsgID:    rec.TGMsgID,
	}
	id, err := s.db.CreateEmbyDeleteConfirm(ctx, row)
	rec.ID = id
	rec.CreatedAt = row.CreatedAt
	return id, err
}

func (s *dbDeleteConfirmStore) GetByID(ctx context.Context, id int64) (*mediaserver.DeleteConfirmRecord, error) {
	r, err := s.db.GetEmbyDeleteConfirmByID(ctx, id)
	if err != nil || r == nil {
		return nil, err
	}
	return toMediaServerDeleteConfirm(*r), nil
}

func (s *dbDeleteConfirmStore) ListPending(ctx context.Context) ([]mediaserver.DeleteConfirmRecord, error) {
	rows, err := s.db.ListEmbyDeleteConfirms(ctx, "pending")
	if err != nil {
		return nil, err
	}
	out := make([]mediaserver.DeleteConfirmRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, *toMediaServerDeleteConfirm(r))
	}
	return out, nil
}

func (s *dbDeleteConfirmStore) ClaimPending(ctx context.Context, id int64, toStatus string) (*mediaserver.DeleteConfirmRecord, error) {
	ok, err := s.db.ClaimEmbyDeleteConfirm(ctx, id, "pending", toStatus)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, mediaserver.ErrDeleteNotPending
	}
	rec, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, mediaserver.ErrDeleteNotPending
	}
	return rec, nil
}

func (s *dbDeleteConfirmStore) UpdateStatus(ctx context.Context, id int64, status string, tgMsgID string) error {
	return s.db.UpdateEmbyDeleteConfirmStatus(ctx, id, status, tgMsgID)
}

func (s *dbDeleteConfirmStore) UpdateLastError(ctx context.Context, id int64, lastError string) error {
	return s.db.UpdateEmbyDeleteConfirmLastError(ctx, id, lastError)
}

func (s *dbDeleteConfirmStore) ResetAllExecuting(ctx context.Context) (int64, error) {
	return s.db.ResetExecutingEmbyDeleteConfirms(ctx)
}

func (s *dbDeleteConfirmStore) ResetStaleExecuting(ctx context.Context, olderThan time.Time, excludeIDs []int64) (int64, error) {
	return s.db.ResetStaleExecutingEmbyDeleteConfirms(ctx, olderThan, excludeIDs)
}

func toMediaServerDeleteConfirm(r db.EmbyDeleteConfirmRecord) *mediaserver.DeleteConfirmRecord {
	return &mediaserver.DeleteConfirmRecord{
		ID:          r.ID,
		ServerName:  r.ServerName,
		ItemID:      r.ItemID,
		ItemName:    r.ItemName,
		ItemPath:    r.ItemPath,
		CloudPath:   r.CloudPath,
		StrmPath:    r.StrmPath,
		EventRaw:    r.EventRaw,
		Status:      r.Status,
		TGMsgID:     r.TGMsgID,
		ExecutingAt: r.ExecutingAt,
		LastError:   r.LastError,
		CreatedAt:   r.CreatedAt,
	}
}

// ==================== 4. Cloud115 TreeStore / OfflineTaskStore 适配器 ====================

type dbCloudTreeStore struct {
	db *db.DB
}

// NewDBCloudTreeStore 将 cloud_file_cache 与 LifeEvent 游标持久化至数据库。
func NewDBCloudTreeStore(database *db.DB) cloud115.CloudTreeStore {
	return &dbCloudTreeStore{db: database}
}

func (s *dbCloudTreeStore) UpsertNode(ctx context.Context, n cloud115.CloudTreeNode) error {
	return s.db.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  n.StorageSlug,
		RemoteFileID: n.RemoteFileID,
		ParentCID:    n.ParentCID,
		PickCode:     n.PickCode,
		CloudPath:    n.CloudPath,
		SHA1:         n.SHA1,
		FileSize:     n.FileSize,
		IsDir:        n.IsDir,
	})
}

func (s *dbCloudTreeStore) UpsertNodesBatch(ctx context.Context, nodes []cloud115.CloudTreeNode) error {
	if len(nodes) == 0 {
		return nil
	}
	recs := make([]db.CloudFileCacheRecord, 0, len(nodes))
	for _, n := range nodes {
		recs = append(recs, db.CloudFileCacheRecord{
			StorageSlug:  n.StorageSlug,
			RemoteFileID: n.RemoteFileID,
			ParentCID:    n.ParentCID,
			PickCode:     n.PickCode,
			CloudPath:    n.CloudPath,
			SHA1:         n.SHA1,
			FileSize:     n.FileSize,
			IsDir:        n.IsDir,
			UpdatedAt:    n.UpdatedAt,
		})
	}
	return s.db.UpsertCloudFileCacheBatch(ctx, recs)
}

func (s *dbCloudTreeStore) DeleteNode(ctx context.Context, storageSlug, remoteFileID string) error {
	return s.db.DeleteCloudFileCache(ctx, storageSlug, remoteFileID)
}

func (s *dbCloudTreeStore) DeleteSubtree(ctx context.Context, storageSlug, dirPath string) error {
	return s.db.DeleteCloudFileCacheSubtree(ctx, storageSlug, dirPath)
}

func (s *dbCloudTreeStore) RenamePathPrefix(ctx context.Context, storageSlug, oldPrefix, newPrefix string) error {
	return s.db.RenameCloudFileCachePathPrefix(ctx, storageSlug, oldPrefix, newPrefix)
}

func (s *dbCloudTreeStore) GetByFileID(ctx context.Context, storageSlug, remoteFileID string) (*cloud115.CloudTreeNode, error) {
	r, err := s.db.GetCloudFileCacheByID(ctx, storageSlug, remoteFileID)
	if err != nil || r == nil {
		return nil, err
	}
	return &cloud115.CloudTreeNode{
		StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
		PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbCloudTreeStore) GetByPath(ctx context.Context, storageSlug, cloudPath string) (*cloud115.CloudTreeNode, error) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(cloudPath, `\`, "/"))
	if trimmed == "" {
		return nil, nil
	}
	hadTrailingSlash := len(trimmed) > 1 && strings.HasSuffix(trimmed, "/")
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))

	primary := clean
	fallback := ""
	if clean != "/" {
		if hadTrailingSlash {
			primary = clean + "/"
			fallback = clean
		} else {
			primary = clean
			fallback = clean + "/"
		}
	}

	r, err := s.db.GetCloudFileCacheByPath(ctx, storageSlug, primary)
	if err != nil {
		return nil, err
	}
	if r == nil && fallback != "" {
		r, err = s.db.GetCloudFileCacheByPath(ctx, storageSlug, fallback)
		if err != nil {
			return nil, err
		}
	}
	if r == nil {
		return nil, nil
	}
	return &cloud115.CloudTreeNode{
		StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
		PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbCloudTreeStore) ListChildren(ctx context.Context, storageSlug, parentCID string) ([]cloud115.CloudTreeNode, error) {
	rows, err := s.db.ListCloudFileCacheChildren(ctx, storageSlug, parentCID)
	if err != nil {
		return nil, err
	}
	out := make([]cloud115.CloudTreeNode, 0, len(rows))
	for _, r := range rows {
		out = append(out, cloud115.CloudTreeNode{
			StorageSlug: r.StorageSlug, RemoteFileID: r.RemoteFileID, ParentCID: r.ParentCID,
			PickCode: r.PickCode, CloudPath: r.CloudPath, SHA1: r.SHA1, FileSize: r.FileSize, IsDir: r.IsDir, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *dbCloudTreeStore) GetCursor(ctx context.Context, storageSlug string) (int64, error) {
	v, ok, err := s.db.GetConfig(ctx, "Cloud115LifeCursor:"+storageSlug)
	if err != nil || !ok || v == nil {
		return 0, err
	}
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case int64:
		return n, nil
	case string:
		i, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, nil
	default:
		return 0, nil
	}
}

func (s *dbCloudTreeStore) SetCursor(ctx context.Context, storageSlug string, cursor int64) error {
	return s.db.SetConfig(ctx, "Cloud115LifeCursor:"+storageSlug, cursor)
}

type dbOfflineTaskStore struct {
	db *db.DB
}

// NewDBOfflineTaskStore 将 offline_task_track 持久化至数据库。
func NewDBOfflineTaskStore(database *db.DB) cloud115.OfflineTaskStore {
	return &dbOfflineTaskStore{db: database}
}

func (s *dbOfflineTaskStore) GetByInfoHash(ctx context.Context, storageSlug, infoHash string) (*cloud115.OfflineTaskRecord, error) {
	r, err := s.db.GetOfflineTaskTrack(ctx, storageSlug, infoHash)
	if err != nil || r == nil {
		return nil, err
	}
	st, _ := strconv.Atoi(strings.TrimSpace(r.Status))
	return &cloud115.OfflineTaskRecord{
		StorageSlug: r.StorageSlug, InfoHash: r.InfoHash, Name: r.Name, FileID: r.FileID, WPPathID: r.WPPathID,
		TargetCID: r.TargetCID, Status: st, Percent: r.Percent, TransferState: r.TransferState,
		Retries: r.Retries, LastError: r.LastError, UpdatedAt: r.UpdatedAt,
	}, nil
}

func (s *dbOfflineTaskStore) UpsertTask(ctx context.Context, rec cloud115.OfflineTaskRecord) error {
	return s.db.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug: rec.StorageSlug, InfoHash: rec.InfoHash, Name: rec.Name, FileID: rec.FileID, WPPathID: rec.WPPathID,
		TargetCID: rec.TargetCID, Status: strconv.Itoa(rec.Status), Percent: rec.Percent, TransferState: rec.TransferState,
		Retries: rec.Retries, LastError: rec.LastError, UpdatedAt: rec.UpdatedAt,
	})
}

func (s *dbOfflineTaskStore) ListTasks(ctx context.Context, storageSlug string) ([]cloud115.OfflineTaskRecord, error) {
	rows, err := s.db.ListOfflineTaskTracks(ctx, storageSlug)
	if err != nil {
		return nil, err
	}
	out := make([]cloud115.OfflineTaskRecord, 0, len(rows))
	for _, r := range rows {
		st, _ := strconv.Atoi(strings.TrimSpace(r.Status))
		out = append(out, cloud115.OfflineTaskRecord{
			StorageSlug: r.StorageSlug, InfoHash: r.InfoHash, Name: r.Name, FileID: r.FileID, WPPathID: r.WPPathID,
			TargetCID: r.TargetCID, Status: st, Percent: r.Percent, TransferState: r.TransferState,
			Retries: r.Retries, LastError: r.LastError, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

func (s *dbOfflineTaskStore) CountActive(ctx context.Context, storageSlug string) (int, error) {
	return s.db.CountActiveOfflineTaskTracks(ctx, storageSlug)
}

func (s *dbOfflineTaskStore) DeleteByInfoHash(ctx context.Context, storageSlug, infoHash string) error {
	return s.db.DeleteOfflineTaskTrackByHash(ctx, storageSlug, infoHash)
}

func (s *dbOfflineTaskStore) UpdatePendingFromPoll(ctx context.Context, upd cloud115.OfflineTaskPollUpdate) (bool, error) {
	return s.db.UpdatePendingOfflineTaskFromPoll(
		ctx,
		upd.StorageSlug,
		upd.InfoHash,
		upd.Name,
		upd.FileID,
		upd.WPPathID,
		strconv.Itoa(upd.Status),
		upd.Percent,
		upd.TransferState,
		upd.UpdateLastError,
		upd.LastError,
		upd.UpdateUpdatedAt,
		upd.UpdatedAt,
	)
}

// ==================== 5. DashboardProvider 适配器 ====================

type runtimeDashboardProvider struct {
	dl    *downloader.MultiManager
	sched *scheduler.Scheduler
}

// NewDashboardProvider 组装下载器统计与调度器清单供 /api/v1/dashboard/* 使用。
func NewDashboardProvider(dl *downloader.MultiManager, sched *scheduler.Scheduler) DashboardProvider {
	return &runtimeDashboardProvider{dl: dl, sched: sched}
}

func (p *runtimeDashboardProvider) DownloaderSummary(ctx context.Context, name string) (dlSpeed, ulSpeed, dlSize, ulSize, freeSpace int64) {
	if p.dl == nil {
		return 0, 0, 0, 0, 0
	}
	names := p.dl.ListNames()
	if name != "" {
		names = []string{name}
	}
	// BUG-176：按下载器实例名去重后逐实例累加，严禁仅凭剩余空间差值 <64MiB 猜测共享磁盘导致独立下载器漏计
	seenInstances := make(map[string]struct{}, len(names))
	for _, n := range names {
		normName := strings.ToLower(strings.TrimSpace(n))
		if normName == "" {
			continue
		}
		if _, dup := seenInstances[normName]; dup {
			continue
		}
		seenInstances[normName] = struct{}{}
		drv, err := p.dl.Get(n)
		if err != nil || drv == nil {
			continue
		}
		st, err := drv.GetTransferStats(ctx)
		if err != nil || st == nil {
			continue
		}
		dlSpeed += st.DownloadSpeed
		ulSpeed += st.UploadSpeed
		dlSize += st.DownloadData
		ulSize += st.UploadData
		if (st.HasFreeSpace || st.FreeSpace > 0) && st.FreeSpace > 0 {
			freeSpace += st.FreeSpace
		}
	}
	return
}

func (p *runtimeDashboardProvider) ScheduleList(_ context.Context) []map[string]any {
	if p.sched == nil {
		return []map[string]any{}
	}
	jobs := p.sched.List()
	out := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, map[string]any{
			"id":       j.ID,
			"name":     j.Name,
			"provider": j.Provider,
			"status":   j.Status,
			"enabled":  j.Enabled,
			"disabled": !j.Enabled,
			"trigger":  j.Trigger,
			"next_run": j.NextRun,
		})
	}
	return out
}

// ==================== 6. PluginHost Capabilities 适配器 ====================

// NewPluginCapabilities 将 L1/L2/L3 能力安全封装为 pluginhost.Capabilities（插件零直连 DB）。
func NewPluginCapabilities(
	database *db.DB,
	logs *logging.Manager,
	bus domain.EventPublisher,
	dl *downloader.MultiManager,
	ms *mediaserver.Manager,
	subChain *chain.SubscribeChain,
	subRepo *chain.DBSubscribeRepository,
	notifier domain.NotificationSender,
) pluginhost.Capabilities {
	return pluginhost.Capabilities{
		KV:                 &pluginKVAdapter{db: database},
		Config:             &pluginConfigAdapter{db: database},
		Downloader:         &pluginDownloaderAdapter{dl: dl, subChain: subChain, db: database},
		TransferSafety:     pluginhost.DomainTransferSafetyAdapter{Checker: database},
		EmbyUsers:          &pluginEmbyUserAdapter{ms: ms, db: database},
		MediaServerLibrary: &pluginMediaServerLibraryAdapter{ms: ms, db: database},
		LocalUsers:         &pluginLocalUserAdapter{db: database},
		Subscribes:         &pluginSubscribeAdapter{db: database, chain: subChain, repo: subRepo, bus: bus, logs: logs},
		Notify: pluginhost.DomainNotifyAdapter{
			Sender:           notifier,
			ApproverFunc:     makeTGApproverChecker(database),
			TemplateRenderer: makePluginNoticeTemplateRenderer(database),
			WebMessageWriter: makeWebMessageWriter(database),
		},
		Events:  bus,
		LogSink: &pluginLogSinkAdapter{logs: logs},
	}
}

func makeWebMessageWriter(database *db.DB) pluginhost.WebMessageWriter {
	if database == nil {
		return nil
	}
	return func(ctx context.Context, msg pluginhost.WebMessageInput) error {
		return database.InsertMessage(ctx, &db.MessageRow{
			Channel: msg.Channel,
			Source:  msg.Source,
			MType:   msg.MType,
			Title:   msg.Title,
			Text:    msg.Text,
			Image:   msg.Image,
			Link:    msg.Link,
			UserID:  msg.UserID,
			Action:  msg.Action,
		})
	}
}

func makePluginNoticeTemplateRenderer(database *db.DB) pluginhost.PluginNoticeTemplateRenderer {
	return func(ctx context.Context, noticeType string, vars map[string]any) (*pluginhost.RenderedPluginTemplate, bool, error) {
		if database == nil || !notify.IsPluginNoticeTypeKey(noticeType) {
			return nil, false, nil
		}
		raw, ok, err := database.GetConfig(ctx, "NotificationTemplates")
		if err != nil || !ok || raw == nil {
			return nil, false, nil
		}
		tplMap, ok := raw.(map[string]any)
		if !ok {
			return nil, false, nil
		}
		tplRaw, exists := tplMap[noticeType]
		if !exists || tplRaw == nil || strings.TrimSpace(fmt.Sprint(tplRaw)) == "" {
			return nil, false, nil
		}
		safeVars := notify.SanitizeTemplateVars(vars)
		rendered, rerr := notify.RenderNotificationTemplate(tplRaw, safeVars)
		if rerr != nil {
			return nil, false, rerr
		}
		return &pluginhost.RenderedPluginTemplate{
			Title:        rendered.Title,
			Text:         rendered.Text,
			Image:        rendered.Image,
			Link:         rendered.Link,
			ParseMode:    rendered.ParseMode,
			RichHTML:     rendered.RichHTML,
			RichMarkdown: rendered.RichMarkdown,
		}, true, nil
	}
}

func makeTGApproverChecker(database *db.DB) func(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error) {
	return func(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error) {
		uid := strings.TrimSpace(req.UserID)
		uname := strings.TrimPrefix(strings.TrimSpace(req.Username), "@")
		if uid == "" && uname == "" {
			return false, nil
		}
		matchList := func(raw string) bool {
			for _, tok := range strings.FieldsFunc(raw, func(r rune) bool {
				return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
			}) {
				clean := strings.TrimPrefix(strings.TrimSpace(tok), "@")
				if clean == "" {
					continue
				}
				if uid != "" && clean == uid {
					return true
				}
				if uname != "" && strings.EqualFold(clean, uname) {
					return true
				}
			}
			return false
		}
		// 严禁将请求中的 req.PluginChatID（会话 chat_id）直接当作审批人用户 ID/用户名放行，
		// 避免 Telegram 私聊 chat_id == user_id 导致任意非管理员通过审批校验；
		// 审批人身份必须且只能依据已启用 Telegram 渠道的管理员配置核验。
		if database == nil {
			return false, nil
		}
		// 2. 读取 systemconfig.Notifications 中的全部已启用 Telegram 渠道管理员 / 主接收人
		raw, ok, err := database.GetConfig(ctx, "Notifications")
		if err != nil || !ok || raw == nil {
			return false, nil
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return false, nil
		}
		var list []map[string]any
		if err := json.Unmarshal(b, &list); err != nil {
			return false, nil
		}
		var appendConfigVal func(dst *[]string, v any)
		appendConfigVal = func(dst *[]string, v any) {
			if v == nil {
				return
			}
			switch x := v.(type) {
			case string:
				if s := strings.TrimSpace(x); s != "" {
					*dst = append(*dst, s)
				}
			case json.Number:
				if s := strings.TrimSpace(x.String()); s != "" {
					*dst = append(*dst, s)
				}
			case float64:
				if !math.IsNaN(x) && !math.IsInf(x, 0) {
					if math.Trunc(x) == x {
						*dst = append(*dst, strconv.FormatInt(int64(x), 10))
					} else {
						*dst = append(*dst, strconv.FormatFloat(x, 'f', -1, 64))
					}
				}
			case int:
				*dst = append(*dst, strconv.Itoa(x))
			case int64:
				*dst = append(*dst, strconv.FormatInt(x, 10))
			case uint64:
				*dst = append(*dst, strconv.FormatUint(x, 10))
			case []string:
				for _, item := range x {
					appendConfigVal(dst, item)
				}
			case []any:
				for _, item := range x {
					appendConfigVal(dst, item)
				}
			default:
				if s := strings.TrimSpace(fmt.Sprintf("%v", v)); s != "" && s != "<nil>" {
					*dst = append(*dst, s)
				}
			}
		}
		extractConfigVals := func(cfgMap map[string]any, keys ...string) string {
			var parts []string
			for k, v := range cfgMap {
				for _, target := range keys {
					if strings.EqualFold(strings.TrimSpace(k), target) {
						appendConfigVal(&parts, v)
						break
					}
				}
			}
			return strings.Join(parts, ",")
		}
		extractPrivateChatVals := func(cfgMap map[string]any, keys ...string) string {
			raw := extractConfigVals(cfgMap, keys...)
			if raw == "" {
				return ""
			}
			var privateIDs []string
			for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
				return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
			}) {
				tok := strings.TrimSpace(part)
				if tok == "" || strings.HasPrefix(tok, "-") {
					// 群聊/频道负 ID 严禁回退作为审批人，避免未配置 TELEGRAM_ADMINS 时放宽边界
					continue
				}
				privateIDs = append(privateIDs, tok)
			}
			return strings.Join(privateIDs, ",")
		}
		checkChannelCfg := func(cfgMap map[string]any) bool {
			if cfgMap == nil {
				return false
			}
			admins := extractConfigVals(cfgMap, "TELEGRAM_ADMINS", "TG_ADMINS", "admin_user_ids", "admins", "admin_users", "admin")
			if strings.TrimSpace(admins) != "" {
				return matchList(admins)
			}
			// 未单独配置 admins 时，仅允许回退匹配非负单聊主 chat_id / userid；严禁回退 TELEGRAM_USERS 或群聊负 ID
			chats := extractPrivateChatVals(cfgMap, "TELEGRAM_CHAT_ID", "TG_CHAT_ID", "chat_id", "userid")
			return matchList(chats)
		}

		isTelegramType := func(rawType string) bool {
			t := strings.ToLower(strings.TrimSpace(rawType))
			return t == "telegram" || t == "tg"
		}

		sourceFilter := strings.TrimSpace(req.Source)
		matchedAnyChannel := false
		for _, item := range list {
			if enabled, exists := item["enabled"].(bool); exists && !enabled {
				continue
			}
			tp, _ := item["type"].(string)
			if !isTelegramType(tp) {
				continue
			}
			chName, _ := item["name"].(string)
			if sourceFilter != "" && !strings.EqualFold(sourceFilter, "telegram") && !strings.EqualFold(strings.TrimSpace(chName), sourceFilter) {
				continue
			}
			matchedAnyChannel = true
			cfgMap, _ := item["config"].(map[string]any)
			if checkChannelCfg(cfgMap) {
				return true, nil
			}
		}
		// 若带 sourceFilter 未命中具体渠道名，放宽到所有已启用 Telegram 渠道再试一次
		if !matchedAnyChannel && sourceFilter != "" {
			for _, item := range list {
				if enabled, exists := item["enabled"].(bool); exists && !enabled {
					continue
				}
				tp, _ := item["type"].(string)
				if !isTelegramType(tp) {
					continue
				}
				cfgMap, _ := item["config"].(map[string]any)
				if checkChannelCfg(cfgMap) {
					return true, nil
				}
			}
		}
		return false, nil
	}
}

type pluginKVAdapter struct{ db *db.DB }

func (a *pluginKVAdapter) GetPluginData(ctx context.Context, pluginID, key string) (any, bool, error) {
	return a.db.GetPluginData(ctx, pluginID, key)
}
func (a *pluginKVAdapter) SetPluginData(ctx context.Context, pluginID, key string, value any) error {
	return a.db.SetPluginData(ctx, pluginID, key, value)
}
func (a *pluginKVAdapter) DeletePluginData(ctx context.Context, pluginID, key string) error {
	return a.db.DeletePluginData(ctx, pluginID, key)
}
func (a *pluginKVAdapter) DeleteAllPluginData(ctx context.Context, pluginID string) error {
	return a.db.DeletePluginData(ctx, pluginID, "")
}

type pluginConfigAdapter struct{ db *db.DB }

func parsePluginConfigMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	switch raw := v.(type) {
	case map[string]any:
		return raw, true
	case string:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			return nil, false
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil && m != nil {
			return m, true
		}
	}
	return nil, false
}

const pluginConfigMigratedPrefix = "PluginConfigMigrated:"

func (a *pluginConfigAdapter) isLegacyMigrated(ctx context.Context, cleanID string) (bool, error) {
	v, ok, err := a.db.GetConfig(ctx, pluginConfigMigratedPrefix+cleanID)
	if err != nil || !ok || v == nil {
		return false, err
	}
	switch x := v.(type) {
	case bool:
		return x, nil
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true") || strings.TrimSpace(x) == "1", nil
	case float64:
		return x != 0, nil
	case int:
		return x != 0, nil
	case int64:
		return x != 0, nil
	default:
		return false, nil
	}
}

func (a *pluginConfigAdapter) markLegacyMigrated(ctx context.Context, cleanID string) error {
	return a.db.SetConfig(ctx, pluginConfigMigratedPrefix+cleanID, true)
}

func (a *pluginConfigAdapter) GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error) {
	cleanID := strings.TrimSpace(pluginID)
	if a.db == nil || cleanID == "" {
		return map[string]any{}, nil
	}
	newKey := "PluginConfig:" + cleanID
	v, ok, err := a.db.GetConfig(ctx, newKey)
	if err != nil {
		return map[string]any{}, err
	}
	if ok {
		if m, isMap := parsePluginConfigMap(v); isMap && len(m) > 0 {
			return m, nil
		}
	}
	// 若已执行过迁移、显式保存（含保存空配置 {}）或重置/删除配置，则严禁再回退老键 plugin.<id> 复活旧配置
	migrated, merr := a.isLegacyMigrated(ctx, cleanID)
	if merr != nil {
		return map[string]any{}, merr
	}
	if migrated {
		if ok {
			if m, isMap := parsePluginConfigMap(v); isMap {
				return m, nil
			}
		}
		return map[string]any{}, nil
	}
	// 首次回退兼容 Python 老版 MoviePilot 插件配置键（如 plugin.SeedCleaner / plugin.EmbyUserManager）
	legacyKey := "plugin." + cleanID
	lv, lok, lerr := a.db.GetConfig(ctx, legacyKey)
	if lerr != nil {
		return map[string]any{}, lerr
	}
	if lok {
		if m, isMap := parsePluginConfigMap(lv); isMap && len(m) > 0 {
			// 热迁移同步一份至新键 PluginConfig:<ID> 并记录迁移标记，同时完整保留旧键 plugin.<ID> 不破坏原配置
			if serr := a.db.SetConfig(ctx, newKey, m); serr == nil {
				_ = a.markLegacyMigrated(ctx, cleanID)
			}
			return m, nil
		}
	}
	if ok {
		if m, isMap := parsePluginConfigMap(v); isMap {
			return m, nil
		}
	}
	return map[string]any{}, nil
}
func (a *pluginConfigAdapter) SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error {
	cleanID := strings.TrimSpace(pluginID)
	if a.db == nil || cleanID == "" {
		return nil
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	if err := a.db.SetConfig(ctx, "PluginConfig:"+cleanID, cfg); err != nil {
		return err
	}
	// 显式写入配置（含空配置 {}）后标记已迁移，禁止后续回退老键 plugin.<ID>
	return a.markLegacyMigrated(ctx, cleanID)
}
func (a *pluginConfigAdapter) DeletePluginConfig(ctx context.Context, pluginID string) error {
	cleanID := strings.TrimSpace(pluginID)
	if a.db == nil || cleanID == "" {
		return nil
	}
	errDel := a.db.DeleteConfig(ctx, "PluginConfig:"+cleanID)
	// 重置或卸载清除配置后标记已迁移，防止下次读取从遗留 plugin.<ID> 复活旧配置
	errMark := a.markLegacyMigrated(ctx, cleanID)
	return errors.Join(errDel, errMark)
}

var (
	_ pluginhost.DownloaderControlGateway         = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderAwareSavePathValidator = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderHostPathBinder         = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderLocalRootProvider      = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderFilesGateway           = (*pluginDownloaderAdapter)(nil)
)

type pluginDownloaderAdapter struct {
	mu         sync.RWMutex
	dl         *downloader.MultiManager
	subChain   *chain.SubscribeChain
	cfg        *config.Manager
	db         *db.DB
	configDir  string
	pluginsDir string
}

func (a *pluginDownloaderAdapter) ValidatesDownloaderSavePath() bool {
	return true
}

func (a *pluginDownloaderAdapter) BindHostPaths(configDir, pluginsDir string) {
	a.mu.Lock()
	if cd := strings.TrimSpace(configDir); cd != "" {
		a.configDir = cd
	}
	if pd := strings.TrimSpace(pluginsDir); pd != "" {
		a.pluginsDir = pd
	}
	a.mu.Unlock()
}

func (a *pluginDownloaderAdapter) setDB(database *db.DB) {
	a.mu.Lock()
	if database != nil {
		a.db = database
	}
	a.mu.Unlock()
}

func (a *pluginDownloaderAdapter) getConfigStore() domain.SystemConfigStore {
	a.mu.RLock()
	database := a.db
	cfg := a.cfg
	a.mu.RUnlock()
	if database != nil {
		return database
	}
	if cfg != nil && cfg.Store != nil {
		return cfg.Store
	}
	return nil
}

func (a *pluginDownloaderAdapter) setConfig(cfg *config.Manager) {
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
}

func (a *pluginDownloaderAdapter) getConfig() *config.Manager {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	return cfg
}

func (a *pluginDownloaderAdapter) setSubChain(subChain *chain.SubscribeChain) {
	a.mu.Lock()
	a.subChain = subChain
	a.mu.Unlock()
}

func (a *pluginDownloaderAdapter) getSubChain() *chain.SubscribeChain {
	a.mu.RLock()
	sc := a.subChain
	a.mu.RUnlock()
	return sc
}

func (a *pluginDownloaderAdapter) ListDownloaders(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	if a.dl == nil {
		return []pluginsdk.DownloaderSnapshot{}, nil
	}
	names := a.dl.ListNames()
	out := make([]pluginsdk.DownloaderSnapshot, 0, len(names))
	for _, name := range names {
		drv, err := a.dl.Get(name)
		if err != nil || drv == nil {
			continue
		}
		snap := pluginsdk.DownloaderSnapshot{Name: name, Type: drv.Type()}
		if st, err := drv.GetTransferStats(ctx); err == nil && st != nil {
			if st.HasFreeSpace || st.FreeSpace > 0 {
				fs := float64(st.FreeSpace)
				snap.FreeSpace = &fs
			}
			snap.DownloadSpeed = float64(st.DownloadSpeed)
			snap.UploadSpeed = float64(st.UploadSpeed)
		}
		if items, err := drv.ListTorrents(ctx, downloader.ListFilter{IncludeTrackers: true}); err == nil {
			var trackerMsgs map[string]string
			if msgFetcher, ok := drv.(interface {
				FetchTrackerMessages(context.Context, []string) map[string]string
			}); ok {
				var priorityHashes, normalHashes []string
				for _, t := range items {
					if strings.TrimSpace(t.Hash) == "" || strings.TrimSpace(t.TrackerMsg) != "" || t.TrackerDetailsLoaded {
						continue
					}
					if strings.TrimSpace(t.Tracker) == "" || strings.TrimSpace(t.ErrorString) != "" {
						priorityHashes = append(priorityHashes, t.Hash)
					} else {
						normalHashes = append(normalHashes, t.Hash)
					}
				}
				missingTrackerHashes := append(priorityHashes, normalHashes...)
				if len(missingTrackerHashes) > 0 {
					tCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
					const batchSize = 60
					for start := 0; start < len(missingTrackerHashes); start += batchSize {
						if tCtx.Err() != nil {
							break
						}
						end := start + batchSize
						if end > len(missingTrackerHashes) {
							end = len(missingTrackerHashes)
						}
						batchMsgs := msgFetcher.FetchTrackerMessages(tCtx, missingTrackerHashes[start:end])
						if batchMsgs == nil {
							// 底层驱动不支持 FetchTrackerMessages（如 loggedDownloader 包装 TR/rTorrent），立即短路避免空转
							break
						}
						if len(batchMsgs) > 0 {
							if trackerMsgs == nil {
								trackerMsgs = make(map[string]string, len(batchMsgs))
							}
							for h, m := range batchMsgs {
								trackerMsgs[strings.ToLower(strings.TrimSpace(h))] = m
							}
						}
					}
					cancel()
				}
			}
			torrents := make([]map[string]any, 0, len(items))
			for _, t := range items {
				trackerMsg := strings.TrimSpace(t.TrackerMsg)
				if trackerMsg == "" && len(trackerMsgs) > 0 {
					trackerMsg = trackerMsgs[strings.ToLower(strings.TrimSpace(t.Hash))]
				}
				rawState := strings.TrimSpace(t.RawState)
				state := t.State
				if strings.EqualFold(rawState, "stalledUP") {
					state = "stalled"
				}
				completed := isPluginTorrentCompleted(t)
				queueWaiting := isPluginTorrentQueueWaiting(t, completed)
				rawTrackers := make([]string, 0, len(t.Trackers)+1)
				rawTrackers = append(rawTrackers, t.Trackers...)
				if strings.TrimSpace(t.Tracker) != "" {
					rawTrackers = append(rawTrackers, t.Tracker)
				}
				cleanTrackers := pluginhost.SanitizePluginTrackerURLs(rawTrackers)
				cleanTracker := pluginhost.SanitizePluginTrackerURL(t.Tracker)
				if cleanTracker == "" && len(cleanTrackers) > 0 {
					cleanTracker = cleanTrackers[0]
				}
				row := map[string]any{
					"hash":          t.Hash,
					"name":          t.Name,
					"size":          t.Size,
					"progress":      t.Progress,
					"ratio":         t.Ratio,
					"uploaded":      t.Uploaded,
					"downloaded":    t.Downloaded,
					"state":         state,
					"raw_state":     rawState,
					"completed":     completed,
					"queue_waiting": queueWaiting,
					"save_path":     t.SavePath,
					"content_path":  t.ContentPath,
					"tags":          t.Tags,
					"category":      t.Category,
					"added_on":      t.AddedOn,
					"completion_on": t.CompletionOn,
					"seeding_time":  t.SeedingTime,
					"last_activity": t.LastActivity,
					"upspeed":       t.UploadSpeed,
					"dlspeed":       t.DownloadSpeed,
					"tracker":       cleanTracker,
					"tracker_msg":   trackerMsg,
					"error_string":  t.ErrorString,
				}
				if len(cleanTrackers) > 0 {
					row["trackers"] = cleanTrackers
				}
				if infoHashV1 := downloader.NormalizeHash(t.InfoHashV1); infoHashV1 != "" {
					row["infohash_v1"] = infoHashV1
				}
				if infoHashV2 := downloader.NormalizeHash(t.InfoHashV2); infoHashV2 != "" {
					row["infohash_v2"] = infoHashV2
				}
				if t.TotalSize > 0 {
					row["total_size"] = t.TotalSize
				}
				if t.SelectedSize != nil {
					row["selected_size"] = *t.SelectedSize
				}
				if t.HasUnwantedFiles != nil {
					row["has_unwanted_files"] = *t.HasUnwantedFiles
				}
				if t.AllFilesComplete != nil {
					row["all_files_complete"] = *t.AllFilesComplete
				}
				torrents = append(torrents, row)
			}
			snap.Torrents = torrents
		} else {
			snap.Error = err.Error()
		}
		out = append(out, snap)
	}
	return out, nil
}

// ListDownloaderFiles 读取指定下载器种子的文件清单（仅 qBittorrent 支持，供插件只读核对路径独占/硬链接）。
func (a *pluginDownloaderAdapter) ListDownloaderFiles(ctx context.Context, req pluginsdk.DownloaderFilesRequest) (*pluginsdk.DownloaderFilesResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	// 下载器接口已通用定义 GetTorrentFiles，但当前仅 qBittorrent 驱动实现（/api/v2/torrents/files）；
	// 其余驱动统一返回 501，由 SDK 包装为 ErrUnsupportedCapability，待驱动实现后再放开。
	if drv.Type() != downloader.TypeQBittorrent {
		return nil, pluginhost.ErrDownloaderUnsupported
	}
	hash := strings.ToLower(strings.TrimSpace(req.Hash))
	if hash == "" {
		return nil, fmt.Errorf("%w: 缺少种子 hash", pluginhost.ErrDownloaderBadRequest)
	}
	files, err := drv.GetTorrentFiles(ctx, hash)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.DownloaderFileItem, 0, len(files))
	for _, f := range files {
		out = append(out, pluginsdk.DownloaderFileItem{Index: f.Index, Name: f.Name, Size: f.Size})
	}
	return &pluginsdk.DownloaderFilesResponse{Downloader: dlName, Hash: hash, Files: out}, nil
}

// normalizePluginTorrentStateToken 将下载器状态字符串归一化为小写下划线形式，
// 以便同时兼容 "download pending"、"download-pending" 与 "download_pending" 等写法。
func normalizePluginTorrentStateToken(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, "_")
}

// isExplicitCompletedRawState 判断下载器原始状态是否明确代表已完成下载/进入做种阶段。
// qBittorrent 全部 *UP 状态（含 stalledUP/queuedUP/pausedUP/stoppedUP/uploading/forcedUP/checkingUP）、
// Transmission 的 seeding/seed_pending/seed pending 以及 rTorrent 的 complete 均属完成态。
func isExplicitCompletedRawState(rawState string) bool {
	switch normalizePluginTorrentStateToken(rawState) {
	case "uploading", "stalledup", "queuedup", "forcedup", "checkingup", "pausedup", "stoppedup",
		"seeding", "seed_pending", "complete", "completed", "finished":
		return true
	default:
		return false
	}
}

// isExplicitIncompleteRawState 判断下载器原始状态是否明确代表尚未完成下载阶段。
func isExplicitIncompleteRawState(rawState string) bool {
	switch normalizePluginTorrentStateToken(rawState) {
	case "downloading", "stalleddl", "queueddl", "queued_dl", "pauseddl", "stoppeddl",
		"forceddl", "checkingdl", "metadl", "allocating", "missingfiles", "error",
		"download_pending", "check_pending", "checking",
		"queued", "queued_for_download", "pending_download":
		return true
	default:
		return false
	}
}

// isPluginTorrentCompleted 严谨判定下载器快照中的种子是否已完成下载或处于完成做种态。
// 注意：TorrentItem.Completed 为已下载字节数（int64），切忌用 t.Completed > 0 判定完成态，
// 否则部分下载中的种子会误判为已完成。
func isPluginTorrentCompleted(t downloader.TorrentItem) bool {
	if t.IsCompleted {
		return true
	}
	if isExplicitCompletedRawState(t.RawState) {
		return true
	}
	switch normalizePluginTorrentStateToken(t.State) {
	case "seeding", "completed", "complete", "uploading":
		return true
	}
	// 处于明确未完成下载原始态时，绝不被历史 CompletionOn 或部分字节误判完成；仅当进度明确达到 100% 才视为完成。
	if isExplicitIncompleteRawState(t.RawState) {
		return t.Progress >= 100
	}
	if t.Progress >= 100 {
		return true
	}
	if t.Progress > 0 && t.Progress < 100 {
		return false
	}
	if t.Size > 0 {
		if t.Completed >= t.Size {
			return true
		}
		if t.Completed > 0 {
			return false
		}
	}
	return t.CompletionOn > 0
}

// isPluginTorrentQueueWaiting 宿主侧统一判定种子是否处于“下载排队等待”状态。
// 覆盖 qBittorrent 的 queuedDL、Transmission 的 download_pending / download pending，
// 以及未完成任务上的通用 queued 原始状态；做种排队（queuedUP / seed_pending）恒返回 false。
func isPluginTorrentQueueWaiting(t downloader.TorrentItem, completed bool) bool {
	if completed {
		return false
	}
	matchQueue := func(raw string) bool {
		switch normalizePluginTorrentStateToken(raw) {
		case "queueddl", "queued_dl", "download_pending", "queued", "queued_for_download", "pending_download":
			return true
		default:
			return false
		}
	}
	if matchQueue(t.RawState) {
		return true
	}
	if strings.TrimSpace(t.RawState) == "" {
		return matchQueue(t.State)
	}
	return false
}

var (
	_ pluginhost.DownloaderDeleteGuard         = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderTagInventoryGateway = (*pluginDownloaderAdapter)(nil)
	_ pluginhost.DownloaderSyncChangesGateway  = (*pluginDownloaderAdapter)(nil)
)

// GuardsDeleteByAddedOn 声明 DeleteTorrent 支持 added_on 代际校验（downloader.delete_guard.v1）。
func (a *pluginDownloaderAdapter) GuardsDeleteByAddedOn() bool { return true }

// checkTorrentAddedOn 校验当前任务与插件扫描到的是否为同一代任务；返回非空字符串表示必须拒绝删除及其原因。
func checkTorrentAddedOn(expected *int64, current int64) string {
	switch {
	case expected == nil:
		return ""
	case *expected <= 0:
		return "added_on 必须为正整数（Unix 秒），已拒绝删除"
	case current <= 0:
		return "下载器未提供当前任务的 added_on，无法完成代际校验，已拒绝删除"
	case current != *expected:
		return fmt.Sprintf("下载任务 added_on 不匹配（期望 %d，当前 %d），任务可能已被重新添加，已拒绝删除", *expected, current)
	default:
		return ""
	}
}

func (a *pluginDownloaderAdapter) DeleteTorrent(ctx context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	if a.dl == nil {
		return false, "下载器未初始化", nil
	}
	normHash := downloader.NormalizeHash(req.Hash)
	if len(downloader.TorrentHashCandidates(normHash)) == 0 {
		return false, "非法的下载任务 hash", nil
	}
	drv, err := a.dl.Get(strings.TrimSpace(req.Downloader))
	if err != nil || drv == nil {
		return false, "未找到下载器: " + req.Downloader, nil
	}
	matchedItem, targetHash, found, lerr := findTorrentInDriver(ctx, drv, normHash)
	if lerr != nil {
		return false, lerr.Error(), lerr
	}
	if !found {
		return false, "下载任务不存在: " + normHash, nil
	}
	if reason := checkTorrentAddedOn(req.AddedOn, matchedItem.AddedOn); reason != "" {
		return false, reason, nil
	}
	res, err := drv.RemoveTorrents(ctx, []string{targetHash}, req.DeleteFiles)
	if err != nil {
		return false, err.Error(), err
	}
	deleted := res != nil && res.DeletedCount > 0
	if deleted {
		releaseSubscribeLeasesForTorrent(a.getSubChain(), normHash, targetHash, matchedItem)
	}
	return deleted, "ok", nil
}

func (a *pluginDownloaderAdapter) buildSavePathGuardOptions() (domain.PathGuardOptions, domain.DownloaderHardGuardOptions, []string) {
	a.mu.RLock()
	cfg := a.cfg
	boundConfigDir := strings.TrimSpace(a.configDir)
	boundPluginsDir := strings.TrimSpace(a.pluginsDir)
	a.mu.RUnlock()

	var (
		configDirs   []string
		pluginsDirs  []string
		blockedFiles []string
	)
	appendUnique := func(dst *[]string, raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		for _, existing := range *dst {
			if existing == p {
				return
			}
		}
		*dst = append(*dst, p)
	}

	if cfg != nil && cfg.Bootstrap != nil {
		if cd := strings.TrimSpace(cfg.Bootstrap.ConfigDir); cd != "" {
			appendUnique(&configDirs, cd)
		}
		if dbp := strings.TrimSpace(cfg.Bootstrap.DBSQLitePath); dbp != "" {
			appendUnique(&blockedFiles, dbp)
			appendUnique(&blockedFiles, dbp+"-wal")
			appendUnique(&blockedFiles, dbp+"-shm")
		}
		if envp := strings.TrimSpace(cfg.Bootstrap.EnvFilePath); envp != "" {
			appendUnique(&blockedFiles, envp)
		}
	}
	if boundConfigDir != "" {
		appendUnique(&configDirs, boundConfigDir)
	}
	if boundPluginsDir != "" {
		appendUnique(&pluginsDirs, boundPluginsDir)
	}
	for _, cd := range configDirs {
		appendUnique(&pluginsDirs, filepath.Join(cd, "plugins"))
		appendUnique(&blockedFiles, filepath.Join(cd, "app.env"))
		appendUnique(&blockedFiles, filepath.Join(cd, ".secret_key"))
		appendUnique(&blockedFiles, filepath.Join(cd, "user.db"))
		appendUnique(&blockedFiles, filepath.Join(cd, "user.db-wal"))
		appendUnique(&blockedFiles, filepath.Join(cd, "user.db-shm"))
	}

	defaultOpts := domain.PathGuardOptions{
		ProtectedDirs:  append(append([]string(nil), configDirs...), pluginsDirs...),
		ProtectedFiles: append([]string(nil), blockedFiles...),
	}
	hardOpts := domain.DownloaderHardGuardOptions{
		ExactBlockedDirs: configDirs,
		BlockedSubtrees:  pluginsDirs,
		BlockedFiles:     blockedFiles,
	}
	return defaultOpts, hardOpts, configDirs
}

// prepareSavePathCheck 执行下载器 save_path 的前置校验：
//  1. 空路径直接放行；
//  2. 先执行永不豁免的硬安全底线校验（控制字符/..穿越/非绝对路径/根目录/敏感段名/核心系统目录/ConfigDir本身/PluginsDir/DB及敏感文件）；
//  3. 再走零额外 RPC 开销的默认严格 PathGuard 快速路径；通过则 fastOK=true，未通过则由调用方继续匹配下载器白名单。
func (a *pluginDownloaderAdapter) prepareSavePathCheck(raw string) (string, bool, error) {
	sp := strings.TrimSpace(raw)
	if sp == "" {
		return "", true, nil
	}
	defaultOpts, hardOpts, _ := a.buildSavePathGuardOptions()
	clean, status, msg := domain.ValidateDownloaderSavePathHardBaseline(sp, hardOpts)
	if status != domain.PathStatusOK {
		if status == domain.PathStatusForbidden {
			return "", false, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderPolicyDenied, msg)
		}
		return "", false, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderBadRequest, msg)
	}
	// 快速路径：直接通过原有严格 PathGuard 且非受保护目录或其祖先目录时零额外 RPC 放行
	if _, dStatus, _ := domain.ValidateSafeLocalPath(clean, defaultOpts); dStatus == domain.PathStatusOK &&
		!domain.IsProtectedOrAncestorPath(clean, defaultOpts) {
		return clean, true, nil
	}
	return clean, false, nil
}

func extractLocalDownloadWhitelistPath(raw, storage string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	hasLocalPrefix := len(trimmed) > 6 && strings.EqualFold(trimmed[:6], "local:")
	st := strings.ToLower(strings.TrimSpace(storage))
	if st != "" && st != "local" && !hasLocalPrefix {
		return ""
	}
	p := stripLocalStoragePrefix(trimmed)
	if p == "" {
		return ""
	}
	// 排除带其他云盘存储前缀（如 u115:/...、cloud139:/...）的非本地路径
	if idx := strings.IndexByte(p, ':'); idx > 1 {
		prefix := p[:idx]
		if !strings.ContainsAny(prefix, `/\`) {
			return ""
		}
	}
	return p
}

func appendDownloaderConfigMappingRoots(dst *[]string, raw any) {
	if raw == nil {
		return
	}
	appendPair := func(remote, local string) {
		if p := extractLocalDownloadWhitelistPath(remote, "local"); p != "" {
			*dst = append(*dst, p)
		}
		if p := extractLocalDownloadWhitelistPath(local, "local"); p != "" {
			*dst = append(*dst, p)
		}
	}
	parseLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return
		}
		searchStart := 0
		if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
			searchStart = 2
		}
		relIdx := strings.IndexByte(trimmed[searchStart:], ':')
		if relIdx <= 0 {
			return
		}
		idx := searchStart + relIdx
		appendPair(trimmed[:idx], trimmed[idx+1:])
	}
	parseText := func(text string) {
		for _, seg := range strings.FieldsFunc(text, func(r rune) bool {
			return r == '\n' || r == '\r' || r == ';'
		}) {
			parseLine(seg)
		}
	}

	switch v := raw.(type) {
	case []downloader.PathMapping:
		for _, pm := range v {
			appendPair(pm.RemotePrefix, pm.LocalPrefix)
		}
	case [][]string:
		for _, pair := range v {
			if len(pair) >= 2 {
				appendPair(pair[0], pair[1])
			}
		}
	case []string:
		for _, line := range v {
			parseText(line)
		}
	case string:
		parseText(v)
	case []any:
		for _, item := range v {
			switch it := item.(type) {
			case []any:
				if len(it) >= 2 {
					r, _ := it[0].(string)
					l, _ := it[1].(string)
					appendPair(r, l)
				}
			case []string:
				if len(it) >= 2 {
					appendPair(it[0], it[1])
				}
			case map[string]any:
				r := firstNonEmptyMapStr(it, "remote_prefix", "remote", "from", "download_path")
				l := firstNonEmptyMapStr(it, "local_prefix", "local", "to", "local_path")
				appendPair(r, l)
			case string:
				parseText(it)
			}
		}
	}
}

func (a *pluginDownloaderAdapter) collectConfiguredWhitelistRoots(ctx context.Context, dlName string) []string {
	var roots []string
	appendRoot := func(raw, storage string) {
		if p := extractLocalDownloadWhitelistPath(raw, storage); p != "" {
			roots = append(roots, p)
		}
	}

	// 1. 内存下载器实例配置（PathMappings / SavePath / BTSavePath / DownloadRoot）
	if a.dl != nil {
		if instCfg, ok := a.dl.GetConfig(dlName); ok {
			appendRoot(instCfg.SavePath, "local")
			appendRoot(instCfg.BTSavePath, "local")
			appendRoot(instCfg.DownloadRoot, "local")
			for _, pm := range instCfg.PathMappings {
				appendRoot(pm.RemotePrefix, "local")
				appendRoot(pm.LocalPrefix, "local")
			}
		}
	}

	store := a.getConfigStore()
	if store == nil {
		return roots
	}

	// 2. 系统目录规则 Directories 中的 DownloadPath（兼容 dir_src_path）
	if rawDirs, ok, err := store.GetConfig(ctx, "Directories"); err == nil && ok && rawDirs != nil {
		var arr []any
		switch typed := rawDirs.(type) {
		case []any:
			arr = typed
		default:
			if b, merr := json.Marshal(rawDirs); merr == nil {
				_ = json.Unmarshal(b, &arr)
			}
		}
		for _, it := range arr {
			m, ok := it.(map[string]any)
			if !ok || !isDirectoryEntryEnabled(m) {
				continue
			}
			dlStorage := firstNonEmptyMapStr(m, "storage", "download_storage")
			appendRoot(firstNonEmptyMapStr(m, "download_path", "dir_src_path"), dlStorage)
		}
	}

	// 3. systemconfig("Downloaders") 中匹配 dlName 的实例配置（补齐仅写入配置的映射根与保存目录）
	if rawDLs, ok, err := store.GetConfig(ctx, "Downloaders"); err == nil && ok && rawDLs != nil {
		var arr []any
		switch typed := rawDLs.(type) {
		case []any:
			arr = typed
		default:
			if b, merr := json.Marshal(rawDLs); merr == nil {
				_ = json.Unmarshal(b, &arr)
			}
		}
		for _, it := range arr {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if enabled, exists := m["enabled"].(bool); exists && !enabled {
				continue
			}
			name := strings.TrimSpace(firstNonEmptyMapStr(m, "name"))
			if name == "" || !strings.EqualFold(name, dlName) {
				continue
			}
			cfgMap, _ := m["config"].(map[string]any)
			appendRoot(firstNonEmptyMapStr(m, "save_path"), "local")
			appendRoot(firstNonEmptyMapStr(m, "bt_save_path"), "local")
			appendRoot(firstNonEmptyMapStr(m, "download_root"), "local")
			appendDownloaderConfigMappingRoots(&roots, m["path_mapping"])
			appendDownloaderConfigMappingRoots(&roots, m["path_mappings"])
			if cfgMap != nil {
				appendRoot(firstNonEmptyMapStr(cfgMap, "save_path"), "local")
				appendRoot(firstNonEmptyMapStr(cfgMap, "bt_save_path"), "local")
				appendRoot(firstNonEmptyMapStr(cfgMap, "download_root"), "local")
				appendDownloaderConfigMappingRoots(&roots, cfgMap["path_mapping"])
				appendDownloaderConfigMappingRoots(&roots, cfgMap["path_mappings"])
			}
		}
	}

	return roots
}

// appendDownloaderLocalMappingRoots 仅提取 path_mapping 配置中的宿主机本地侧路径（local_prefix / local / to / local_path），
// 供受控本地文件移动白名单使用，避免将容器远端路径误当作宿主机本地根。
func appendDownloaderLocalMappingRoots(dst *[]string, raw any) {
	if raw == nil {
		return
	}
	appendLocal := func(local string) {
		if p := extractLocalDownloadWhitelistPath(local, "local"); p != "" {
			*dst = append(*dst, p)
		}
	}
	parseLine := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return
		}
		searchStart := 0
		if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
			searchStart = 2
		}
		relIdx := strings.IndexByte(trimmed[searchStart:], ':')
		if relIdx <= 0 {
			return
		}
		idx := searchStart + relIdx
		appendLocal(trimmed[idx+1:])
	}
	parseText := func(text string) {
		for _, seg := range strings.FieldsFunc(text, func(r rune) bool {
			return r == '\n' || r == '\r' || r == ';'
		}) {
			parseLine(seg)
		}
	}
	switch v := raw.(type) {
	case []downloader.PathMapping:
		for _, pm := range v {
			appendLocal(pm.LocalPrefix)
		}
	case [][]string:
		for _, pair := range v {
			if len(pair) >= 2 {
				appendLocal(pair[1])
			}
		}
	case []string:
		for _, line := range v {
			parseText(line)
		}
	case string:
		parseText(v)
	case []any:
		for _, item := range v {
			switch it := item.(type) {
			case []any:
				if len(it) >= 2 {
					l, _ := it[1].(string)
					appendLocal(l)
				}
			case []string:
				if len(it) >= 2 {
					appendLocal(it[1])
				}
			case map[string]any:
				appendLocal(firstNonEmptyMapStr(it, "local_prefix", "local", "to", "local_path"))
			case string:
				parseText(it)
			}
		}
	}
}

// ListDownloaderLocalRoots 返回宿主全部已启用下载器配置的宿主机本地下载根目录，
// 供 /host/v1/storage/move 构建本地目录白名单边界（严禁包含凭据）。
func (a *pluginDownloaderAdapter) ListDownloaderLocalRoots(ctx context.Context) ([]string, error) {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		p := extractLocalDownloadWhitelistPath(raw, "local")
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) || clean == "/" {
			return
		}
		if _, dup := seen[clean]; !dup {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}
	addMappings := func(raw any) {
		var tmp []string
		appendDownloaderLocalMappingRoots(&tmp, raw)
		for _, p := range tmp {
			addRoot(p)
		}
	}

	if a.dl != nil {
		for _, name := range a.dl.ListNames() {
			if instCfg, ok := a.dl.GetConfig(name); ok {
				addRoot(instCfg.SavePath)
				addRoot(instCfg.BTSavePath)
				addRoot(instCfg.DownloadRoot)
				addMappings(instCfg.PathMappings)
			}
		}
	}

	if store := a.getConfigStore(); store != nil {
		if rawDLs, ok, err := store.GetConfig(ctx, "Downloaders"); err == nil && ok && rawDLs != nil {
			var arr []any
			switch typed := rawDLs.(type) {
			case []any:
				arr = typed
			default:
				if b, merr := json.Marshal(rawDLs); merr == nil {
					_ = json.Unmarshal(b, &arr)
				}
			}
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if enabled, exists := m["enabled"].(bool); exists && !enabled {
					continue
				}
				cfgMap, _ := m["config"].(map[string]any)
				addRoot(firstNonEmptyMapStr(m, "save_path"))
				addRoot(firstNonEmptyMapStr(m, "bt_save_path"))
				addRoot(firstNonEmptyMapStr(m, "download_root"))
				addMappings(m["path_mapping"])
				addMappings(m["path_mappings"])
				if cfgMap != nil {
					addRoot(firstNonEmptyMapStr(cfgMap, "save_path"))
					addRoot(firstNonEmptyMapStr(cfgMap, "bt_save_path"))
					addRoot(firstNonEmptyMapStr(cfgMap, "download_root"))
					addMappings(cfgMap["path_mapping"])
					addMappings(cfgMap["path_mappings"])
				}
			}
		}
	}

	return roots, nil
}

func (a *pluginDownloaderAdapter) matchConfiguredSavePathWhitelist(ctx context.Context, dlName, cleanSavePath string) bool {
	_, _, antiInfiltrationDirs := a.buildSavePathGuardOptions()
	roots := a.collectConfiguredWhitelistRoots(ctx, dlName)
	if len(roots) == 0 {
		return false
	}
	return domain.MatchDownloaderWhitelistPath(cleanSavePath, roots, nil, antiInfiltrationDirs)
}

func (a *pluginDownloaderAdapter) matchDriverSnapshotSavePathWhitelist(ctx context.Context, drv downloader.Downloader, cleanSavePath string) bool {
	if drv == nil {
		return false
	}
	items, err := drv.ListTorrents(ctx, downloader.ListFilter{})
	if err != nil || len(items) == 0 {
		return false
	}
	exactPaths := make([]string, 0, len(items))
	for _, it := range items {
		if p := extractLocalDownloadWhitelistPath(it.SavePath, "local"); p != "" {
			exactPaths = append(exactPaths, p)
		}
	}
	if len(exactPaths) == 0 {
		return false
	}
	_, _, antiInfiltrationDirs := a.buildSavePathGuardOptions()
	return domain.MatchDownloaderWhitelistPath(cleanSavePath, nil, exactPaths, antiInfiltrationDirs)
}

func (a *pluginDownloaderAdapter) matchExactSavePathWhitelist(cleanSavePath string, rawExactPaths ...string) bool {
	exactPaths := make([]string, 0, len(rawExactPaths))
	for _, raw := range rawExactPaths {
		if p := extractLocalDownloadWhitelistPath(raw, "local"); p != "" {
			exactPaths = append(exactPaths, p)
		}
	}
	if len(exactPaths) == 0 {
		return false
	}
	_, _, antiInfiltrationDirs := a.buildSavePathGuardOptions()
	return domain.MatchDownloaderWhitelistPath(cleanSavePath, nil, exactPaths, antiInfiltrationDirs)
}

func resolveTorrentHashesInDriver(ctx context.Context, drv downloader.Downloader, dlName string, hashes []string) ([]string, error) {
	listed, err := drv.ListTorrents(ctx, downloader.ListFilter{Hashes: hashes})
	if err != nil {
		return nil, err
	}
	resolved := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, rawHash := range hashes {
		matchedHash := ""
		for _, item := range listed {
			if actual, ok := downloader.MatchTorrentByHash(item, rawHash); ok {
				matchedHash = actual
				break
			}
		}
		if matchedHash == "" {
			// 回退处理 BEP-52 Hybrid v1/v2 等索引 hash 差异场景
			_, actual, found, ferr := findTorrentInDriver(ctx, drv, rawHash)
			if ferr != nil {
				return nil, ferr
			}
			if !found {
				return nil, fmt.Errorf("%w: 下载器 %s 中未找到种子 %s", pluginhost.ErrDownloaderNotFound, dlName, rawHash)
			}
			matchedHash = actual
		}
		if _, dup := seen[matchedHash]; !dup {
			seen[matchedHash] = struct{}{}
			resolved = append(resolved, matchedHash)
		}
	}
	return resolved, nil
}

func (a *pluginDownloaderAdapter) ControlTorrents(ctx context.Context, req pluginsdk.ControlTorrentsRequest) (*pluginsdk.ControlTorrentsResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	targetHashes, err := resolveTorrentHashesInDriver(ctx, drv, dlName, req.Hashes)
	if err != nil {
		return nil, err
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case pluginsdk.DownloaderActionStart:
		if err := drv.StartTorrents(ctx, targetHashes); err != nil {
			return nil, err
		}
	case pluginsdk.DownloaderActionStop:
		if err := drv.StopTorrents(ctx, targetHashes); err != nil {
			return nil, err
		}
	case pluginsdk.DownloaderActionRecheck:
		if err := downloader.RecheckTorrents(ctx, drv, targetHashes); err != nil {
			if errors.Is(err, downloader.ErrActionUnsupported) {
				return nil, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderUnsupported, err.Error())
			}
			return nil, err
		}
	case pluginsdk.DownloaderActionReannounce:
		if err := drv.Reannounce(ctx, targetHashes); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: 不支持的下载器控制动作 %q", pluginhost.ErrDownloaderBadRequest, req.Action)
	}
	return &pluginsdk.ControlTorrentsResponse{
		Success:    true,
		Downloader: dlName,
		Action:     action,
		Affected:   len(targetHashes),
		Message:    "ok",
	}, nil
}

func (a *pluginDownloaderAdapter) SetTorrentTags(ctx context.Context, req pluginsdk.SetTorrentTagsRequest) (*pluginsdk.SetTorrentTagsResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if req.Category != nil {
		cat := strings.TrimSpace(*req.Category)
		if cat == "" && (drv.Type() == downloader.TypeTransmission || drv.Type() == downloader.TypeRTorrent) {
			return nil, fmt.Errorf("%w: %s 无独立分类字段，不支持清空分类操作", pluginhost.ErrDownloaderUnsupported, drv.Type())
		}
	}

	normalizedTags := downloader.NormalizeTagsForDriver(drv.Type(), req.Tags)
	switch mode {
	case "", pluginsdk.TorrentTagModeSet:
	case pluginsdk.TorrentTagModeAppend, pluginsdk.TorrentTagModeRemove:
		if len(normalizedTags) == 0 {
			return nil, fmt.Errorf("%w: mode=%s 时 tags 经清洗后不能为空", pluginhost.ErrDownloaderBadRequest, mode)
		}
	default:
		return nil, fmt.Errorf("%w: 不支持的标签更新模式 %q", pluginhost.ErrDownloaderBadRequest, req.Mode)
	}

	targetHashes, err := resolveTorrentHashesInDriver(ctx, drv, dlName, req.Hashes)
	if err != nil {
		return nil, err
	}

	switch mode {
	case "":
		// 仅更新分类
	case pluginsdk.TorrentTagModeSet:
		if err := drv.SetTorrentTags(ctx, targetHashes, normalizedTags, false); err != nil {
			return nil, err
		}
	case pluginsdk.TorrentTagModeAppend:
		if err := drv.SetTorrentTags(ctx, targetHashes, normalizedTags, true); err != nil {
			return nil, err
		}
	case pluginsdk.TorrentTagModeRemove:
		if err := downloader.RemoveTorrentTags(ctx, drv, targetHashes, normalizedTags); err != nil {
			return nil, err
		}
	}

	if req.Category != nil {
		if err := drv.SetTorrentCategory(ctx, targetHashes, strings.TrimSpace(*req.Category)); err != nil {
			return nil, err
		}
	}
	return &pluginsdk.SetTorrentTagsResponse{
		Success:    true,
		Downloader: dlName,
		Affected:   len(targetHashes),
		Message:    "ok",
	}, nil
}

func (a *pluginDownloaderAdapter) ListDownloaderTags(ctx context.Context, downloaderName string, limit int) (*pluginsdk.ListDownloaderTagsResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(downloaderName)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	tags, err := downloader.ListTags(ctx, drv)
	if err != nil {
		if errors.Is(err, downloader.ErrActionUnsupported) {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderUnsupported, err.Error())
		}
		return nil, err
	}
	total := len(tags)
	truncated := false
	if limit > 0 && len(tags) > limit {
		tags = tags[:limit]
		truncated = true
	}
	if tags == nil {
		tags = []string{}
	}
	return &pluginsdk.ListDownloaderTagsResponse{
		Downloader: dlName,
		Type:       drv.Type(),
		Tags:       tags,
		Total:      total,
		Truncated:  truncated,
	}, nil
}

func (a *pluginDownloaderAdapter) DeleteDownloaderTags(ctx context.Context, req pluginsdk.DeleteDownloaderTagsRequest) (*pluginsdk.DeleteDownloaderTagsResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	if !downloader.SupportsTagInventory(drv) {
		return nil, fmt.Errorf("%w: %s 不支持删除全局标签定义", pluginhost.ErrDownloaderUnsupported, drv.Type())
	}

	toDelete := req.Tags
	var skipped []string
	if req.UnusedOnly {
		torrents, lerr := drv.ListTorrents(ctx, downloader.ListFilter{})
		if lerr != nil {
			return nil, lerr
		}
		used := make(map[string]struct{})
		for _, item := range torrents {
			for _, tag := range item.Tags {
				if norm := strings.ToLower(strings.TrimSpace(tag)); norm != "" {
					used[norm] = struct{}{}
				}
			}
		}
		filtered := make([]string, 0, len(req.Tags))
		for _, tag := range req.Tags {
			if _, inUse := used[strings.ToLower(strings.TrimSpace(tag))]; inUse {
				skipped = append(skipped, tag)
				continue
			}
			filtered = append(filtered, tag)
		}
		toDelete = filtered
		if len(toDelete) == 0 {
			return &pluginsdk.DeleteDownloaderTagsResponse{
				Success:    true,
				Downloader: dlName,
				Deleted:    []string{},
				Skipped:    skipped,
				Message:    "无未使用的待删除标签",
			}, nil
		}
	}

	if err := downloader.DeleteTags(ctx, drv, toDelete); err != nil {
		if errors.Is(err, downloader.ErrActionUnsupported) {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderUnsupported, err.Error())
		}
		return nil, err
	}
	return &pluginsdk.DeleteDownloaderTagsResponse{
		Success:    true,
		Downloader: dlName,
		Deleted:    toDelete,
		Skipped:    skipped,
		Message:    "ok",
	}, nil
}

func (a *pluginDownloaderAdapter) SyncDownloaderChanges(ctx context.Context, req pluginsdk.SyncDownloaderChangesRequest) (*pluginsdk.SyncDownloaderChangesResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	res, err := downloader.SyncChanges(ctx, drv, req.Cursor, req.Limit)
	if err != nil {
		if errors.Is(err, downloader.ErrActionUnsupported) {
			return nil, fmt.Errorf("%w: %s", pluginhost.ErrDownloaderUnsupported, err.Error())
		}
		return nil, err
	}
	removed := res.RemovedHashes
	if removed == nil {
		removed = []string{}
	}
	return &pluginsdk.SyncDownloaderChangesResponse{
		Downloader:    dlName,
		Type:          drv.Type(),
		NextCursor:    res.NextCursor,
		FullUpdate:    res.FullUpdate,
		RemovedHashes: removed,
		UpdatedHashes: res.UpdatedHashes,
		Truncated:     res.Truncated,
	}, nil
}

// pluginAddTorrentTags 计算插件加种最终标签：默认合并系统必需标签（TORRENT_TAG）以便后续自动整理；
// 插件声明 SkipSystemTags（如刷流 / 保种任务）时仅保留自身标签，避免被自动整理、死种巡检等系统任务接管。
func pluginAddTorrentTags(dl *downloader.MultiManager, req pluginsdk.AddTorrentRequest) []string {
	if req.SkipSystemTags {
		return downloader.NormalizeTags(req.Tags)
	}
	return dl.MergeTorrentTags(req.Tags)
}

func (a *pluginDownloaderAdapter) AddTorrent(ctx context.Context, req pluginsdk.AddTorrentRequest, decodedTorrent []byte) (*pluginsdk.AddTorrentResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	dlName := strings.TrimSpace(req.Downloader)
	drv, err := a.dl.Get(dlName)
	if err != nil || drv == nil {
		return nil, fmt.Errorf("%w: 下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dlName)
	}
	cleanSavePath, fastOK, err := a.prepareSavePathCheck(req.SavePath)
	if err != nil {
		return nil, err
	}
	if !fastOK {
		if !a.matchConfiguredSavePathWhitelist(ctx, dlName, cleanSavePath) &&
			!a.matchDriverSnapshotSavePathWhitelist(ctx, drv, cleanSavePath) {
			return nil, fmt.Errorf("%w: 禁止将未命中下载器白名单的受限目录设为 save_path", pluginhost.ErrDownloaderPolicyDenied)
		}
	}

	opts := downloader.AddOptions{
		FileName:           strings.TrimSpace(req.FileName),
		SavePath:           cleanSavePath,
		Category:           strings.TrimSpace(req.Category),
		Tags:               pluginAddTorrentTags(a.dl, req),
		Paused:             req.Paused,
		SkipChecking:       req.SkipChecking,
		AutoTMM:            req.AutoTMM,
		UploadLimitBytes:   max(int64(0), req.UploadLimitBytes),
		DownloadLimitBytes: max(int64(0), req.DownloadLimitBytes),
	}
	switch {
	case len(decodedTorrent) > 0:
		if _, berr := downloader.ExtractRawInfoBytes(bytes.TrimSpace(decodedTorrent)); berr != nil {
			return nil, fmt.Errorf("%w: 种子内容不是有效的 .torrent Bencode 文件", pluginhost.ErrDownloaderBadRequest)
		}
		opts.TorrentBytes = decodedTorrent
	case strings.TrimSpace(req.Magnet) != "":
		if _, merr := downloader.ExtractMagnetInfoHashes(req.Magnet); merr != nil {
			return nil, fmt.Errorf("%w: 无效的磁力链接（缺少合法 btih/btmh 哈希）", pluginhost.ErrDownloaderBadRequest)
		}
		opts.Magnet = strings.TrimSpace(req.Magnet)
	default:
		return nil, fmt.Errorf("%w: 缺少有效的种子数据或磁力链接", pluginhost.ErrDownloaderBadRequest)
	}

	res, err := drv.AddTorrent(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := &pluginsdk.AddTorrentResponse{
		Success:    true,
		Downloader: dlName,
		Message:    "ok",
	}
	if res != nil {
		out.Hash = res.Hash
		out.Name = res.Name
		out.AlreadyExists = res.AlreadyExists
		out.Unconfirmed = res.Unconfirmed
		if res.AlreadyExists && strings.TrimSpace(res.Hash) != "" && strings.TrimSpace(opts.Category) != "" {
			_ = drv.SetTorrentCategory(ctx, []string{strings.TrimSpace(res.Hash)}, opts.Category)
		}
		if strings.TrimSpace(res.Warning) != "" {
			out.Message = res.Warning
		}
	}
	return out, nil
}

// transferTargetFilesPollDelays 控制跨下载器转种在临时暂停入种后等待目标种子文件清单就绪的短退避序列（包内变量便于单测加速）。
var transferTargetFilesPollDelays = []time.Duration{
	0,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	800 * time.Millisecond,
	1200 * time.Millisecond,
}

func pollTargetTorrentFiles(ctx context.Context, drv downloader.Downloader, hash string) ([]downloader.TorrentFile, error) {
	if drv == nil || strings.TrimSpace(hash) == "" {
		return nil, errors.New("缺少目标种子 hash")
	}
	var lastErr error
	for _, delay := range transferTargetFilesPollDelays {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		files, err := drv.GetTorrentFiles(ctx, hash)
		if err != nil {
			lastErr = err
			continue
		}
		if len(files) > 0 {
			return files, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("等待目标下载器文件清单超时")
}

func normalizeTransferFilePath(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return ""
	}
	clean := path.Clean("/" + s)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." {
		return ""
	}
	return clean
}

func stripFirstTransferPathSegment(norm string) string {
	if idx := strings.IndexByte(norm, '/'); idx >= 0 && idx+1 < len(norm) {
		return norm[idx+1:]
	}
	return ""
}

// mapSourceUnwantedFilesToTarget 将源下载器的未勾选文件安全映射到目标下载器的文件索引。
// 优先按归一化相对路径（兼容首段顶层目录前缀差异）精确匹配；仅当存在路径未命中且双方文件总数与逐项 Size 完全一致时回退按顺序索引映射。
func mapSourceUnwantedFilesToTarget(srcFiles []downloader.TorrentFile, srcUnwantedPositions []int, dstFiles []downloader.TorrentFile) ([]int, error) {
	if len(srcUnwantedPositions) == 0 {
		return nil, nil
	}
	if len(dstFiles) == 0 {
		return nil, errors.New("目标种子文件清单为空")
	}

	type dstEntry struct {
		pos     int
		index   int
		size    int64
		norm    string
		trimmed string
	}
	dstEntries := make([]dstEntry, len(dstFiles))
	fullMap := make(map[string][]int, len(dstFiles))
	trimMap := make(map[string][]int, len(dstFiles))
	for i, f := range dstFiles {
		norm := normalizeTransferFilePath(f.Name)
		trimmed := stripFirstTransferPathSegment(norm)
		dstEntries[i] = dstEntry{
			pos:     i,
			index:   f.Index,
			size:    f.Size,
			norm:    norm,
			trimmed: trimmed,
		}
		if norm != "" {
			fullMap[norm] = append(fullMap[norm], i)
		}
		if trimmed != "" {
			trimMap[trimmed] = append(trimMap[trimmed], i)
		}
	}

	usedDstPos := make(map[int]bool, len(srcUnwantedPositions))
	pickCandidate := func(cands []int, wantSize int64) (int, bool) {
		var avail []int
		for _, p := range cands {
			if !usedDstPos[p] {
				avail = append(avail, p)
			}
		}
		if len(avail) == 0 {
			return -1, false
		}
		if len(avail) == 1 {
			return avail[0], true
		}
		var sizeMatches []int
		for _, p := range avail {
			if dstEntries[p].size == wantSize {
				sizeMatches = append(sizeMatches, p)
			}
		}
		if len(sizeMatches) == 1 {
			return sizeMatches[0], true
		}
		return -1, false
	}

	mapped := make([]int, 0, len(srcUnwantedPositions))
	var unmatchedSrcPositions []int
	for _, srcPos := range srcUnwantedPositions {
		sf := srcFiles[srcPos]
		normSrc := normalizeTransferFilePath(sf.Name)
		trimSrc := stripFirstTransferPathSegment(normSrc)

		matchedPos := -1
		if normSrc != "" {
			if p, ok := pickCandidate(fullMap[normSrc], sf.Size); ok {
				matchedPos = p
			} else if p, ok := pickCandidate(trimMap[normSrc], sf.Size); ok {
				matchedPos = p
			}
		}
		if matchedPos < 0 && trimSrc != "" {
			if p, ok := pickCandidate(fullMap[trimSrc], sf.Size); ok {
				matchedPos = p
			} else if p, ok := pickCandidate(trimMap[trimSrc], sf.Size); ok {
				matchedPos = p
			}
		}
		if matchedPos >= 0 {
			usedDstPos[matchedPos] = true
			if dstEntries[matchedPos].index >= 0 {
				mapped = append(mapped, dstEntries[matchedPos].index)
			} else {
				return nil, errors.New("目标文件索引非法")
			}
		} else {
			unmatchedSrcPositions = append(unmatchedSrcPositions, srcPos)
		}
	}

	if len(unmatchedSrcPositions) > 0 {
		sameLayout := len(srcFiles) == len(dstFiles)
		if sameLayout {
			for i := range srcFiles {
				if srcFiles[i].Size != dstFiles[i].Size {
					sameLayout = false
					break
				}
			}
		}
		if !sameLayout {
			return nil, fmt.Errorf("目标文件清单与源端路径不匹配（源 %d 文件 / 目标 %d 文件），无法安全回退按索引映射", len(srcFiles), len(dstFiles))
		}
		for _, srcPos := range unmatchedSrcPositions {
			if srcPos < 0 || srcPos >= len(dstFiles) || usedDstPos[srcPos] || dstFiles[srcPos].Index < 0 {
				return nil, errors.New("目标文件索引回退对齐失败")
			}
			usedDstPos[srcPos] = true
			mapped = append(mapped, dstFiles[srcPos].Index)
		}
	}

	seen := make(map[int]struct{}, len(mapped))
	out := make([]int, 0, len(mapped))
	for _, idx := range mapped {
		if idx < 0 {
			continue
		}
		if _, dup := seen[idx]; dup {
			continue
		}
		seen[idx] = struct{}{}
		out = append(out, idx)
	}
	sort.Ints(out)
	if len(out) == 0 {
		return nil, errors.New("未能映射出有效的目标未勾选文件索引")
	}
	return out, nil
}

func (a *pluginDownloaderAdapter) TransferTorrent(ctx context.Context, req pluginsdk.TransferTorrentRequest) (*pluginsdk.TransferTorrentResponse, error) {
	if a.dl == nil {
		return nil, pluginhost.ErrDownloaderUnavailable
	}
	srcName := strings.TrimSpace(req.SourceDownloader)
	dstName := strings.TrimSpace(req.TargetDownloader)
	if srcName == "" || dstName == "" || strings.EqualFold(srcName, dstName) {
		return nil, fmt.Errorf("%w: source_downloader 与 target_downloader 必须有效且互不相同", pluginhost.ErrDownloaderBadRequest)
	}
	srcDrv, err := a.dl.Get(srcName)
	if err != nil || srcDrv == nil {
		return nil, fmt.Errorf("%w: 源下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, srcName)
	}
	dstDrv, err := a.dl.Get(dstName)
	if err != nil || dstDrv == nil {
		return nil, fmt.Errorf("%w: 目标下载器 %s 不存在", pluginhost.ErrDownloaderNotFound, dstName)
	}
	cleanSavePath, savePathOK, err := a.prepareSavePathCheck(req.SavePath)
	if err != nil {
		return nil, err
	}
	if !savePathOK {
		savePathOK = a.matchConfiguredSavePathWhitelist(ctx, dstName, cleanSavePath)
	}

	srcItem, srcActualHash, found, srcErr := findTorrentInDriver(ctx, srcDrv, req.Hash)
	if !savePathOK {
		if srcErr == nil && found && strings.TrimSpace(srcItem.SavePath) != "" &&
			a.matchExactSavePathWhitelist(cleanSavePath, srcItem.SavePath) {
			savePathOK = true
		} else if a.matchDriverSnapshotSavePathWhitelist(ctx, dstDrv, cleanSavePath) {
			savePathOK = true
		}
	}
	if !savePathOK {
		return nil, fmt.Errorf("%w: 禁止将未命中下载器白名单的受限目录设为 save_path", pluginhost.ErrDownloaderPolicyDenied)
	}
	if srcErr != nil {
		return nil, srcErr
	}
	if !found {
		return nil, fmt.Errorf("%w: 源下载器 %s 中未找到种子 %s", pluginhost.ErrDownloaderNotFound, srcName, req.Hash)
	}

	// 先在宿主内存导出原始 .torrent 并校验有效，避免源驱动不支持导出时误暂停源种。
	rawTorrent, err := downloader.ExportTorrent(ctx, srcDrv, srcActualHash)
	if err != nil {
		if errors.Is(err, downloader.ErrTorrentExportUnsupported) {
			return nil, fmt.Errorf("%w: 源下载器 %s(%s) 不支持远端导出原始 .torrent 文件", pluginhost.ErrDownloaderUnsupported, srcName, srcDrv.Type())
		}
		return nil, fmt.Errorf("从源下载器 %s 导出种子失败: %w", srcName, err)
	}
	if _, berr := downloader.ExtractRawInfoBytes(rawTorrent); berr != nil {
		return nil, errors.New("源下载器导出的种子数据格式无效")
	}

	// 在 StopSource 之前读取源端文件勾选状态；失败直接 Fail-Closed 中止，绝不误停源种或静默降级为整包全选。
	srcFiles, ferr := srcDrv.GetTorrentFiles(ctx, srcActualHash)
	if ferr != nil {
		cleanErr := pluginhost.SanitizeDownloaderBridgeError(ferr.Error())
		if cleanErr == "" {
			cleanErr = "未知错误"
		}
		return nil, fmt.Errorf("读取源下载器 %s 文件列表失败: %s", srcName, cleanErr)
	}
	var (
		srcUnwantedPositions []int
		srcUnwantedIndices   []int
		seenUnwantedIdx      map[int]struct{}
	)
	for i, f := range srcFiles {
		if !f.Wanted || f.Priority == 0 {
			srcUnwantedPositions = append(srcUnwantedPositions, i)
			if f.Index >= 0 {
				if seenUnwantedIdx == nil {
					seenUnwantedIdx = make(map[int]struct{})
				}
				if _, dup := seenUnwantedIdx[f.Index]; !dup {
					seenUnwantedIdx[f.Index] = struct{}{}
					srcUnwantedIndices = append(srcUnwantedIndices, f.Index)
				}
			}
		}
	}
	hasSourceUnwanted := len(srcUnwantedPositions) > 0
	useAtomicTRUnwanted := hasSourceUnwanted &&
		dstDrv.Type() == downloader.TypeTransmission &&
		!downloader.TorrentHasPadFiles(rawTorrent) &&
		len(srcUnwantedIndices) == len(srcUnwantedPositions)
	needPostSelect := hasSourceUnwanted && !useAtomicTRUnwanted

	sourceStopped := false
	if req.StopSource {
		if err := srcDrv.StopTorrents(ctx, []string{srcActualHash}); err != nil {
			return nil, fmt.Errorf("转种前暂停源下载器 %s 种子失败: %w", srcName, err)
		}
		sourceStopped = true
	}

	addOpts := downloader.AddOptions{
		TorrentBytes: rawTorrent,
		FileName:     srcActualHash + ".torrent",
		SavePath:     cleanSavePath,
		Category:     strings.TrimSpace(req.Category),
		Tags:         a.dl.MergeTorrentTags(req.Tags),
		Paused:       req.Paused,
		SkipChecking: req.SkipChecking,
		AutoTMM:      req.AutoTMM,
	}
	if useAtomicTRUnwanted {
		addOpts.UnwantedFiles = srcUnwantedIndices
	} else if needPostSelect {
		// 非原子排除路径（qB/rT 或含 .pad 文件的 Hybrid 种子）强制临时暂停入种，先设文件优先级再校验/启动，杜绝抢跑重下与重复 leech。
		addOpts.Paused = true
	}

	addRes, err := dstDrv.AddTorrent(ctx, addOpts)
	if err != nil {
		if sourceStopped {
			resumeCtx := ctx
			var resumeCancel context.CancelFunc
			if resumeCtx == nil || resumeCtx.Err() != nil {
				resumeCtx, resumeCancel = context.WithTimeout(context.Background(), 10*time.Second)
				defer resumeCancel()
			}
			if resumeErr := srcDrv.StartTorrents(resumeCtx, []string{srcActualHash}); resumeErr != nil {
				return nil, fmt.Errorf("写入目标下载器 %s 失败: %w（且自动恢复源下载器 %s 种子失败: %v）", dstName, err, srcName, resumeErr)
			}
		}
		return nil, fmt.Errorf("写入目标下载器 %s 失败: %w", dstName, err)
	}

	targetHash := srcActualHash
	targetName := srcItem.Name
	alreadyExists := false
	if addRes != nil {
		if h := downloader.NormalizeHash(addRes.Hash); h != "" {
			targetHash = h
		}
		if strings.TrimSpace(addRes.Name) != "" {
			targetName = strings.TrimSpace(addRes.Name)
		}
		alreadyExists = addRes.AlreadyExists
	}

	message := "ok"
	var warnings []string
	if addRes != nil && strings.TrimSpace(addRes.Warning) != "" {
		if cleanWarn := pluginhost.SanitizeDownloaderBridgeError(addRes.Warning); cleanWarn != "" {
			warnings = append(warnings, cleanWarn)
		}
	}

	postSelectFailed := false
	alreadyExistsSelectionKept := false
	recheckFailed := false
	startFailed := false
	if hasSourceUnwanted && alreadyExists {
		alreadyExistsSelectionKept = true
		warnings = append(warnings, "目标种子已存在，未覆盖其现有文件勾选状态")
	} else if needPostSelect {
		dstFiles, pollErr := pollTargetTorrentFiles(ctx, dstDrv, targetHash)
		if pollErr != nil {
			postSelectFailed = true
			cleanErr := pluginhost.SanitizeDownloaderBridgeError(pollErr.Error())
			if cleanErr == "" {
				cleanErr = "未知错误"
			}
			warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s，但获取目标文件清单失败（%s），目标种子已保持暂停、未自动启动", dstName, cleanErr))
		} else if dstUnwantedIDs, mapErr := mapSourceUnwantedFilesToTarget(srcFiles, srcUnwantedPositions, dstFiles); mapErr != nil {
			postSelectFailed = true
			cleanErr := pluginhost.SanitizeDownloaderBridgeError(mapErr.Error())
			if cleanErr == "" {
				cleanErr = "未知错误"
			}
			warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s，但对齐源端未勾选文件失败（%s），目标种子已保持暂停、未自动启动", dstName, cleanErr))
		} else if setErr := dstDrv.SetWantedFiles(ctx, targetHash, nil, dstUnwantedIDs); setErr != nil {
			postSelectFailed = true
			cleanErr := pluginhost.SanitizeDownloaderBridgeError(setErr.Error())
			if cleanErr == "" {
				cleanErr = "未知错误"
			}
			warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s，但应用源端文件勾选失败（%s），目标种子已保持暂停、未自动启动", dstName, cleanErr))
		}
	}

	rechecked := false
	if !postSelectFailed && req.Recheck && targetHash != "" {
		if err := downloader.RecheckTorrents(ctx, dstDrv, []string{targetHash}); err != nil {
			recheckFailed = true
			if errors.Is(err, downloader.ErrActionUnsupported) {
				warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s，但目标驱动不支持显式 recheck", dstName))
			} else {
				// 种子已写入目标下载器，不得丢弃 targetHash 退化为裸错误；统一返回结构化部分成功响应并附脱敏告警。
				cleanErr := pluginhost.SanitizeDownloaderBridgeError(err.Error())
				if cleanErr == "" {
					cleanErr = "未知错误"
				}
				warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s，但触发 recheck 失败: %s", dstName, cleanErr))
			}
		} else {
			rechecked = true
		}
	}

	if !postSelectFailed && needPostSelect && !alreadyExists && !req.Paused && targetHash != "" {
		if startErr := dstDrv.StartTorrents(ctx, []string{targetHash}); startErr != nil {
			startFailed = true
			cleanErr := pluginhost.SanitizeDownloaderBridgeError(startErr.Error())
			if cleanErr == "" {
				cleanErr = "未知错误"
			}
			warnings = append(warnings, fmt.Sprintf("种子已添加至目标下载器 %s 并已继承文件勾选，但恢复启动失败: %s", dstName, cleanErr))
		}
	}

	if len(warnings) > 0 {
		message = strings.Join(warnings, "；")
	}

	warningCode := ""
	switch {
	case postSelectFailed:
		warningCode = pluginsdk.TransferWarningSelectionGuardFailed
	case alreadyExistsSelectionKept:
		warningCode = pluginsdk.TransferWarningAlreadyExistsSelectionKept
	case startFailed:
		warningCode = pluginsdk.TransferWarningStartFailed
	case recheckFailed:
		warningCode = pluginsdk.TransferWarningRecheckFailed
	}

	return &pluginsdk.TransferTorrentResponse{
		Success:          true,
		SourceDownloader: srcName,
		TargetDownloader: dstName,
		SourceHash:       srcActualHash,
		Hash:             targetHash,
		Name:             targetName,
		AlreadyExists:    alreadyExists,
		SourceStopped:    sourceStopped,
		Rechecked:        rechecked,
		WarningCode:      warningCode,
		Message:          message,
	}, nil
}

type pluginLocalUserAdapter struct{ db *db.DB }

func (a *pluginLocalUserAdapter) ListMPUsers(ctx context.Context) ([]pluginsdk.MPUserSummary, error) {
	users, err := a.db.ListAllUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.MPUserSummary, 0, len(users))
	for _, u := range users {
		out = append(out, pluginsdk.MPUserSummary{
			ID: u.ID, Name: u.Name, IsActive: u.IsActive, IsSuperuser: u.IsSuperuser,
		})
	}
	return out, nil
}
func (a *pluginLocalUserAdapter) SetMPUserStatus(ctx context.Context, username string, isActive bool) error {
	if err := a.db.SetNonSuperuserActive(ctx, username, isActive); err != nil {
		if errors.Is(err, db.ErrSuperuserProtected) {
			return pluginhost.ErrSuperuserProtected
		}
		return err
	}
	return nil
}
func (a *pluginLocalUserAdapter) RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error {
	if err := a.db.UpdateUserNameCascade(ctx, oldUsername, newUsername); err != nil {
		if errors.Is(err, db.ErrSuperuserProtected) {
			return pluginhost.ErrSuperuserProtected
		}
		return err
	}
	return nil
}
func (a *pluginLocalUserAdapter) DeleteMPUser(ctx context.Context, username string) error {
	target := strings.TrimSpace(username)
	if target != "" {
		if u, err := a.db.GetUserByName(ctx, target); err != nil {
			return err
		} else if u != nil && u.IsSuperuser {
			return pluginhost.ErrSuperuserProtected
		}
	}
	return a.db.DeleteUserByName(ctx, username)
}

type pluginEmbyUserAdapter struct {
	ms *mediaserver.Manager
	db *db.DB
}

func (a *pluginEmbyUserAdapter) ListEmbyServers(ctx context.Context) ([]pluginsdk.EmbyServerInfo, error) {
	if a.ms == nil || a.db == nil {
		return []pluginsdk.EmbyServerInfo{}, nil
	}
	raw, ok, _ := a.db.GetConfig(ctx, "MediaServers")
	if !ok || raw == nil {
		return []pluginsdk.EmbyServerInfo{}, nil
	}
	arr, _ := raw.([]any)
	out := make([]pluginsdk.EmbyServerInfo, 0)
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		tp, _ := m["type"].(string)
		if name == "" || !strings.EqualFold(tp, mediaserver.ServerTypeEmby) {
			continue
		}
		cli, err := a.ms.GetClient(name)
		if err != nil || cli == nil {
			continue
		}
		info := pluginsdk.EmbyServerInfo{Name: name}
		if users, err := cli.ListUsers(ctx); err == nil {
			for _, u := range users {
				info.Users = append(info.Users, pluginsdk.EmbyUserSummary{
					ID: u.UserID, Name: u.Name, IsAdmin: u.IsAdmin, IsDisabled: u.IsDisabled,
				})
			}
		}
		if libs, err := cli.GetLibraries(ctx); err == nil {
			for _, l := range libs {
				info.Folders = append(info.Folders, pluginsdk.EmbyFolder{ID: l.ID, RawID: l.ID, Name: l.Name})
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func (a *pluginEmbyUserAdapter) GetEmbyUser(ctx context.Context, server, userID string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error) {
	servers, err := a.ListEmbyServers(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	for _, sv := range servers {
		if server != "" && sv.Name != server {
			continue
		}
		for i := range sv.Users {
			if sv.Users[i].ID == userID || sv.Users[i].Name == userID {
				u := sv.Users[i]
				return sv.Name, &u, sv.Folders, nil
			}
		}
	}
	return "", nil, nil, errors.New("未找到指定 Emby 用户")
}

func (a *pluginEmbyUserAdapter) resolveEmbyServer(ctx context.Context, server string) (string, mediaserver.ServerConfig, error) {
	if a.ms != nil && server != "" {
		if cli, err := a.ms.GetClient(server); err == nil && cli != nil {
			cfg := cli.Config()
			tp := strings.ToLower(strings.TrimSpace(cfg.Type))
			if (tp == "emby" || tp == "jellyfin") && strings.TrimSpace(cfg.Host) != "" && strings.TrimSpace(cfg.APIKey) != "" {
				return server, cfg, nil
			}
		}
	}
	if a.db == nil {
		return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
	}
	raw, ok, _ := a.db.GetConfig(ctx, "MediaServers")
	if !ok || raw == nil {
		return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
	}
	arr, _ := raw.([]any)
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		tp := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["type"])))
		if name == "" || (tp != "emby" && tp != "jellyfin") {
			continue
		}
		if server != "" && name != server {
			continue
		}
		if a.ms != nil {
			if cli, err := a.ms.GetClient(name); err == nil && cli != nil {
				cfg := cli.Config()
				if strings.TrimSpace(cfg.Host) != "" && strings.TrimSpace(cfg.APIKey) != "" {
					return name, cfg, nil
				}
			}
		}
		cfgMap, _ := m["config"].(map[string]any)
		if cfgMap == nil {
			continue
		}
		host, _ := cfgMap["host"].(string)
		apiKey, _ := cfgMap["apikey"].(string)
		if apiKey == "" {
			apiKey, _ = cfgMap["token"].(string)
		}
		if strings.TrimSpace(host) != "" && strings.TrimSpace(apiKey) != "" {
			return name, mediaserver.ServerConfig{Name: name, Type: tp, Host: host, APIKey: apiKey}, nil
		}
	}
	return "", mediaserver.ServerConfig{}, errors.New("未找到可用的 Emby/Jellyfin 管理实例")
}

func (a *pluginEmbyUserAdapter) doEmbyAdminJSON(ctx context.Context, cfg mediaserver.ServerConfig, method, apiPath string, payload any, out any) error {
	base := strings.TrimRight(strings.TrimSpace(cfg.Host), "/")
	prefix := "/emby"
	if strings.EqualFold(cfg.Type, "jellyfin") || strings.HasSuffix(strings.ToLower(base), "/emby") {
		prefix = ""
	}
	endpoint := base + prefix + apiPath
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", cfg.APIKey)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cli := &http.Client{Timeout: timeout}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		detail := extractEmbyAdminErrorDetail(rawErr)
		if detail != "" {
			return fmt.Errorf("Emby/Jellyfin 管理接口返回 HTTP %d：%s", resp.StatusCode, detail)
		}
		return fmt.Errorf("Emby/Jellyfin 管理接口返回 HTTP %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
	}
	return nil
}

func extractEmbyAdminErrorDetail(raw []byte) string {
	txt := strings.TrimSpace(string(raw))
	if txt == "" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err == nil {
		for _, k := range []string{"Message", "message", "Error", "error", "detail"} {
			if s, ok := payload[k].(string); ok && strings.TrimSpace(s) != "" {
				txt = strings.TrimSpace(s)
				break
			}
		}
	}
	low := strings.ToLower(txt)
	if strings.Contains(low, "already exists") {
		return "该用户名在 Emby/Jellyfin 中已存在"
	}
	txt = strings.ReplaceAll(txt, "\r", " ")
	txt = strings.ReplaceAll(txt, "\n", " ")
	if len(txt) > 160 {
		txt = txt[:160] + "..."
	}
	return txt
}

func (a *pluginEmbyUserAdapter) CreateEmbyUser(ctx context.Context, req pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error) {
	if strings.TrimSpace(req.Name) == "" {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: "用户名不能为空"}, nil
	}
	svName, cfg, err := a.resolveEmbyServer(ctx, req.Server)
	if err != nil {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: err.Error()}, nil
	}
	var created struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	createPayload := map[string]any{"Name": strings.TrimSpace(req.Name)}
	if strings.TrimSpace(req.CopyFromUserID) != "" {
		createPayload["CopyFromUserId"] = strings.TrimSpace(req.CopyFromUserID)
		createPayload["UserCopyOptions"] = []string{"UserPolicy", "UserConfiguration"}
	}
	if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/New", createPayload, &created); err != nil {
		return &pluginsdk.CreateEmbyUserResponse{Success: false, Message: err.Error()}, nil
	}
	displayName := strings.TrimSpace(created.Name)
	if displayName == "" {
		displayName = strings.TrimSpace(req.Name)
	}
	rollbackCreated := func(stage string, stageErr error) *pluginsdk.CreateEmbyUserResponse {
		if created.ID != "" {
			if delErr := a.doEmbyAdminJSON(ctx, cfg, http.MethodDelete, "/Users/"+url.PathEscape(created.ID), nil, nil); delErr != nil {
				return &pluginsdk.CreateEmbyUserResponse{
					Success: false,
					Server:  svName,
					User:    &pluginsdk.EmbyUserSummary{ID: created.ID, Name: displayName},
					Message: fmt.Sprintf("用户 %s 已在 %s 创建，但%s失败：%v；自动回滚删除也失败：%v", displayName, svName, stage, stageErr, delErr),
				}
			}
			return &pluginsdk.CreateEmbyUserResponse{
				Success: false,
				Server:  svName,
				Message: fmt.Sprintf("用户 %s 在 %s %s失败：%v（已自动回滚删除新建账号）", displayName, svName, stage, stageErr),
			}
		}
		return &pluginsdk.CreateEmbyUserResponse{
			Success: false,
			Server:  svName,
			Message: fmt.Sprintf("用户 %s 在 %s %s失败：%v", displayName, svName, stage, stageErr),
		}
	}
	if created.ID != "" && req.Password != "" {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+url.PathEscape(created.ID)+"/Password", map[string]any{
			"Id":            created.ID,
			"CurrentPw":     "",
			"NewPw":         req.Password,
			"ResetPassword": false,
		}, nil); err != nil {
			return rollbackCreated("设置初始密码", err), nil
		}
	}
	if created.ID != "" && len(req.PolicyUpdates) > 0 {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+url.PathEscape(created.ID)+"/Policy", req.PolicyUpdates, nil); err != nil {
			return rollbackCreated("应用权限策略", err), nil
		}
	}
	return &pluginsdk.CreateEmbyUserResponse{
		Success: true,
		Server:  svName,
		User: &pluginsdk.EmbyUserSummary{
			ID:   created.ID,
			Name: displayName,
		},
		Message: "创建 Emby 用户成功",
	}, nil
}

func (a *pluginEmbyUserAdapter) UpdateEmbyUser(ctx context.Context, req pluginsdk.UpdateEmbyUserRequest) error {
	if strings.TrimSpace(req.UserID) == "" {
		return errors.New("user_id 不能为空")
	}
	_, cfg, err := a.resolveEmbyServer(ctx, req.Server)
	if err != nil {
		return err
	}
	uid := url.PathEscape(strings.TrimSpace(req.UserID))
	if req.ChangePassword {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+uid+"/Password", map[string]any{
			"Id":            req.UserID,
			"NewPw":         req.NewPassword,
			"ResetPassword": req.NewPassword == "",
		}, nil); err != nil {
			return err
		}
	}
	if len(req.PolicyUpdates) > 0 {
		if err := a.doEmbyAdminJSON(ctx, cfg, http.MethodPost, "/Users/"+uid+"/Policy", req.PolicyUpdates, nil); err != nil {
			return err
		}
	}
	return nil
}

func (a *pluginEmbyUserAdapter) DeleteEmbyUser(ctx context.Context, server, userID string) error {
	if strings.TrimSpace(userID) == "" {
		return errors.New("user_id 不能为空")
	}
	_, cfg, err := a.resolveEmbyServer(ctx, server)
	if err != nil {
		return err
	}
	return a.doEmbyAdminJSON(ctx, cfg, http.MethodDelete, "/Users/"+url.PathEscape(strings.TrimSpace(userID)), nil, nil)
}

type pluginSubscribeAdapter struct {
	mu         sync.RWMutex
	db         *db.DB
	chain      *chain.SubscribeChain
	repo       *chain.DBSubscribeRepository
	bus        domain.EventPublisher
	libChecker chain.LibraryChecker
	logs       *logging.Manager
}

// BindPluginSubscribeChain 在 SubscribeChain 完成构造后延迟绑定至插件宿主能力集合。
func BindPluginSubscribeChain(caps pluginhost.Capabilities, subChain *chain.SubscribeChain) {
	if adapter, ok := caps.Subscribes.(*pluginSubscribeAdapter); ok && adapter != nil {
		adapter.mu.Lock()
		adapter.chain = subChain
		adapter.mu.Unlock()
	}
	if dlAdapter, ok := caps.Downloader.(*pluginDownloaderAdapter); ok && dlAdapter != nil {
		dlAdapter.setSubChain(subChain)
	}
}

func clonePluginEpisodePriority(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]int, len(src))
	for rawKey, val := range src {
		if val <= 0 {
			continue
		}
		ep, err := strconv.Atoi(strings.TrimSpace(rawKey))
		if err != nil || ep < 0 || ep > chain.MaxBackfillEpisodeNumber {
			continue
		}
		key := strconv.Itoa(ep)
		if prev, exists := out[key]; !exists || val > prev {
			out[key] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneNormalizedPluginEpisodes(src []int, allowZero bool) []int {
	if len(src) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(src))
	out := make([]int, 0, len(src))
	for _, ep := range src {
		if allowZero {
			if ep < 0 || ep > chain.MaxBackfillEpisodeNumber {
				continue
			}
		} else if ep <= 0 || ep > chain.MaxBackfillEpisodeNumber {
			continue
		}
		if _, dup := seen[ep]; dup {
			continue
		}
		seen[ep] = struct{}{}
		out = append(out, ep)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	return out
}

func projectPluginVersionProgress(
	ctx context.Context,
	sc *chain.SubscribeChain,
	s *chain.SubscribeRecord,
) map[string]pluginsdk.SubscribeVersionProgress {
	if s == nil || len(s.VersionProgress) == 0 {
		return nil
	}
	out := make(map[string]pluginsdk.SubscribeVersionProgress, len(s.VersionProgress))
	for rawVID, vp := range s.VersionProgress {
		vid := strings.TrimSpace(rawVID)
		if vid == "" {
			continue
		}
		curPri := vp.CurrentPriority
		if curPri < 0 {
			curPri = 0
		}
		lack := vp.LackEpisode
		if lack < 0 {
			lack = 0
		}
		var status chain.VersionBestVersionStatus
		if sc != nil {
			status = sc.EvaluateVersionBestVersionStatus(ctx, s, vid)
		} else {
			status = chain.EvaluateVersionBestVersionStatusFallback(s, vid)
		}
		// 严格仅投影非敏感只读字段，绝不透出 vp.ExistingRelPaths 等本机路径。
		out[vid] = pluginsdk.SubscribeVersionProgress{
			CurrentPriority:              curPri,
			EpisodePriority:              clonePluginEpisodePriority(vp.EpisodePriority),
			CompletedEpisodes:            cloneNormalizedPluginEpisodes(vp.CompletedEpisodes, s.Type == domain.MediaTypeMovie),
			MissingEpisodes:              cloneNormalizedPluginEpisodes(status.MissingEpisodes, false),
			LackEpisode:                  lack,
			Completed:                    vp.Completed,
			State:                        strings.TrimSpace(vp.State),
			BestVersionSatisfied:         status.BestVersionSatisfied,
			BestVersionSatisfiedEpisodes: cloneNormalizedPluginEpisodes(status.BestVersionSatisfiedEpisodes, false),
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (a *pluginSubscribeAdapter) toPluginSubscribeItem(ctx context.Context, s *chain.SubscribeRecord) pluginsdk.SubscribeItem {
	if s == nil {
		return pluginsdk.SubscribeItem{}
	}
	tot := s.TotalEpisode
	start := s.StartEpisode
	lack := s.LackEpisode
	epGroup := ""
	if s.EpisodeGroup != nil {
		epGroup = *s.EpisodeGroup
	}
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	var (
		bestSatisfied    bool
		bestSatisfiedEps []int
	)
	if sc != nil {
		bestSatisfied, bestSatisfiedEps = sc.EvaluateBestVersionStatus(ctx, s)
	} else {
		bestSatisfied, bestSatisfiedEps = chain.EvaluateBestVersionStatusFallback(s)
	}
	curPri := s.CurrentPriority
	if curPri < 0 {
		curPri = 0
	}
	epPriCopy := clonePluginEpisodePriority(s.EpisodePriority)
	verProgCopy := projectPluginVersionProgress(ctx, sc, s)
	var compCopy []int
	if len(s.CompletedEpisodes) > 0 {
		compCopy = append([]int(nil), s.CompletedEpisodes...)
	}
	var satEpsCopy []int
	if len(bestSatisfiedEps) > 0 {
		satEpsCopy = append([]int(nil), bestSatisfiedEps...)
	}
	var sitesCopy []int64
	if len(s.Sites) > 0 {
		sitesCopy = append([]int64(nil), s.Sites...)
	}
	var fgCopy []string
	if len(s.FilterGroups) > 0 {
		fgCopy = append([]string(nil), s.FilterGroups...)
	}
	var varTypesCopy []string
	if len(s.IncludeVariantTypes) > 0 {
		varTypesCopy = append([]string(nil), s.IncludeVariantTypes...)
	}
	mediaSource, mediaID := resolveSubscribeMediaIdentity(s)
	filterVal := strings.TrimSpace(s.Filter)
	if filterVal == "" && len(fgCopy) == 1 {
		filterVal = strings.TrimSpace(fgCopy[0])
	}
	return pluginsdk.SubscribeItem{
		ID:                           s.ID,
		Name:                         s.Name,
		Year:                         s.Year,
		Type:                         string(s.Type),
		Keyword:                      s.Keyword,
		TMDBID:                       s.TMDBID,
		IMDBID:                       s.IMDBID,
		DoubanID:                     s.DoubanID,
		BangumiID:                    s.BangumiID,
		MediaSource:                  mediaSource,
		MediaID:                      mediaID,
		Season:                       chain.EffectiveSubscribeSeasonPtr(s),
		EpisodeGroup:                 epGroup,
		Poster:                       s.Poster,
		Backdrop:                     s.Backdrop,
		Description:                  s.Description,
		Vote:                         s.Vote,
		State:                        s.State,
		TotalEpisode:                 &tot,
		ManualTotalEpisode:           s.ManualTotalEpisode,
		StartEpisode:                 &start,
		LackEpisode:                  &lack,
		CompletedEpisodes:            compCopy,
		Sites:                        sitesCopy,
		Downloader:                   s.Downloader,
		SavePath:                     s.SavePath,
		TargetStorage:                s.TargetStorage,
		Filter:                       filterVal,
		FilterGroups:                 fgCopy,
		Include:                      s.Include,
		Exclude:                      s.Exclude,
		Quality:                      s.Quality,
		Resolution:                   s.Resolution,
		Effect:                       s.Effect,
		ReleaseGroup:                 s.ReleaseGroup,
		EpisodeOffset:                s.EpisodeOffset,
		CustomWords:                  s.CustomWords,
		UpgradeMinDelta:              s.UpgradeMinDelta,
		BestVersion:                  s.BestVersion,
		BestVersionFull:              s.BestVersionFull,
		BestVersionTimeoutDays:       chain.CloneIntPtr(s.BestVersionTimeoutDays),
		BestVersionSatisfied:         bestSatisfied,
		BestVersionSatisfiedEpisodes: satEpsCopy,
		CurrentPriority:              curPri,
		EpisodePriority:              epPriCopy,
		VersionProgress:              verProgCopy,
		ReplaceOldOnUpgrade:          s.ReplaceOldOnUpgrade,
		HoldForBestVersion:           s.HoldForBestVersion,
		SkipLibraryCheck:             s.SkipLibraryCheck,
		SearchIMDBID:                 s.SearchIMDBID,
		MediaCategory:                s.MediaCategory,
		IncludeVariants:              s.IncludeVariants,
		IncludeVariantTypes:          varTypesCopy,
		VersionMode:                  s.VersionMode,
		UserNote:                     s.UserNote,
		Date:                         s.Date,
		LastUpdate:                   s.LastUpdate,
		Username:                     s.Username,
	}
}

func (a *pluginSubscribeAdapter) ListSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	return a.listSubscribes(ctx, username, false)
}

// ListAllSubscribes 查询全部未归档订阅（包含 N/R/H/S/P，与 Web 前端 ListAllSubscribes 语义对齐）。
func (a *pluginSubscribeAdapter) ListAllSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	return a.listSubscribes(ctx, username, true)
}

func (a *pluginSubscribeAdapter) listSubscribes(ctx context.Context, username string, includeInactive bool) ([]pluginsdk.SubscribeItem, error) {
	if a.repo == nil {
		return []pluginsdk.SubscribeItem{}, nil
	}
	var (
		list []*chain.SubscribeRecord
		err  error
	)
	if includeInactive {
		list, err = a.repo.ListAllSubscribesLite(ctx)
	} else {
		list, err = a.repo.ListActiveSubscribesLite(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.SubscribeItem, 0, len(list))
	for _, s := range list {
		if username != "" && s.Username != username {
			continue
		}
		out = append(out, a.toPluginSubscribeItem(ctx, s))
	}
	return out, nil
}

func normalizePluginEpisodeGroup(ep *string) string {
	if ep == nil {
		return ""
	}
	return strings.TrimSpace(*ep)
}

func (a *pluginSubscribeAdapter) UserHasSubscribe(ctx context.Context, req pluginsdk.SubscribeExistsRequest) (bool, error) {
	if a.repo == nil {
		return false, nil
	}
	// 使用 Lite 列表避免扫描巨型 decision_summary，并覆盖暂停态（S/P）与 SubscribeChain.findDuplicateSubscribe 保持一致
	list, err := a.repo.ListAllSubscribesLite(ctx)
	if err != nil {
		return false, err
	}
	wantType := domain.NormalizeMediaType(req.Type)
	wantDouban := strings.TrimSpace(req.DoubanID)
	wantEpGrp := strings.TrimSpace(req.EpisodeGroup)
	wantSeason := req.Season
	if wantSeason == nil && wantType == domain.MediaTypeTV {
		s1 := 1
		wantSeason = &s1
	}
	for _, s := range list {
		if req.Username != "" && s.Username != req.Username {
			continue
		}
		if wantType != "" && wantType != domain.MediaTypeUnknown && s.Type != domain.MediaTypeUnknown && s.Type != wantType {
			continue
		}
		if wantEpGrp != "" && normalizePluginEpisodeGroup(s.EpisodeGroup) != wantEpGrp {
			continue
		}
		if req.TMDBID != nil && *req.TMDBID > 0 && s.TMDBID == *req.TMDBID {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || chain.EffectiveSubscribeSeason(s) == *wantSeason {
				return true, nil
			}
		}
		if wantDouban != "" && strings.TrimSpace(s.DoubanID) == wantDouban {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || chain.EffectiveSubscribeSeason(s) == *wantSeason {
				return true, nil
			}
		}
		if req.BangumiID != nil && *req.BangumiID > 0 && s.BangumiID == *req.BangumiID {
			if wantType == domain.MediaTypeMovie || wantSeason == nil || chain.EffectiveSubscribeSeason(s) == *wantSeason {
				return true, nil
			}
		}
	}
	return false, nil
}

func validatePluginSubscribeSavePath(ctx context.Context, database *db.DB, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("save_path 含非法空字节")
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", errors.New("save_path 必须为绝对路径")
	}
	for _, seg := range strings.Split(strings.ReplaceAll(trimmed, "\\", "/"), "/") {
		if seg == ".." {
			return "", errors.New("save_path 禁止包含上级目录穿越 ..")
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(trimmed))
	for _, forbidden := range []string{"/etc", "/proc", "/sys", "/dev", "/root", "/boot", "/usr", "/bin", "/sbin"} {
		if cleaned == forbidden || strings.HasPrefix(cleaned, forbidden+"/") {
			return "", fmt.Errorf("save_path 禁止指向系统受保护目录: %s", cleaned)
		}
	}
	// 若宿主已配置 Directories，约束 save_path 必须落在任一已配置下载/媒体库目录根内
	if database != nil {
		if rawDirs, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && rawDirs != nil {
			if arr, ok := rawDirs.([]any); ok && len(arr) > 0 {
				roots := make([]string, 0, len(arr)*2)
				for _, item := range arr {
					m, ok := item.(map[string]any)
					if !ok {
						continue
					}
					for _, k := range []string{"download_path", "library_path", "dir_src_path", "dir_dest_path"} {
						if p, ok := m[k].(string); ok && strings.HasPrefix(strings.TrimSpace(p), "/") {
							roots = append(roots, filepath.ToSlash(filepath.Clean(strings.TrimSpace(p))))
						}
					}
				}
				if len(roots) > 0 {
					allowed := false
					for _, r := range roots {
						if r == "/" {
							continue
						}
						if cleaned == r || strings.HasPrefix(cleaned, r+"/") {
							allowed = true
							break
						}
					}
					if !allowed {
						return "", fmt.Errorf("save_path (%s) 未落在系统已配置的下载或媒体库根目录内", cleaned)
					}
				}
			}
		}
	}
	return cleaned, nil
}

func backfillPluginSubscribeRecordIdentity(rec *chain.SubscribeRecord) {
	if rec == nil {
		return
	}
	rawMediaID := strings.TrimSpace(rec.MediaID)
	if rawMediaID == "" {
		return
	}
	source := normalizeSubscribeMediaSource(rec.MediaSource)
	idBody := rawMediaID
	if idx := strings.IndexByte(rawMediaID, ':'); idx > 0 {
		if prefix := normalizeSubscribeMediaSource(rawMediaID[:idx]); prefix != "" {
			source = prefix
			idBody = strings.TrimSpace(rawMediaID[idx+1:])
		}
	}
	if idBody == "" {
		return
	}
	switch source {
	case "tmdb":
		if rec.TMDBID <= 0 {
			if v, err := strconv.Atoi(idBody); err == nil && v > 0 {
				rec.TMDBID = v
			}
		}
	case "douban":
		if rec.DoubanID == "" {
			rec.DoubanID = idBody
		}
	case "bangumi":
		if rec.BangumiID <= 0 {
			if v, err := strconv.Atoi(idBody); err == nil && v > 0 {
				rec.BangumiID = v
			}
		}
	case "imdb":
		if rec.IMDBID == "" {
			rec.IMDBID = idBody
		}
	}
}

const maxPluginSubscribeMediaCategoryRunes = 128

func validatePluginSubscribeMediaCategory(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	runeCount := 0
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: media_category 不能包含控制字符", chain.ErrInvalidSubscribeParam)
		}
		runeCount++
		if runeCount > maxPluginSubscribeMediaCategoryRunes {
			return "", fmt.Errorf("%w: media_category 长度不能超过 %d 个字符", chain.ErrInvalidSubscribeParam, maxPluginSubscribeMediaCategoryRunes)
		}
	}
	return trimmed, nil
}

func validateAndNormalizePluginSubscribeV1015Config(
	upgradeMinDelta int,
	versionMode string,
	includeVariantTypes []string,
	mediaCategory string,
) (int, string, []string, string, error) {
	if upgradeMinDelta < 0 {
		return 0, "", nil, "", fmt.Errorf("%w: 升级最小分差 (upgrade_min_delta) 不能为负数", chain.ErrInvalidSubscribeParam)
	}
	normMode, err := chain.ValidateVersionMode(versionMode)
	if err != nil {
		return 0, "", nil, "", err
	}
	normVariants, err := chain.ValidateIncludeVariantTypes(includeVariantTypes)
	if err != nil {
		return 0, "", nil, "", err
	}
	cleanCategory, err := validatePluginSubscribeMediaCategory(mediaCategory)
	if err != nil {
		return 0, "", nil, "", err
	}
	return upgradeMinDelta, normMode, normVariants, cleanCategory, nil
}

// buildSubscribeRecordFromPluginRequest 将插件侧 AddSubscribeRequest 统一映射为 SubscribeRecord，
// 供 AddSubscribe 与 AddSubscribeHistory 共享，消除两处字段映射漂移。
func buildSubscribeRecordFromPluginRequest(req pluginsdk.AddSubscribeRequest, savePath string) *chain.SubscribeRecord {
	var epGroup *string
	if g := strings.TrimSpace(req.EpisodeGroup); g != "" {
		epGroup = &g
	}
	mediaSource := strings.TrimSpace(req.MediaSource)
	mediaID := strings.TrimSpace(req.MediaID)
	if mediaID == "" {
		mediaID = strings.TrimSpace(req.MediaIDRaw)
	}
	var variantTypes []string
	if len(req.IncludeVariantTypes) > 0 {
		variantTypes = append([]string(nil), req.IncludeVariantTypes...)
	}
	rec := &chain.SubscribeRecord{
		Name:                   req.Title,
		Year:                   req.Year,
		Type:                   domain.NormalizeMediaType(req.Type),
		Keyword:                strings.TrimSpace(req.Keyword),
		IMDBID:                 strings.TrimSpace(req.IMDBID),
		DoubanID:               strings.TrimSpace(req.DoubanID),
		MediaSource:            mediaSource,
		MediaID:                mediaID,
		Poster:                 strings.TrimSpace(req.Poster),
		Backdrop:               strings.TrimSpace(req.Backdrop),
		Description:            strings.TrimSpace(req.Description),
		Username:               req.Username,
		Sites:                  append([]int64(nil), req.Sites...),
		Filter:                 strings.TrimSpace(req.Filter),
		FilterGroups:           append([]string(nil), req.FilterGroups...),
		Downloader:             strings.TrimSpace(req.Downloader),
		SavePath:               savePath,
		TargetStorage:          strings.TrimSpace(req.TargetStorage),
		Quality:                strings.TrimSpace(req.Quality),
		Resolution:             strings.TrimSpace(req.Resolution),
		Effect:                 strings.TrimSpace(req.Effect),
		ReleaseGroup:           strings.TrimSpace(req.ReleaseGroup),
		EpisodeOffset:          strings.TrimSpace(req.EpisodeOffset),
		Include:                strings.TrimSpace(req.Include),
		Exclude:                strings.TrimSpace(req.Exclude),
		CustomWords:            strings.TrimSpace(req.CustomWords),
		UpgradeMinDelta:        req.UpgradeMinDelta,
		BestVersion:            req.BestVersion != 0,
		BestVersionFull:        req.BestVersionFull,
		BestVersionTimeoutDays: chain.CloneIntPtr(req.BestVersionTimeoutDays),
		HoldForBestVersion:     req.HoldForBestVersion,
		ReplaceOldOnUpgrade:    req.ReplaceOldOnUpgrade,
		SearchIMDBID:           req.SearchIMDBID,
		SkipLibraryCheck:       req.SkipLibraryCheck,
		MediaCategory:          strings.TrimSpace(req.MediaCategory),
		IncludeVariants:        req.IncludeVariants,
		IncludeVariantTypes:    variantTypes,
		VersionMode:            strings.TrimSpace(req.VersionMode),
		SkipNotify:             req.SkipNotify,
		UserNote:               strings.TrimSpace(req.UserNote),
		EpisodeGroup:           epGroup,
	}
	if strings.TrimSpace(req.Filter) != "" && len(rec.FilterGroups) == 0 {
		rec.FilterGroups = []string{strings.TrimSpace(req.Filter)}
	}
	if req.ManualTotalEpisode != nil {
		rec.ManualTotalEpisode = *req.ManualTotalEpisode
		if *req.ManualTotalEpisode {
			if rec.Note == nil {
				rec.Note = map[string]any{}
			}
			rec.Note["manual_total_episode"] = true
		}
	}
	if st := strings.TrimSpace(req.State); st != "" && chain.IsValidSubscribeState(st) {
		rec.State = chain.NormalizeSubscribeState(st)
	}
	if req.Vote != nil {
		rec.Vote = *req.Vote
	}
	if req.TMDBID != nil {
		rec.TMDBID = *req.TMDBID
	}
	if req.BangumiID != nil {
		rec.BangumiID = *req.BangumiID
	}
	if req.Season != nil {
		rec.Season = *req.Season
		if rec.Type == domain.MediaTypeTV && *req.Season == 0 {
			if rec.Note == nil {
				rec.Note = map[string]any{}
			}
			rec.Note["explicit_season_zero"] = true
		}
	}
	if req.TotalEpisode != nil {
		rec.TotalEpisode = *req.TotalEpisode
	}
	if req.StartEpisode != nil {
		rec.StartEpisode = *req.StartEpisode
	}
	if rec.TMDBID <= 0 && rec.DoubanID == "" && rec.BangumiID <= 0 && req.AniListID != nil && *req.AniListID > 0 {
		if rec.MediaSource == "" {
			rec.MediaSource = "anilist"
		}
		if rec.MediaID == "" {
			rec.MediaID = strconv.Itoa(*req.AniListID)
		}
	}
	backfillPluginSubscribeRecordIdentity(rec)
	return rec
}

func (a *pluginSubscribeAdapter) AddSubscribe(ctx context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	a.mu.RLock()
	sc := a.chain
	libChk := a.libChecker
	a.mu.RUnlock()
	if sc == nil {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: "订阅链未初始化"}, nil
	}
	safeSavePath, perr := validatePluginSubscribeSavePath(ctx, a.db, req.SavePath)
	if perr != nil {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: perr.Error()}, nil
	}
	normDelta, normMode, normVariants, cleanCategory, verr := validateAndNormalizePluginSubscribeV1015Config(
		req.UpgradeMinDelta,
		req.VersionMode,
		req.IncludeVariantTypes,
		req.MediaCategory,
	)
	if verr != nil {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: verr.Error()}, nil
	}
	if req.BestVersionTimeoutDays != nil && *req.BestVersionTimeoutDays < 0 {
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: "洗版时限 (best_version_timeout_days) 不能为负数"}, nil
	}
	rec := buildSubscribeRecordFromPluginRequest(req, safeSavePath)
	rec.UpgradeMinDelta = normDelta
	rec.VersionMode = normMode
	rec.IncludeVariantTypes = normVariants
	rec.MediaCategory = cleanCategory
	rec.State = chain.SubscribeStateNew
	// 宿主侧二次入库防重兜底：当调用方未显式放行 ExistOK/SkipLibraryCheck 时，拦截媒体库已完整存在的影视
	if !req.ExistOK && !req.SkipLibraryCheck && libChk != nil {
		if pres, perr := libChk.CheckLibraryPresence(ctx, rec); perr == nil {
			if rec.Type == domain.MediaTypeMovie && pres.MovieExists {
				return &pluginsdk.AddSubscribeResponse{Success: false, Message: "该电影已在媒体库中，已跳过重复订阅"}, nil
			}
			if rec.Type == domain.MediaTypeTV && rec.TotalEpisode > 0 {
				targetSeason := chain.EffectiveSubscribeSeason(rec)
				eps := pres.SeasonEpisodes[targetSeason]
				if len(eps) >= rec.TotalEpisode {
					epSet := make(map[int]bool, len(eps))
					for _, e := range eps {
						epSet[e] = true
					}
					allCovered := true
					for ep := 1; ep <= rec.TotalEpisode; ep++ {
						if !epSet[ep] {
							allCovered = false
							break
						}
					}
					if allCovered {
						return &pluginsdk.AddSubscribeResponse{
							Success: false,
							Message: fmt.Sprintf("该剧集第 %d 季已在媒体库完整存在（%d/%d 集），已跳过重复订阅", targetSeason, len(eps), rec.TotalEpisode),
						}, nil
					}
				}
			}
		}
	}
	// triggerImmediate 固定为 false，由后台 JobNewSubscribeSearch 异步补搜，避免在插件 UDS RPC 内同步跑 PT 搜索触发 35s 超时
	id, err := sc.AddSubscribe(ctx, rec, req.SkipIntercept, false)
	if err != nil {
		if req.ExistOK && strings.Contains(err.Error(), "已存在") {
			var existID int64
			if dup, derr := sc.FindDuplicateSubscribeExcluding(ctx, rec, 0); derr == nil && dup != nil && dup.ID > 0 {
				existID = dup.ID
			}
			return &pluginsdk.AddSubscribeResponse{
				Success:     true,
				SubscribeID: existID,
				Message:     err.Error(),
			}, nil
		}
		return &pluginsdk.AddSubscribeResponse{Success: false, Message: err.Error()}, nil
	}
	return &pluginsdk.AddSubscribeResponse{Success: true, SubscribeID: id}, nil
}

func (a *pluginSubscribeAdapter) SetSubscribeState(ctx context.Context, req pluginsdk.SetSubscribeStateRequest) (*pluginsdk.SetSubscribeStateResponse, error) {
	if a.repo == nil {
		return &pluginsdk.SetSubscribeStateResponse{}, nil
	}
	targetState := chain.NormalizeSubscribeState(req.State)
	if targetState != chain.SubscribeStateRunning && targetState != chain.SubscribeStatePaused {
		return nil, fmt.Errorf("不支持的订阅状态: %s", req.State)
	}
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	res := &pluginsdk.SetSubscribeStateResponse{}
	for _, id := range req.IDs {
		if id <= 0 {
			continue
		}
		unlock := func() {}
		if sc != nil {
			u, lerr := sc.AcquireSubscribeLock(ctx, id)
			if lerr != nil {
				if res.FailedIDs == nil {
					res.FailedIDs = make(map[int64]string)
				}
				res.FailedIDs[id] = lerr.Error()
				continue
			}
			unlock = u
		}
		sub, err := a.repo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			unlock()
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = "订阅不存在"
			continue
		}
		prevState := sub.State
		sub.State = targetState
		chain.SyncBestVersionTimerOnStateChange(sub, prevState, targetState, time.Now().UTC())
		if err := a.repo.SaveSubscribe(ctx, sub); err != nil {
			unlock()
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = err.Error()
			continue
		}
		if sc != nil {
			sc.InvalidateRSSSeenForSubscribe(id)
		}
		unlock()
		if a.bus != nil {
			a.bus.Publish(ctx, domain.EventSubscribeModified, map[string]any{
				"subscribe_id":   sub.ID,
				"subscribe_info": sub,
				"source":         "plugin",
			})
		}
		res.UpdatedIDs = append(res.UpdatedIDs, id)
	}
	return res, nil
}

func (a *pluginSubscribeAdapter) RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	res := &pluginsdk.RemoveSubscribesResponse{}
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		unlock := func() {}
		if sc != nil {
			u, lerr := sc.AcquireSubscribeLock(ctx, id)
			if lerr != nil {
				if res.FailedIDs == nil {
					res.FailedIDs = make(map[int64]string)
				}
				res.FailedIDs[id] = lerr.Error()
				continue
			}
			unlock = u
		}
		var deletedSub *chain.SubscribeRecord
		if a.repo != nil {
			deletedSub, _ = a.repo.GetSubscribe(ctx, id)
		}
		if err := a.db.DeleteSubscribeByID(ctx, id); err != nil {
			unlock()
			if res.FailedIDs == nil {
				res.FailedIDs = make(map[int64]string)
			}
			res.FailedIDs[id] = err.Error()
			continue
		}
		if a.repo != nil {
			a.repo.InvalidateCompactDecisionCache(id)
		}
		if sc != nil {
			sc.ReleaseLeasesBySubscribeID(id)
			sc.InvalidateRSSSeenForSubscribe(id)
		}
		unlock()
		if a.bus != nil {
			payload := map[string]any{
				"subscribe_id": id,
				"source":       "plugin",
			}
			if deletedSub != nil {
				payload["subscribe_info"] = deletedSub
			}
			a.bus.Publish(ctx, domain.EventSubscribeDeleted, payload)
		}
		res.DeletedIDs = append(res.DeletedIDs, id)
	}
	return res, nil
}

func (a *pluginSubscribeAdapter) AddSubscribeHistory(ctx context.Context, req pluginsdk.AddSubscribeRequest) error {
	if a.repo == nil {
		return nil
	}
	savePath := strings.TrimSpace(req.SavePath)
	if strings.ContainsRune(savePath, 0) {
		return errors.New("save_path 含非法空字节")
	}
	rec := buildSubscribeRecordFromPluginRequest(req, savePath)
	return a.repo.ArchiveSubscribe(ctx, rec)
}

var _ pluginhost.SubscribeAllLister = (*pluginSubscribeAdapter)(nil)
var _ pluginhost.SubscribeHistoryReader = (*pluginSubscribeAdapter)(nil)
var _ pluginhost.SubscribeMutationGateway = (*pluginSubscribeAdapter)(nil)
var _ pluginhost.SubscribeEpisodeRollbackGateway = (*pluginSubscribeAdapter)(nil)

func mapSubscribeMutationError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, chain.ErrSubscribeNotFound):
		return fmt.Errorf("%w: %s", pluginhost.ErrSubscribeNotFound, err.Error())
	case errors.Is(err, chain.ErrInvalidSubscribeParam):
		return fmt.Errorf("%w: %s", pluginhost.ErrSubscribeBadRequest, err.Error())
	default:
		return err
	}
}

func (a *pluginSubscribeAdapter) buildTransferPresenceFetcher() chain.SubscribeTransferPresenceFetcher {
	if a.db == nil {
		return nil
	}
	return func(ctx context.Context, target *chain.SubscribeRecord, basePresence chain.LibraryPresence) (chain.LibraryPresence, bool) {
		if target == nil || target.TMDBID <= 0 {
			return chain.LibraryPresence{}, false
		}
		queryFn := a.db.QueryVerifiedTransferPresence
		if basePresence.LiveQueried {
			queryFn = a.db.QueryVerifiedLocalTransferPresence
		}
		tfPres, qerr := queryFn(ctx, target.Type, target.TMDBID)
		if qerr != nil || (!tfPres.MovieExists && len(tfPres.SeasonEpisodes) == 0) {
			return chain.LibraryPresence{}, false
		}
		return chain.LibraryPresence{
			MovieExists:    tfPres.MovieExists,
			SeasonEpisodes: tfPres.SeasonEpisodes,
		}, true
	}
}

func (a *pluginSubscribeAdapter) RefreshSubscribeProgress(
	ctx context.Context,
	pluginID string,
	req pluginsdk.RefreshSubscribeProgressRequest,
) (*pluginsdk.SubscribeMutationResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	if req.SubscribeID <= 0 {
		return nil, fmt.Errorf("%w: subscribe_id 必须为正整数", pluginhost.ErrSubscribeBadRequest)
	}
	updated, err := sc.RecomputeSubscribeProgress(ctx, req.SubscribeID, a.buildTransferPresenceFetcher())
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	if updated == nil {
		return nil, pluginhost.ErrSubscribeNotFound
	}
	item := a.toPluginSubscribeItem(ctx, updated)
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控重算订阅进度完成",
			"plugin_id", pluginID,
			"sub_id", updated.ID,
			"name", updated.Name,
			"season", updated.Season,
			"completed_count", len(updated.CompletedEpisodes),
			"lack_episode", updated.LackEpisode,
			"best_version_satisfied", item.BestVersionSatisfied,
		)
	}
	return &pluginsdk.SubscribeMutationResponse{
		Success:   true,
		Message:   "订阅进度重算完成",
		Subscribe: &item,
	}, nil
}

func (a *pluginSubscribeAdapter) BackfillSubscribeEpisodes(
	ctx context.Context,
	pluginID string,
	req pluginsdk.BackfillSubscribeEpisodesRequest,
) (*pluginsdk.SubscribeMutationResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	updated, err := sc.BackfillSubscribeEpisodes(ctx, req.SubscribeID, chain.SubscribeBackfillOptions{
		Episodes:          req.Episodes,
		VersionID:         req.VersionID,
		MarkBestSatisfied: req.MarkBestSatisfied,
	})
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	item := a.toPluginSubscribeItem(ctx, updated)
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控回填订阅集数完成",
			"plugin_id", pluginID,
			"sub_id", updated.ID,
			"name", updated.Name,
			"season", updated.Season,
			"episodes", req.Episodes,
			"mark_best_satisfied", req.MarkBestSatisfied,
			"lack_episode", updated.LackEpisode,
			"best_version_satisfied", item.BestVersionSatisfied,
		)
	}
	return &pluginsdk.SubscribeMutationResponse{
		Success:   true,
		Message:   "已受控回填订阅进度",
		Subscribe: &item,
	}, nil
}

func (a *pluginSubscribeAdapter) RollbackSubscribeEpisodes(
	ctx context.Context,
	pluginID string,
	req pluginsdk.RollbackSubscribeEpisodesRequest,
) (*pluginsdk.RollbackSubscribeEpisodesResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	res, err := sc.RollbackSubscribeEpisodes(ctx, req.SubscribeID, chain.SubscribeRollbackOptions{
		Episodes:  req.Episodes,
		VersionID: req.VersionID,
	})
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	item := a.toPluginSubscribeItem(ctx, res.Subscribe)
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控回退订阅已完成集数完成",
			"plugin_id", pluginID,
			"sub_id", res.Subscribe.ID,
			"name", res.Subscribe.Name,
			"season", res.Subscribe.Season,
			"episodes", req.Episodes,
			"version_id", req.VersionID,
			"changed", res.Changed,
			"removed_episodes", res.RemovedEpisodes,
			"lack_episode", res.Subscribe.LackEpisode,
			"best_version_satisfied", item.BestVersionSatisfied,
		)
	}
	msg := "目标集数未在已完成列表中，无需回退"
	if res.Changed {
		msg = "已受控回退订阅已完成集数"
	}
	return &pluginsdk.RollbackSubscribeEpisodesResponse{
		Success:         true,
		Message:         msg,
		Changed:         res.Changed,
		RemovedEpisodes: res.RemovedEpisodes,
		Subscribe:       &item,
	}, nil
}

func (a *pluginSubscribeAdapter) MutateSubscribeBestVersion(
	ctx context.Context,
	pluginID string,
	req pluginsdk.MutateSubscribeBestVersionRequest,
) (*pluginsdk.SubscribeMutationResponse, error) {
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	if sc == nil {
		return nil, pluginhost.ErrSubscribeUnavailable
	}
	res, err := sc.MutateSubscribeBestVersion(ctx, req.SubscribeID, chain.SubscribeBestVersionMutationOptions{
		Action:            req.Action,
		Episodes:          req.Episodes,
		VersionID:         req.VersionID,
		ArchiveIfComplete: req.ArchiveIfComplete,
	})
	if err != nil {
		return nil, mapSubscribeMutationError(err)
	}
	item := a.toPluginSubscribeItem(ctx, res.Subscribe)
	if a.logs != nil {
		a.logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "插件受控洗版状态变更完成",
			"plugin_id", pluginID,
			"action", req.Action,
			"sub_id", res.Subscribe.ID,
			"name", res.Subscribe.Name,
			"season", res.Subscribe.Season,
			"episodes", req.Episodes,
			"archived", res.Archived,
			"best_version_satisfied", item.BestVersionSatisfied,
		)
	}
	msg := "已更新洗版状态"
	if res.Archived {
		msg = "洗版已达标并归档订阅"
	} else if strings.EqualFold(req.Action, pluginsdk.SubscribeBestVersionActionRollback) {
		msg = "已回滚洗版优先级"
	}
	return &pluginsdk.SubscribeMutationResponse{
		Success:   true,
		Message:   msg,
		Archived:  res.Archived,
		Subscribe: &item,
	}, nil
}

func (a *pluginSubscribeAdapter) ListSubscribeHistory(ctx context.Context, limit int) ([]pluginsdk.SubscribeHistoryItem, error) {
	if a.db == nil {
		return []pluginsdk.SubscribeHistoryItem{}, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := a.db.Query(
		ctx,
		`SELECT id, COALESCE(name,''), COALESCE(year,''), COALESCE(type,''), COALESCE(tmdbid,0), COALESCE(season,0),
		 COALESCE(poster,''), COALESCE(backdrop,''), COALESCE(date,''), COALESCE(username,''), COALESCE(episode_group,''), COALESCE(total_episode,0),
		 best_version_timeout_days, COALESCE(archive_reason,'')
		 FROM subscribehistory ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]pluginsdk.SubscribeHistoryItem, 0, 32)
	for rows.Next() {
		var (
			it         pluginsdk.SubscribeHistoryItem
			timeoutRaw sql.NullInt64
		)
		if err := rows.Scan(
			&it.ID, &it.Name, &it.Year, &it.Type, &it.TMDBID, &it.Season,
			&it.Poster, &it.Backdrop, &it.Date, &it.Username, &it.EpisodeGroup, &it.TotalEpisode,
			&timeoutRaw, &it.ArchiveReason,
		); err != nil {
			return nil, err
		}
		if timeoutRaw.Valid {
			v := int(timeoutRaw.Int64)
			it.BestVersionTimeoutDays = &v
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (a *pluginSubscribeAdapter) DeleteUserSubscribes(ctx context.Context, username string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	targetUser := strings.TrimSpace(username)
	if targetUser == "" {
		return nil, errors.New("username 不能为空")
	}
	items, err := a.ListSubscribes(ctx, targetUser)
	if err != nil {
		return nil, err
	}
	a.mu.RLock()
	sc := a.chain
	a.mu.RUnlock()
	var ids []int64
	for _, it := range items {
		// 纵深防御：二次确认订阅归属目标用户，绝不误删其他用户订阅
		if strings.TrimSpace(it.Username) != targetUser {
			continue
		}
		unlock := func() {}
		if sc != nil {
			u, lerr := sc.AcquireSubscribeLock(ctx, it.ID)
			if lerr != nil {
				continue
			}
			unlock = u
		}
		deletedOK := false
		if err := a.db.DeleteSubscribeByID(ctx, it.ID); err == nil {
			deletedOK = true
			if a.repo != nil {
				a.repo.InvalidateCompactDecisionCache(it.ID)
			}
			if sc != nil {
				sc.ReleaseLeasesBySubscribeID(it.ID)
				sc.InvalidateRSSSeenForSubscribe(it.ID)
			}
			ids = append(ids, it.ID)
		}
		unlock()
		if deletedOK && a.bus != nil {
			a.bus.Publish(ctx, domain.EventSubscribeDeleted, map[string]any{
				"subscribe_id":   it.ID,
				"subscribe_info": it,
				"source":         "plugin",
			})
		}
	}
	return &pluginsdk.DeleteUserSubscribesResponse{DeletedCount: len(ids), DeletedIDs: ids}, nil
}

type pluginLogSinkAdapter struct{ logs *logging.Manager }

func (a *pluginLogSinkAdapter) WritePluginLog(scope string, level string, msg string, fields map[string]any) {
	if a.logs == nil {
		return
	}
	lvl, err := logging.ParseSlogLevel(level)
	if err != nil {
		lvl = slog.LevelInfo
	}
	a.logs.EmitDirect(context.Background(), scope, lvl, msg, fields)
}

// ==================== 7. Telegram 双向交互统一回调分发（对齐 #34/#35 提醒） ====================

// NewTelegramInteractionHandler 构建兼容旧签名的 TG 交互回调分发器（底层统一复用 NewTelegramBotHandler）。
func NewTelegramInteractionHandler(
	logs *logging.Manager,
	bus domain.EventPublisher,
	webhookProc *mediaserver.WebhookProcessor,
	cloud *cloud115.Client,
	pluginMgr *pluginhost.Manager,
) *notify.TelegramInteractionHandler {
	return NewTelegramBotHandler(TelegramBotDeps{
		Logs:        logs,
		Bus:         bus,
		WebhookProc: webhookProc,
		Cloud115:    cloud,
		PluginMgr:   pluginMgr,
	})
}

func dispatchEmbyDeleteCallback(ctx context.Context, proc *mediaserver.WebhookProcessor, idStr, action string) (*notify.CallbackResponse, error) {
	if proc == nil {
		return &notify.CallbackResponse{ToastText: "删片审批处理器未启用"}, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		return &notify.CallbackResponse{ToastText: "无效的删片确认单 ID"}, nil
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "strm", "confirm_strm":
		rec, err := proc.ApproveDelete(ctx, id, false)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "执行失败: " + err.Error()}, nil
		}
		if rec != nil && rec.Status == "executing" {
			return &notify.CallbackResponse{
				ToastText:    "正在后台删除本地 STRM",
				UpdateCard:   true,
				UpdatedTitle: "Emby 删片执行中（仅 STRM）",
				UpdatedText:  fmt.Sprintf("删片确认 #%d（%s）正在后台清理本地 STRM，完成后状态将自动更新。", rec.ID, rec.ItemName),
			}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已仅删除本地 STRM",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已确认（仅 STRM）",
			UpdatedText:  fmt.Sprintf("已执行删片确认 #%d（%s）：仅删除本地 STRM，已保留 115 云端源文件。", rec.ID, rec.ItemName),
		}, nil
	case "both", "confirm_both", "cloud":
		rec, err := proc.ApproveDelete(ctx, id, true)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "执行失败: " + err.Error()}, nil
		}
		if rec != nil && rec.Status == "executing" {
			return &notify.CallbackResponse{
				ToastText:    "正在后台删除 STRM 与云端文件",
				UpdateCard:   true,
				UpdatedTitle: "Emby 删片执行中（含云端）",
				UpdatedText:  fmt.Sprintf("删片确认 #%d（%s）正在后台清理本地 STRM 及云端文件，完成后状态将自动更新。", rec.ID, rec.ItemName),
			}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已删除 STRM 与 115 云端文件",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已确认（含云端）",
			UpdatedText:  fmt.Sprintf("已执行删片确认 #%d（%s）：已清理本地 STRM 及 115 云端文件。", rec.ID, rec.ItemName),
		}, nil
	case "reject", "cancel", "ignore":
		rec, err := proc.RejectDelete(ctx, id)
		if err != nil {
			return &notify.CallbackResponse{ToastText: "操作失败: " + err.Error()}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已忽略删片请求",
			UpdateCard:   true,
			UpdatedTitle: "Emby 删片已忽略",
			UpdatedText:  fmt.Sprintf("已忽略删片确认 #%d（%s）：所有本地与云端文件均保持完好。", rec.ID, rec.ItemName),
		}, nil
	default:
		return &notify.CallbackResponse{ToastText: "未知删片动作: " + action}, nil
	}
}

// ==================== 8. MCP 2.0 Backend 适配器 ====================

// NewMCPBackend 将真实 L2/L3 能力注入 MCP 2.0 Server（支撑全部 26 工具 / 4 资源 / 3 提示词）。
func NewMCPBackend(deps Dependencies) *mcp.Backend {
	superuser := "admin"
	if deps.Config != nil && deps.Config.Bootstrap != nil && deps.Config.Bootstrap.Superuser != "" {
		superuser = deps.Config.Bootstrap.Superuser
	}
	return &mcp.Backend{
		Version:   config.AppVersion,
		Superuser: superuser,
		TVRenameFormatHasVariant: func() bool {
			if deps.Config == nil {
				return false
			}
			return strings.Contains(deps.Config.GetString(context.Background(), "TV_RENAME_FORMAT", ""), "variant")
		},
		Media:     &mcpMediaAdapter{deps: deps},
		Torrent:   &mcpTorrentAdapter{deps: deps},
		Subscribe: &mcpSubscribeAdapter{deps: deps},
		Download:  &mcpDownloadAdapter{deps: deps, httpPool: &sharedProxyTransportPool{}},
		Transfer:  &mcpTransferAdapter{deps: deps},
		Site:      &mcpSiteAdapter{deps: deps},
		Workflow:  &mcpWorkflowAdapter{deps: deps},
		Logs:      &mcpLogAdapter{logs: deps.Logs},
		Cloud:     newMCPCloudAdapter(deps),
		Rules:     newMCPRuleAdapter(deps),
		Events:    deps.Bus,
		Plugins:   NewMCPPluginToolAdapter(deps.PluginManager),
	}
}

type mcpMediaAdapter struct{ deps Dependencies }

func (a *mcpMediaAdapter) Search(ctx context.Context, title, source string) (*domain.ParsedMedia, []domain.MediaInfo, error) {
	return a.SearchWithType(ctx, title, source, domain.MediaTypeUnknown)
}

func (a *mcpMediaAdapter) SearchWithType(ctx context.Context, title, source string, explicitType domain.MediaType) (*domain.ParsedMedia, []domain.MediaInfo, error) {
	if a.deps.MediaChain == nil && a.deps.Metadata == nil {
		return nil, []domain.MediaInfo{}, nil
	}
	normSource := strings.ToLower(strings.TrimSpace(source))
	if normSource != "" && !metadata.IsValidSearchSource(normSource) {
		return nil, nil, fmt.Errorf("%w: %s", metadata.ErrUnsupportedSearchSource, source)
	}
	rawTitle := strings.TrimSpace(title)
	if rawTitle == "" {
		return nil, []domain.MediaInfo{}, nil
	}
	searchCtx := metadata.WithSearchMode(ctx)

	var (
		parsed     *domain.ParsedMedia
		recognized *domain.MediaInfo
	)
	// 指定单一 source 时仅做本地词法解析，严禁走全源 Recognize 混入异源结果或吞掉指定源报错
	if normSource == "" && a.deps.MediaChain != nil {
		parsed, recognized, _ = a.deps.MediaChain.Recognize(searchCtx, rawTitle, "", nil, false)
	} else if a.deps.Recognizer != nil {
		parsed, _ = a.deps.Recognizer.Parse(ctx, rawTitle, "", nil, false)
	}

	searchKeyword := resolveMCPSearchKeyword(rawTitle, parsed, recognized)
	searchType := resolveMCPSearchMediaType(explicitType, parsed, recognized)

	runSearch := func(kw string, mt domain.MediaType) ([]domain.MediaInfo, error) {
		if normSource != "" {
			if a.deps.Metadata != nil {
				return a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mt, 1)
			}
			return []domain.MediaInfo{}, nil
		}
		if a.deps.MediaChain != nil {
			return a.deps.MediaChain.Search(searchCtx, kw, mt, 1)
		}
		if a.deps.Metadata != nil {
			return a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mt, 1)
		}
		return []domain.MediaInfo{}, nil
	}

	items, err := runSearch(searchKeyword, searchType)
	if errors.Is(err, metadata.ErrNoMetadataResult) {
		err = nil
	}
	// 若使用解析后片名搜空、输入并非发布名格式且解析词与原始词不同，回退原词兜底防止召回退化
	if err == nil && len(items) == 0 && !hasReleaseNameSignals(parsed) && !strings.EqualFold(searchKeyword, rawTitle) {
		fallbackType := domain.MediaTypeUnknown
		if isConcreteMediaType(explicitType) {
			fallbackType = explicitType
		}
		fbItems, fbErr := runSearch(rawTitle, fallbackType)
		if errors.Is(fbErr, metadata.ErrNoMetadataResult) {
			fbErr = nil
		}
		if fbErr == nil && len(fbItems) > 0 {
			items, err = fbItems, nil
		} else if fbErr != nil {
			err = fbErr
		}
	}

	if err != nil {
		// 指定 source 出错或不支持时必须显式返回错误，不得被其它源结果掩盖
		if normSource != "" || errors.Is(err, metadata.ErrUnsupportedSearchSource) {
			return parsed, nil, err
		}
	}

	merged := mergeMCPSearchResults(recognized, explicitType, items)
	if len(merged) > 0 {
		return parsed, merged, nil
	}
	if err != nil {
		return parsed, nil, err
	}
	return parsed, []domain.MediaInfo{}, nil
}

func isConcreteMediaType(mt domain.MediaType) bool {
	return mt == domain.MediaTypeMovie || mt == domain.MediaTypeTV
}

func isMeaningfulSearchKeyword(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

func hasReleaseNameSignals(parsed *domain.ParsedMedia) bool {
	if parsed == nil {
		return false
	}
	return parsed.ResourcePix != "" ||
		parsed.ResourceType != "" ||
		parsed.ResourceEffect != "" ||
		parsed.VideoEncode != "" ||
		parsed.AudioEncode != "" ||
		parsed.ResourceTeam != "" ||
		parsed.WebSource != "" ||
		parsed.BeginSeason != nil ||
		parsed.BeginEpisode != nil
}

func resolveMCPSearchKeyword(rawTitle string, parsed *domain.ParsedMedia, recognized *domain.MediaInfo) string {
	if parsed != nil {
		for _, cand := range []string{parsed.Title, parsed.CNName, parsed.ENName, parsed.OriginalName} {
			if s := strings.TrimSpace(cand); isMeaningfulSearchKeyword(s) {
				return s
			}
		}
	}
	if recognized != nil {
		for _, cand := range []string{recognized.Title, recognized.OriginalTitle, recognized.EnTitle} {
			if s := strings.TrimSpace(cand); isMeaningfulSearchKeyword(s) {
				return s
			}
		}
	}
	return strings.TrimSpace(rawTitle)
}

func resolveMCPSearchMediaType(explicitType domain.MediaType, parsed *domain.ParsedMedia, recognized *domain.MediaInfo) domain.MediaType {
	if isConcreteMediaType(explicitType) {
		return explicitType
	}
	if parsed != nil && isConcreteMediaType(parsed.Type) {
		return parsed.Type
	}
	if hasReleaseNameSignals(parsed) && recognized != nil && isConcreteMediaType(recognized.Type) {
		return recognized.Type
	}
	return domain.MediaTypeUnknown
}

func sameMediaSearchItem(a, b domain.MediaInfo) bool {
	if a.TMDBID > 0 && b.TMDBID > 0 {
		if a.TMDBID != b.TMDBID {
			return false
		}
		if isConcreteMediaType(a.Type) && isConcreteMediaType(b.Type) {
			return a.Type == b.Type
		}
		return true
	}
	if da, db := strings.TrimSpace(a.DoubanID), strings.TrimSpace(b.DoubanID); da != "" && db != "" {
		return da == db
	}
	if a.BangumiID > 0 && b.BangumiID > 0 {
		return a.BangumiID == b.BangumiID
	}
	if ia, ib := strings.TrimSpace(a.IMDBID), strings.TrimSpace(b.IMDBID); ia != "" && ib != "" {
		return strings.EqualFold(ia, ib)
	}
	return false
}

func mergeMCPSearchResults(recognized *domain.MediaInfo, explicitType domain.MediaType, items []domain.MediaInfo) []domain.MediaInfo {
	out := make([]domain.MediaInfo, 0, len(items)+1)
	appendUnique := func(cand domain.MediaInfo) {
		for _, existing := range out {
			if sameMediaSearchItem(existing, cand) {
				return
			}
		}
		out = append(out, cand)
	}
	if recognized != nil && recognized.TMDBID > 0 {
		typeCompatible := !isConcreteMediaType(explicitType) ||
			!isConcreteMediaType(recognized.Type) ||
			recognized.Type == explicitType
		if typeCompatible {
			appendUnique(*recognized)
		}
	}
	for _, it := range items {
		appendUnique(it)
	}
	return out
}

func (a *mcpMediaAdapter) Recognize(ctx context.Context, title, subtitle, source string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	normSource := strings.ToLower(strings.TrimSpace(source))
	if normSource != "" && !metadata.IsValidSearchSource(normSource) {
		return nil, nil, fmt.Errorf("%w: %s", metadata.ErrUnsupportedSearchSource, source)
	}
	// 指定单一元数据来源时，严格仅查该源（禁止退化为全源 TMDB 覆盖指定 source）
	if normSource != "" {
		var (
			parsed *domain.ParsedMedia
			err    error
		)
		if a.deps.Recognizer != nil {
			parsed, err = a.deps.Recognizer.Parse(ctx, title, subtitle, nil, false)
			if err != nil {
				return nil, nil, err
			}
		} else {
			parsed = &domain.ParsedMedia{OrgString: title, Title: strings.TrimSpace(title), Type: domain.MediaTypeUnknown}
		}
		if a.deps.Metadata == nil {
			return parsed, nil, nil
		}
		searchCtx := metadata.WithSearchMode(ctx)
		kw := resolveMCPSearchKeyword(title, parsed, nil)
		mtype := resolveMCPSearchMediaType(domain.MediaTypeUnknown, parsed, nil)
		items, serr := a.deps.Metadata.SearchBySource(searchCtx, normSource, kw, mtype, 1)
		if errors.Is(serr, metadata.ErrNoMetadataResult) {
			return parsed, nil, nil
		}
		if serr != nil {
			return parsed, nil, serr
		}
		rawTitle := strings.TrimSpace(title)
		if len(items) == 0 && !hasReleaseNameSignals(parsed) && rawTitle != "" && !strings.EqualFold(kw, rawTitle) {
			fbItems, fbErr := a.deps.Metadata.SearchBySource(searchCtx, normSource, rawTitle, domain.MediaTypeUnknown, 1)
			if errors.Is(fbErr, metadata.ErrNoMetadataResult) {
				return parsed, nil, nil
			}
			if fbErr != nil {
				return parsed, nil, fbErr
			}
			items = fbItems
		}
		if len(items) == 0 {
			return parsed, nil, nil
		}
		best := pickBestSourceRecognizeCandidate(items, kw, parsed)
		return parsed, &best, nil
	}

	if a.deps.MediaChain != nil {
		parsed, media, err := a.deps.MediaChain.Recognize(ctx, title, subtitle, nil, false)
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			return parsed, nil, nil
		}
		return parsed, media, err
	}
	if a.deps.Recognizer != nil {
		p, err := a.deps.Recognizer.Parse(ctx, title, subtitle, nil, false)
		return p, nil, err
	}
	return &domain.ParsedMedia{OrgString: title, Title: title, Type: domain.MediaTypeUnknown}, nil, nil
}

func pickBestSourceRecognizeCandidate(items []domain.MediaInfo, keyword string, parsed *domain.ParsedMedia) domain.MediaInfo {
	best := items[0]
	bestScore := -1
	wantYear := ""
	wantType := domain.MediaTypeUnknown
	if parsed != nil {
		wantYear = strings.TrimSpace(parsed.Year)
		wantType = parsed.Type
	}
	kwLower := strings.ToLower(strings.TrimSpace(keyword))
	for _, it := range items {
		score := 0
		if wantYear != "" && strings.TrimSpace(it.Year) == wantYear {
			score += 4
		}
		if isConcreteMediaType(wantType) && isConcreteMediaType(it.Type) && it.Type == wantType {
			score += 2
		}
		for _, candTitle := range []string{it.Title, it.OriginalTitle, it.EnTitle} {
			if t := strings.ToLower(strings.TrimSpace(candTitle)); t != "" && t == kwLower {
				score += 3
				break
			}
		}
		if score > bestScore {
			bestScore = score
			best = it
		}
	}
	return best
}

func (a *mcpMediaAdapter) resolveServerType(ctx context.Context, serverName string) string {
	sn := strings.TrimSpace(serverName)
	if sn == "" {
		return ""
	}
	if a.deps.MediaServer != nil {
		if cli, err := a.deps.MediaServer.GetClient(sn); err == nil && cli != nil {
			if tp := strings.TrimSpace(cli.Config().Type); tp != "" {
				return strings.ToLower(tp)
			}
		}
	}
	if a.deps.DB != nil {
		if raw, ok, err := a.deps.DB.GetConfig(ctx, "MediaServers"); err == nil && ok && raw != nil {
			if arr, ok := raw.([]any); ok {
				for _, it := range arr {
					m, ok := it.(map[string]any)
					if !ok {
						continue
					}
					cfgName, _ := m["name"].(string)
					if strings.EqualFold(strings.TrimSpace(cfgName), sn) {
						if tp, ok := m["type"].(string); ok && strings.TrimSpace(tp) != "" {
							return strings.ToLower(strings.TrimSpace(tp))
						}
					}
				}
			}
		}
	}
	switch strings.ToLower(sn) {
	case "emby", "jellyfin", "plex":
		return strings.ToLower(sn)
	}
	return ""
}

func parseMCPSeasonInfoJSON(raw string) map[int][]int {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "{}" {
		return nil
	}
	var m map[string][]int
	if err := json.Unmarshal([]byte(raw), &m); err != nil || len(m) == 0 {
		return nil
	}
	out := make(map[int][]int, len(m))
	for k, eps := range m {
		sNum, err := strconv.Atoi(strings.TrimSpace(k))
		if err != nil {
			continue
		}
		if len(eps) > 0 {
			cp := make([]int, len(eps))
			copy(cp, eps)
			out[sNum] = cp
		} else {
			out[sNum] = []int{}
		}
	}
	return out
}

func (a *mcpMediaAdapter) Exists(ctx context.Context, title string, tmdbID int, mtype domain.MediaType, season *int, server string) (*mcp.MediaExistResult, error) {
	if a.deps.DB == nil {
		return &mcp.MediaExistResult{Exists: false, Recognized: tmdbID > 0}, nil
	}
	normTitle := strings.TrimSpace(title)
	normServer := strings.TrimSpace(server)
	normType := domain.NormalizeMediaType(string(mtype))

	// 构造带 type/server 精确过滤的查询条件（BUG-072）
	var conds []string
	var args []any
	if tmdbID > 0 {
		conds = append(conds, `tmdbid = ?`)
		args = append(args, tmdbID)
	} else if normTitle != "" {
		conds = append(conds, `(LOWER(COALESCE(title,'')) = LOWER(?) OR LOWER(COALESCE(original_title,'')) = LOWER(?))`)
		args = append(args, normTitle, normTitle)
	} else {
		return &mcp.MediaExistResult{Exists: false, Recognized: false}, nil
	}
	switch normType {
	case domain.MediaTypeMovie:
		conds = append(conds, `item_type IN ('电影','Movie','movie')`)
	case domain.MediaTypeTV:
		conds = append(conds, `item_type IN ('电视剧','Series','TV','tv','show')`)
	}
	if normServer != "" {
		conds = append(conds, `LOWER(COALESCE(server,'')) = LOWER(?)`)
		args = append(args, normServer)
	}

	q := `SELECT COALESCE(server,''), COALESCE(item_id,''), COALESCE(item_type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE ` + strings.Join(conds, " AND ")
	rows, err := a.deps.DB.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var (
		matched       bool
		firstSrv      string
		firstItemID   string
		firstItemType string
		firstTitle    string
		firstYear     string
		firstTMDB     int
		seasons       = make(map[int][]int)
	)
	for rows.Next() {
		var srvName, itemID, itemType, rowTitle, rowYear, seasonRaw string
		var rowTMDB int
		if serr := rows.Scan(&srvName, &itemID, &itemType, &rowTitle, &rowYear, &rowTMDB, &seasonRaw); serr != nil {
			continue
		}
		if itemID == "" {
			continue
		}
		parsedSeasons := parseMCPSeasonInfoJSON(seasonRaw)
		if season != nil {
			// 若指定季号：仅匹配包含该季的记录
			if _, ok := parsedSeasons[*season]; !ok {
				continue
			}
		}
		if !matched {
			matched = true
			firstSrv = srvName
			firstItemID = itemID
			firstItemType = itemType
			firstTitle = rowTitle
			firstYear = rowYear
			firstTMDB = rowTMDB
		}
		for sNum, eps := range parsedSeasons {
			if season != nil && sNum != *season {
				continue
			}
			epSet := make(map[int]struct{}, len(seasons[sNum])+len(eps))
			for _, e := range seasons[sNum] {
				epSet[e] = struct{}{}
			}
			for _, e := range eps {
				if _, dup := epSet[e]; !dup {
					epSet[e] = struct{}{}
					seasons[sNum] = append(seasons[sNum], e)
				}
			}
			if _, ok := seasons[sNum]; !ok {
				seasons[sNum] = []int{}
			}
		}
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}

	if matched {
		resolvedType := domain.NormalizeMediaType(firstItemType)
		if resolvedType == domain.MediaTypeUnknown {
			resolvedType = normType
		}
		return &mcp.MediaExistResult{
			Exists:     true,
			Recognized: true,
			Server:     firstSrv,
			ServerType: a.resolveServerType(ctx, firstSrv),
			ItemID:     firstItemID,
			Media: &domain.MediaInfo{
				Title:  firstTitle,
				Year:   firstYear,
				Type:   resolvedType,
				TMDBID: firstTMDB,
			},
			Seasons: seasons,
		}, nil
	}

	// 未命中库内记录：若提供 tmdbID 或可通过 MediaChain 识别则标记 Recognized=true, Exists=false
	var media *domain.MediaInfo
	recognized := tmdbID > 0
	if !recognized && normTitle != "" && a.deps.MediaChain != nil {
		if _, mi, rerr := a.deps.MediaChain.Recognize(ctx, normTitle, "", nil, false); rerr == nil && mi != nil {
			recognized = true
			media = mi
		}
	}
	return &mcp.MediaExistResult{
		Exists:     false,
		Recognized: recognized,
		Media:      media,
	}, nil
}

type mcpTorrentAdapter struct{ deps Dependencies }

func (a *mcpTorrentAdapter) Search(ctx context.Context, req mcp.TorrentSearchRequest) ([]mcp.TorrentSearchItem, error) {
	if a.deps.SearchChain == nil {
		return []mcp.TorrentSearchItem{}, nil
	}
	title := strings.TrimSpace(req.Title)
	doubanID := strings.TrimSpace(req.DoubanID)
	if title == "" && req.TMDBID <= 0 && doubanID == "" && req.BangumiID <= 0 {
		return nil, errors.New("title、tmdbid、doubanid、bangumiid 至少提供一个有效搜索条件")
	}

	var kws []string
	if title != "" {
		kws = append(kws, title)
	}

	// BUG-094：透传 tmdbid/doubanid/bangumiid 并尝试通过元数据聚合成完整 MediaInfo；透传 rule_groups
	var mediaInfo *domain.MediaInfo
	if req.TMDBID > 0 || doubanID != "" || req.BangumiID > 0 {
		if a.deps.Metadata != nil {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			res, err := a.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
				TMDBID:        req.TMDBID,
				DoubanID:      doubanID,
				BangumiID:     req.BangumiID,
				MediaType:     req.Type,
				Title:         title,
				RecognizeMode: true,
			})
			cancel()
			if err == nil && res != nil && res.Media != nil {
				mediaInfo = res.Media
			}
		}
		if mediaInfo == nil {
			mediaInfo = &domain.MediaInfo{
				Title:     title,
				Type:      req.Type,
				TMDBID:    req.TMDBID,
				DoubanID:  doubanID,
				BangumiID: req.BangumiID,
			}
		} else {
			if mediaInfo.TMDBID == 0 && req.TMDBID > 0 {
				mediaInfo.TMDBID = req.TMDBID
			}
			if mediaInfo.DoubanID == "" && doubanID != "" {
				mediaInfo.DoubanID = doubanID
			}
			if mediaInfo.BangumiID == 0 && req.BangumiID > 0 {
				mediaInfo.BangumiID = req.BangumiID
			}
		}
	}

	// 严格防护：若最终没有任何可用关键词（且元数据也未解析出片名/原名/IMDBID），严禁退化为空关键词全站泛搜
	hasSearchKey := len(kws) > 0
	if !hasSearchKey && mediaInfo != nil {
		if strings.TrimSpace(mediaInfo.Title) != "" ||
			strings.TrimSpace(mediaInfo.OriginalTitle) != "" ||
			strings.TrimSpace(mediaInfo.EnTitle) != "" ||
			strings.TrimSpace(mediaInfo.IMDBID) != "" {
			hasSearchKey = true
		}
	}
	if !hasSearchKey {
		return nil, errors.New("无法根据提供的媒体 ID 解析有效搜索关键词，已拒绝空关键词全站泛搜")
	}

	params := chain.SearchChainParams{
		Keywords:  kws,
		Media:     mediaInfo,
		MediaType: req.Type,
		Season:    req.Season,
		SiteIDs:   req.Sites,
	}
	if len(req.RuleGroups) > 0 {
		params.FilterProfileNames = append([]string(nil), req.RuleGroups...)
		params.FilterProfileName = req.RuleGroups[0]
	}

	items, err := a.deps.SearchChain.SearchStream(ctx, params, nil)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.TorrentSearchItem, 0, len(items))
	for _, it := range items {
		out = append(out, mcp.TorrentSearchItem{
			Torrent: it.Torrent,
			Meta:    it.Parsed,
		})
	}
	return out, nil
}

type mcpSubscribeAdapter struct{ deps Dependencies }

func (a *mcpSubscribeAdapter) pathGuardOptions() domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	if a.deps.Config != nil && a.deps.Config.Bootstrap != nil {
		if cd := strings.TrimSpace(a.deps.Config.Bootstrap.ConfigDir); cd != "" {
			opts.ProtectedDirs = append(opts.ProtectedDirs, cd)
		}
		if dbp := strings.TrimSpace(a.deps.Config.Bootstrap.DBSQLitePath); dbp != "" {
			opts.ProtectedFiles = append(opts.ProtectedFiles, dbp, dbp+"-wal", dbp+"-shm")
		}
	}
	return opts
}

func (a *mcpSubscribeAdapter) validateSavePath(raw string) (string, error) {
	sp := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(sp), "local:") {
		sp = strings.TrimSpace(sp[len("local:"):])
	}
	if sp == "" {
		return "", nil
	}
	opts := a.pathGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(sp, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("无效或不安全的保存路径 save_path: %s", msg)
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", errors.New("禁止将敏感系统或配置目录设为订阅保存路径")
	}
	return clean, nil
}

func mcpArgInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) && !math.IsNaN(x) {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func mcpArgInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) && !math.IsNaN(x) {
			return int64(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func mcpArgBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	case json.Number:
		n, err := x.Int64()
		return n != 0, err == nil
	case float64:
		return x != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off", "":
			return false, true
		}
	}
	return false, false
}

func mcpArgStringSlice(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	case []any:
		out := make([]string, 0, len(arr))
		for _, it := range arr {
			s, ok := it.(string)
			if !ok {
				return nil, errors.New("期望字符串数组")
			}
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	default:
		return nil, errors.New("期望字符串数组")
	}
}

func mcpArgInt64Slice(v any) ([]int64, error) {
	if v == nil {
		return nil, nil
	}
	switch arr := v.(type) {
	case []int64:
		out := make([]int64, 0, len(arr))
		for _, n := range arr {
			if n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, n)
		}
		return out, nil
	case []int:
		out := make([]int64, 0, len(arr))
		for _, n := range arr {
			if n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, int64(n))
		}
		return out, nil
	case []any:
		out := make([]int64, 0, len(arr))
		for _, it := range arr {
			n, ok := mcpArgInt(it)
			if !ok || n <= 0 {
				return nil, errors.New("站点 ID 必须为正整数")
			}
			out = append(out, int64(n))
		}
		return out, nil
	default:
		return nil, errors.New("期望正整数数组")
	}
}

func (a *mcpSubscribeAdapter) List(ctx context.Context, state string) ([]mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return []mcp.SubscribeRecord{}, nil
	}
	var (
		list []*chain.SubscribeRecord
		err  error
	)
	if lister, ok := any(a.deps.SubscribeRepo).(allSubscribeLister); ok {
		list, err = lister.ListAllSubscribes(ctx)
	} else {
		list, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]mcp.SubscribeRecord, 0, len(list))
	for _, s := range list {
		if s == nil {
			continue
		}
		if state != "" && s.State != state {
			continue
		}
		out = append(out, toMCPSubscribe(s))
	}
	return out, nil
}

func (a *mcpSubscribeAdapter) Get(ctx context.Context, id int64) (*mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return nil, nil
	}
	s, err := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if err != nil || s == nil {
		return nil, err
	}
	r := toMCPSubscribe(s)
	return &r, nil
}

func (a *mcpSubscribeAdapter) Add(ctx context.Context, username string, args map[string]any) (int64, string, error) {
	if a.deps.SubscribeChain == nil {
		return 0, "订阅链未初始化", errors.New("订阅链未初始化")
	}
	name, _ := args["title"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		alt, _ := args["name"].(string)
		name = strings.TrimSpace(alt)
	}
	if name == "" {
		return 0, "订阅名称不能为空", errors.New("订阅名称不能为空")
	}

	rawType, _ := args["type"].(string)
	normType := domain.NormalizeMediaType(rawType)
	if normType == domain.MediaTypeUnknown {
		return 0, "媒体类型无效，仅支持 电影 或 电视剧", errors.New("媒体类型无效，仅支持 电影 或 电视剧")
	}

	var year string
	if rawY, ok := args["year"]; ok && rawY != nil {
		switch y := rawY.(type) {
		case string:
			year = strings.TrimSpace(y)
		default:
			if n, ok := mcpArgInt(rawY); ok && n > 0 {
				year = strconv.Itoa(n)
			}
		}
	}

	rec := &chain.SubscribeRecord{
		Name:     name,
		Year:     year,
		Type:     normType,
		Username: username,
		State:    chain.SubscribeStateNew,
	}

	if rawTMDB, exists := args["tmdbid"]; exists && rawTMDB != nil {
		n, ok := mcpArgInt(rawTMDB)
		if !ok || n < 0 {
			return 0, "tmdbid 必须为非负整数", errors.New("tmdbid 必须为非负整数")
		}
		rec.TMDBID = n
	}
	if rawDouban, exists := args["doubanid"]; exists && rawDouban != nil {
		switch d := rawDouban.(type) {
		case string:
			rec.DoubanID = strings.TrimSpace(d)
		default:
			if n, ok := mcpArgInt(rawDouban); ok && n > 0 {
				rec.DoubanID = strconv.Itoa(n)
			}
		}
	}
	if rawBgm, exists := args["bangumiid"]; exists && rawBgm != nil {
		n, ok := mcpArgInt(rawBgm)
		if !ok || n < 0 {
			return 0, "bangumiid 必须为非负整数", errors.New("bangumiid 必须为非负整数")
		}
		rec.BangumiID = n
	}
	if rawIMDB, ok := args["imdbid"].(string); ok {
		rec.IMDBID = strings.TrimSpace(rawIMDB)
	}
	// 兼容 media_source + media_id 组合映射
	mediaSource, _ := args["media_source"].(string)
	mediaID, _ := args["media_id"].(string)
	mediaSource = strings.ToLower(strings.TrimSpace(mediaSource))
	mediaID = strings.TrimSpace(mediaID)
	if mediaID != "" {
		switch mediaSource {
		case "themoviedb", "tmdb":
			if rec.TMDBID == 0 {
				if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
					rec.TMDBID = n
				}
			}
		case "douban":
			if rec.DoubanID == "" {
				rec.DoubanID = mediaID
			}
		case "bangumi":
			if rec.BangumiID == 0 {
				if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
					rec.BangumiID = n
				}
			}
		}
	}

	if rawSeason, exists := args["season"]; exists && rawSeason != nil {
		n, ok := mcpArgInt(rawSeason)
		if !ok || n < 0 {
			return 0, "season 必须为非负整数", errors.New("season 必须为非负整数")
		}
		rec.Season = n
		if n == 0 && normType == domain.MediaTypeTV {
			rec.Note = map[string]any{"explicit_season_zero": true}
		}
	}
	if rawTotal, exists := args["total_episode"]; exists && rawTotal != nil {
		n, ok := mcpArgInt(rawTotal)
		if !ok || n < 0 {
			return 0, "total_episode 必须为非负整数", errors.New("total_episode 必须为非负整数")
		}
		rec.TotalEpisode = n
	}
	if rawStart, exists := args["start_episode"]; exists && rawStart != nil {
		n, ok := mcpArgInt(rawStart)
		if !ok || n < 0 {
			return 0, "start_episode 必须为非负整数", errors.New("start_episode 必须为非负整数")
		}
		rec.StartEpisode = n
	}

	if v, ok := args["quality"].(string); ok {
		rec.Quality = strings.TrimSpace(v)
	}
	if v, ok := args["resolution"].(string); ok {
		rec.Resolution = strings.TrimSpace(v)
	}
	if v, ok := args["effect"].(string); ok {
		rec.Effect = strings.TrimSpace(v)
	}
	if v, ok := args["include"].(string); ok {
		rec.Include = v
	}
	if v, ok := args["exclude"].(string); ok {
		rec.Exclude = v
	}
	if rawFG, exists := args["filter_groups"]; exists && rawFG != nil {
		fg, err := mcpArgStringSlice(rawFG)
		if err != nil {
			return 0, "filter_groups 格式无效: " + err.Error(), err
		}
		rec.FilterGroups = fg
	}
	if rawSites, exists := args["sites"]; exists && rawSites != nil {
		sites, err := mcpArgInt64Slice(rawSites)
		if err != nil {
			return 0, "sites 格式无效: " + err.Error(), err
		}
		rec.Sites = sites
	}
	if v, ok := args["downloader"].(string); ok {
		rec.Downloader = strings.TrimSpace(v)
	}
	if rawSP, exists := args["save_path"]; exists && rawSP != nil {
		spStr, ok := rawSP.(string)
		if !ok {
			return 0, "save_path 必须为字符串", errors.New("save_path 必须为字符串")
		}
		cleanSP, err := a.validateSavePath(spStr)
		if err != nil {
			return 0, err.Error(), err
		}
		rec.SavePath = cleanSP
	}
	if rawBV, exists := args["best_version"]; exists && rawBV != nil {
		b, ok := mcpArgBool(rawBV)
		if !ok {
			return 0, "best_version 必须为布尔值或 0/1", errors.New("best_version 必须为布尔值或 0/1")
		}
		rec.BestVersion = b
	}
	if rawBVF, exists := args["best_version_full"]; exists && rawBVF != nil {
		b, ok := mcpArgBool(rawBVF)
		if !ok {
			return 0, "best_version_full 必须为布尔值或 0/1", errors.New("best_version_full 必须为布尔值或 0/1")
		}
		rec.BestVersionFull = b
	}
	if rawBVT, exists := args["best_version_timeout_days"]; exists && rawBVT != nil {
		n, ok := mcpArgInt(rawBVT)
		if !ok || n < 0 {
			return 0, "best_version_timeout_days 必须为非负整数", errors.New("best_version_timeout_days 必须为非负整数")
		}
		rec.BestVersionTimeoutDays = &n
	}
	if rawIV, exists := args["include_variants"]; exists && rawIV != nil {
		b, ok := mcpArgBool(rawIV)
		if !ok {
			return 0, "include_variants 必须为布尔值或 0/1", errors.New("include_variants 必须为布尔值或 0/1")
		}
		rec.IncludeVariants = b
	}
	if rawIVT, exists := args["include_variant_types"]; exists && rawIVT != nil {
		ivt, err := mcpArgStringSlice(rawIVT)
		if err != nil {
			return 0, "include_variant_types 格式无效: " + err.Error(), err
		}
		rec.IncludeVariantTypes = ivt
	}
	if rawSIMDB, exists := args["search_imdbid"]; exists && rawSIMDB != nil {
		b, ok := mcpArgBool(rawSIMDB)
		if !ok {
			return 0, "search_imdbid 必须为布尔值或 0/1", errors.New("search_imdbid 必须为布尔值或 0/1")
		}
		rec.SearchIMDBID = b
	}
	if rawSN, exists := args["skip_notify"]; exists && rawSN != nil {
		b, ok := mcpArgBool(rawSN)
		if !ok {
			return 0, "skip_notify 必须为布尔值或 0/1", errors.New("skip_notify 必须为布尔值或 0/1")
		}
		rec.SkipNotify = b
	}
	if v, ok := args["custom_words"].(string); ok {
		rec.CustomWords = v
	}
	if v, ok := args["keyword"].(string); ok {
		rec.Keyword = strings.TrimSpace(v)
	}
	if v, ok := args["media_category"].(string); ok {
		rec.MediaCategory = strings.TrimSpace(v)
	}
	if rawEG, exists := args["episode_group"]; exists && rawEG != nil {
		eg, ok := rawEG.(string)
		if !ok {
			return 0, "episode_group 必须为字符串", errors.New("episode_group 必须为字符串")
		}
		egTrim := strings.TrimSpace(eg)
		rec.EpisodeGroup = &egTrim
	}

	isSuper := false
	if mp, ok := mcp.PrincipalFromContext(ctx); ok && mp != nil {
		isSuper = mp.IsAdmin
	} else if ap, ok := PrincipalFromContext(ctx); ok && ap != nil {
		isSuper = ap.IsAdmin()
	}

	id, err := a.deps.SubscribeChain.AddSubscribe(ctx, rec, isSuper, true)
	if err != nil {
		return 0, err.Error(), err
	}
	return id, "添加订阅成功", nil
}

func (a *mcpSubscribeAdapter) Update(ctx context.Context, id int64, safePatch map[string]any) (*mcp.SubscribeRecord, error) {
	if a.deps.SubscribeRepo == nil {
		return nil, errors.New("订阅仓储未初始化")
	}
	if a.deps.SubscribeChain != nil {
		unlock, lerr := a.deps.SubscribeChain.AcquireSubscribeLock(ctx, id)
		if lerr != nil {
			return nil, fmt.Errorf("获取订阅锁失败: %w", lerr)
		}
		defer unlock()
	}
	s, err := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("订阅不存在")
	}

	prevState := s.State
	for k, val := range safePatch {
		switch k {
		case "state":
			st, ok := val.(string)
			st = strings.ToUpper(strings.TrimSpace(st))
			if !ok || (st != "N" && st != "R" && st != "P" && st != "S" && st != "H") {
				return nil, errors.New("state 仅支持 N/R/P/S/H")
			}
			s.State = st
		case "keyword":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("keyword 必须为字符串")
			}
			s.Keyword = strings.TrimSpace(v)
		case "save_path":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("save_path 必须为字符串")
			}
			cleanSP, err := a.validateSavePath(v)
			if err != nil {
				return nil, err
			}
			s.SavePath = cleanSP
		case "best_version":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("best_version 必须为布尔值或 0/1")
			}
			s.BestVersion = b
		case "best_version_full":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("best_version_full 必须为布尔值或 0/1")
			}
			s.BestVersionFull = b
		case "best_version_timeout_days":
			if val == nil {
				s.BestVersionTimeoutDays = nil
			} else {
				n, ok := mcpArgInt(val)
				if !ok || n < 0 {
					return nil, errors.New("best_version_timeout_days 必须为非负整数或 null")
				}
				s.BestVersionTimeoutDays = &n
			}
		case "include_variants":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("include_variants 必须为布尔值或 0/1")
			}
			s.IncludeVariants = b
		case "include_variant_types":
			ivt, err := mcpArgStringSlice(val)
			if err != nil {
				return nil, fmt.Errorf("include_variant_types 格式无效: %w", err)
			}
			s.IncludeVariantTypes = ivt
		case "search_imdbid":
			b, ok := mcpArgBool(val)
			if !ok {
				return nil, errors.New("search_imdbid 必须为布尔值或 0/1")
			}
			s.SearchIMDBID = b
		case "quality":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("quality 必须为字符串")
			}
			s.Quality = strings.TrimSpace(v)
		case "resolution":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("resolution 必须为字符串")
			}
			s.Resolution = strings.TrimSpace(v)
		case "effect":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("effect 必须为字符串")
			}
			s.Effect = strings.TrimSpace(v)
		case "include":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("include 必须为字符串")
			}
			s.Include = v
		case "exclude":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("exclude 必须为字符串")
			}
			s.Exclude = v
		case "filter_groups":
			fg, err := mcpArgStringSlice(val)
			if err != nil {
				return nil, fmt.Errorf("filter_groups 格式无效: %w", err)
			}
			s.FilterGroups = fg
		case "sites":
			sites, err := mcpArgInt64Slice(val)
			if err != nil {
				return nil, fmt.Errorf("sites 格式无效: %w", err)
			}
			s.Sites = sites
		case "downloader":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("downloader 必须为字符串")
			}
			s.Downloader = strings.TrimSpace(v)
		case "total_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("total_episode 必须为非负整数")
			}
			s.TotalEpisode = n
		case "start_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("start_episode 必须为非负整数")
			}
			s.StartEpisode = n
		case "lack_episode":
			n, ok := mcpArgInt(val)
			if !ok || n < 0 {
				return nil, errors.New("lack_episode 必须为非负整数")
			}
			s.LackEpisode = n
		case "custom_words":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("custom_words 必须为字符串")
			}
			s.CustomWords = v
		case "media_category":
			v, ok := val.(string)
			if !ok {
				return nil, errors.New("media_category 必须为字符串")
			}
			s.MediaCategory = strings.TrimSpace(v)
		case "episode_group":
			if val == nil {
				s.EpisodeGroup = nil
			} else {
				v, ok := val.(string)
				if !ok {
					return nil, errors.New("episode_group 必须为字符串")
				}
				egTrim := strings.TrimSpace(v)
				s.EpisodeGroup = &egTrim
			}
		}
	}

	chain.SyncBestVersionTimerOnStateChange(s, prevState, s.State, time.Now().UTC())
	if err := a.deps.SubscribeRepo.SaveSubscribe(ctx, s); err != nil {
		return nil, err
	}
	// 保存后重新从数据库查询最新持久化记录，确保返回视图与 GET /api/v1/subscribe/{id} 100% 一致
	fresh, ferr := a.deps.SubscribeRepo.GetSubscribe(ctx, id)
	if ferr == nil && fresh != nil {
		r := toMCPSubscribe(fresh)
		return &r, nil
	}
	r := toMCPSubscribe(s)
	return &r, nil
}

func (a *mcpSubscribeAdapter) Delete(ctx context.Context, id int64) error {
	if a.deps.SubscribeChain != nil {
		unlock, lerr := a.deps.SubscribeChain.AcquireSubscribeLock(ctx, id)
		if lerr != nil {
			return fmt.Errorf("获取订阅锁失败: %w", lerr)
		}
		defer unlock()
	}
	err := a.deps.DB.DeleteSubscribeByID(ctx, id)
	if err == nil {
		if a.deps.SubscribeRepo != nil {
			a.deps.SubscribeRepo.InvalidateCompactDecisionCache(id)
		}
		if a.deps.SubscribeChain != nil {
			a.deps.SubscribeChain.ReleaseLeasesBySubscribeID(id)
			a.deps.SubscribeChain.InvalidateRSSSeenForSubscribe(id)
		}
	}
	return err
}

func (a *mcpSubscribeAdapter) TriggerSearch(ctx context.Context, id *int64, forceSearch bool) error {
	if a.deps.SubscribeChain == nil {
		return errors.New("订阅搜索链未初始化，无法触发搜索")
	}
	trigger := "schedule"
	if forceSearch {
		trigger = "manual"
	}
	if id != nil {
		// 指定单个订阅搜索时，手动触发始终允许搜索（forceSearch 显式透传）
		singleTrigger := "manual"
		_, err := a.deps.SubscribeChain.ExecuteSubscribeSearch(ctx, *id, singleTrigger, nil)
		return err
	}
	// BUG-074：无 id 时执行真实全量订阅后台搜索并透传 force_search，未配置仓储或查无待搜订阅时拒绝返回空操作假成功
	if a.deps.SubscribeRepo == nil {
		return errors.New("订阅仓储未初始化，无法触发全量订阅搜索")
	}
	var (
		subs []*chain.SubscribeRecord
		err  error
	)
	if forceSearch {
		if lister, ok := any(a.deps.SubscribeRepo).(allSubscribeLister); ok {
			subs, err = lister.ListAllSubscribes(ctx)
		} else {
			subs, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
		}
	} else {
		subs, err = a.deps.SubscribeRepo.ListActiveSubscribes(ctx)
	}
	if err != nil {
		return fmt.Errorf("查询待搜索订阅列表失败: %w", err)
	}
	targetIDs := make([]int64, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.ID <= 0 {
			continue
		}
		st := strings.ToUpper(strings.TrimSpace(sub.State))
		if !forceSearch && (st == "P" || st == "S" || st == "H") {
			continue
		}
		targetIDs = append(targetIDs, sub.ID)
	}
	if len(targetIDs) == 0 {
		return errors.New("当前没有可触发搜索的订阅")
	}
	subChain := a.deps.SubscribeChain
	go func(ids []int64, trig string) {
		bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		for _, sid := range ids {
			if bgCtx.Err() != nil {
				return
			}
			_, _ = subChain.ExecuteSubscribeSearch(bgCtx, sid, trig, nil)
		}
	}(targetIDs, trigger)
	return nil
}

func toMCPSubscribe(s *chain.SubscribeRecord) mcp.SubscribeRecord {
	se := s.Season
	bv := 0
	if s.BestVersion {
		bv = 1
	}
	bvf := 0
	if s.BestVersionFull {
		bvf = 1
	}
	iv := 0
	if s.IncludeVariants {
		iv = 1
	}
	skipLib := 0
	if s.SkipLibraryCheck {
		skipLib = 1
	}
	simdb := 0
	if s.SearchIMDBID {
		simdb = 1
	}
	var eg string
	if s.EpisodeGroup != nil {
		eg = *s.EpisodeGroup
	}
	mediaSource, mediaID := resolveSubscribeMediaIdentity(s)
	filterVal := strings.TrimSpace(s.Filter)
	if filterVal == "" && len(s.FilterGroups) == 1 {
		filterVal = strings.TrimSpace(s.FilterGroups[0])
	}
	return mcp.SubscribeRecord{
		ID:                     s.ID,
		Name:                   s.Name,
		Year:                   s.Year,
		Type:                   string(s.Type),
		Season:                 &se,
		TMDBID:                 s.TMDBID,
		DoubanID:               s.DoubanID,
		BangumiID:              s.BangumiID,
		IMDBID:                 s.IMDBID,
		MediaSource:            mediaSource,
		MediaID:                mediaID,
		SearchIMDBID:           simdb,
		Username:               s.Username,
		State:                  s.State,
		TotalEpisode:           s.TotalEpisode,
		StartEpisode:           s.StartEpisode,
		LackEpisode:            s.LackEpisode,
		BestVersion:            bv,
		BestVersionFull:        bvf,
		BestVersionTimeoutDays: chain.CloneIntPtr(s.BestVersionTimeoutDays),
		UpgradeMinDelta:        s.UpgradeMinDelta,
		SkipLibraryCheck:       skipLib,
		IncludeVariants:        iv,
		IncludeVariantTypes:    s.IncludeVariantTypes,
		VersionMode:            s.VersionMode,
		Quality:                s.Quality,
		Resolution:             s.Resolution,
		Effect:                 s.Effect,
		Include:                s.Include,
		Exclude:                s.Exclude,
		Filter:                 filterVal,
		FilterGroups:           s.FilterGroups,
		Sites:                  s.Sites,
		SavePath:               s.SavePath,
		TargetStorage:          s.TargetStorage,
		Downloader:             s.Downloader,
		ReleaseGroup:           s.ReleaseGroup,
		EpisodeOffset:          s.EpisodeOffset,
		Poster:                 s.Poster,
		CustomWords:            s.CustomWords,
		Keyword:                s.Keyword,
		EpisodeGroup:           eg,
		MediaCategory:          s.MediaCategory,
		LastUpdate:             s.LastUpdate,
	}
}

func resolveSubscribeMediaIdentity(s *chain.SubscribeRecord) (string, string) {
	if s == nil {
		return "", ""
	}
	switch {
	case s.TMDBID > 0:
		return "themoviedb", strconv.Itoa(s.TMDBID)
	case strings.TrimSpace(s.DoubanID) != "":
		return "douban", strings.TrimSpace(s.DoubanID)
	case s.BangumiID > 0:
		return "bangumi", strconv.Itoa(s.BangumiID)
	default:
		return strings.TrimSpace(s.MediaSource), strings.TrimSpace(s.MediaID)
	}
}

type mcpDownloadAdapter struct {
	deps     Dependencies
	httpPool *sharedProxyTransportPool
}

func (a *mcpDownloadAdapter) List(ctx context.Context, dlName string) ([]mcp.DownloadItem, error) {
	if a.deps.Downloader == nil {
		return []mcp.DownloadItem{}, nil
	}
	names := a.deps.Downloader.ListNames()
	if dlName != "" {
		names = []string{dlName}
	}
	out := make([]mcp.DownloadItem, 0)
	for _, n := range names {
		items, err := a.deps.Downloader.ListTorrents(ctx, n, downloader.ListFilter{
			Tags: a.deps.Downloader.RequiredTags(),
		})
		if err != nil {
			continue
		}
		for _, t := range items {
			out = append(out, mcp.DownloadItem{
				Hash: t.Hash, Name: t.Name, Title: t.Name, State: t.State, Progress: t.Progress,
				Size: t.Size, Downloader: n, SavePath: t.SavePath,
			})
		}
	}
	return out, nil
}

// findTorrentInDriver 委托 L2 downloader.FindTorrentInDriver 按 BEP-52 Hybrid/v2 兼容口径定位真实种子与主索引 Hash。
func findTorrentInDriver(ctx context.Context, drv downloader.Downloader, rawHash string) (downloader.TorrentItem, string, bool, error) {
	return downloader.FindTorrentInDriver(ctx, drv, rawHash)
}

// releaseSubscribeLeasesForTorrent 释放入参 hash、真实索引 targetHash 及 Hybrid v1/v2 关联 hash 上的全部订阅在途租约。
func releaseSubscribeLeasesForTorrent(subChain *chain.SubscribeChain, inputHash, targetHash string, item downloader.TorrentItem) {
	if subChain == nil {
		return
	}
	rawList := []string{inputHash, targetHash, item.Hash, item.InfoHashV1, item.InfoHashV2}
	if v2 := downloader.NormalizeHash(item.InfoHashV2); len(v2) == 64 {
		rawList = append(rawList, v2[:40])
	}
	if in := downloader.NormalizeHash(inputHash); len(in) == 64 {
		rawList = append(rawList, in[:40])
	}
	seen := make(map[string]struct{}, len(rawList))
	for _, raw := range rawList {
		nh := downloader.NormalizeHash(raw)
		if nh == "" {
			continue
		}
		if _, dup := seen[nh]; dup {
			continue
		}
		seen[nh] = struct{}{}
		subChain.ReleaseLeasesByHash(nh)
	}
}

func (a *mcpDownloadAdapter) Control(ctx context.Context, hash, action, dlName string) (bool, error) {
	if a.deps.Downloader == nil {
		return false, errors.New("下载器未初始化")
	}
	normHash := downloader.NormalizeHash(hash)
	if len(downloader.TorrentHashCandidates(normHash)) == 0 {
		return false, errors.New("非法的下载任务 hash")
	}
	normAction := strings.ToLower(strings.TrimSpace(action))
	switch normAction {
	case "start", "resume", "stop", "pause", "delete", "remove":
	default:
		return false, fmt.Errorf("不支持的下载控制操作: %s", strings.TrimSpace(action))
	}

	targetDL := strings.TrimSpace(dlName)
	names := a.deps.Downloader.ListNames()
	if targetDL != "" {
		if _, err := a.deps.Downloader.Get(targetDL); err != nil {
			return false, fmt.Errorf("下载器实例不存在: %s", targetDL)
		}
		names = []string{targetDL}
	}

	availableDrivers := 0
	foundHash := false
	var lastOpErr error
	for _, n := range names {
		drv, err := a.deps.Downloader.Get(n)
		if err != nil || drv == nil {
			continue
		}
		availableDrivers++
		matchedItem, targetHash, found, lerr := findTorrentInDriver(ctx, drv, normHash)
		if lerr != nil {
			lastOpErr = lerr
			continue
		}
		if !found {
			continue
		}
		foundHash = true
		switch normAction {
		case "start", "resume":
			err = drv.StartTorrents(ctx, []string{targetHash})
		case "stop", "pause":
			err = drv.StopTorrents(ctx, []string{targetHash})
		case "delete", "remove":
			_, err = drv.RemoveTorrents(ctx, []string{targetHash}, false)
			if err == nil {
				releaseSubscribeLeasesForTorrent(a.deps.SubscribeChain, normHash, targetHash, matchedItem)
			}
		}
		if err == nil {
			return true, nil
		}
		lastOpErr = err
	}
	if !foundHash {
		if availableDrivers == 0 && lastOpErr == nil {
			return false, errors.New("没有可用的下载器实例")
		}
		if lastOpErr == nil {
			return false, fmt.Errorf("下载任务不存在: %s", normHash)
		}
		return false, lastOpErr
	}
	if lastOpErr != nil {
		return false, lastOpErr
	}
	return false, errors.New("操作下载任务失败")
}

func decodeMCPTorrentContent(raw string) ([]byte, error) {
	cleaned := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, raw)
	if cleaned == "" {
		return nil, errors.New("torrent_content 不能为空")
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(cleaned); err == nil && len(b) > 0 {
			return b, nil
		}
	}
	return nil, errors.New("torrent_content 不是有效的 Base64 编码")
}

func (a *mcpDownloadAdapter) Add(ctx context.Context, username string, args map[string]any) (bool, string, any, error) {
	if a.deps.Downloader == nil {
		return false, "下载器未初始化", nil, errors.New("下载器未初始化")
	}
	enclosureRaw, _ := args["enclosure"].(string)
	enclosure := strings.TrimSpace(enclosureRaw)
	torrentContentRaw, _ := args["torrent_content"].(string)
	torrentContent := strings.TrimSpace(torrentContentRaw)
	// BUG-075：禁止空 URL 与空种子任务，必须至少提供有效 enclosure 或 torrent_content
	if enclosure == "" && torrentContent == "" {
		return false, "enclosure 与 torrent_content 不能同时为空", nil, errors.New("enclosure 与 torrent_content 不能同时为空")
	}
	dlNameHint, _ := args["downloader"].(string)
	rawSavePath, _ := args["save_path"].(string)
	title, _ := args["title"].(string)
	description, _ := args["description"].(string)
	category, _ := args["category"].(string)
	pageURL, _ := args["page_url"].(string)
	siteNameHint, _ := args["site_name"].(string)
	mediaSource, _ := args["media_source"].(string)
	mediaID, _ := args["media_id"].(string)
	tmdbID, _ := mcpArgInt(args["tmdbid"])
	if tmdbID <= 0 {
		tmdbID, _ = mcpArgInt(args["tmdb_id"])
	}
	doubanIDArg, _ := args["doubanid"].(string)
	if strings.TrimSpace(doubanIDArg) == "" {
		doubanIDArg, _ = args["douban_id"].(string)
	}
	bangumiIDArg, _ := mcpArgInt(args["bangumiid"])
	if bangumiIDArg <= 0 {
		bangumiIDArg, _ = mcpArgInt(args["bangumi_id"])
	}
	anilistIDArg, _ := mcpArgInt(args["anilistid"])
	if anilistIDArg <= 0 {
		anilistIDArg, _ = mcpArgInt(args["anilist_id"])
	}
	imdbIDArg, _ := args["imdbid"].(string)
	if strings.TrimSpace(imdbIDArg) == "" {
		imdbIDArg, _ = args["imdb_id"].(string)
	}
	subscribeID, _ := mcpArgInt64(args["subscribe_id"])
	if subscribeID <= 0 {
		subscribeID, _ = mcpArgInt64(args["sub_id"])
	}
	if subscribeID < 0 {
		subscribeID = 0
	}

	// 1. 站点参数优先读取 Schema 声明的 site，向后兼容历史调用方传入的 site_id
	siteIDRaw := args["site"]
	if siteIDRaw == nil {
		siteIDRaw = args["site_id"]
	}
	siteRow := matchSiteForDownloadWithDB(ctx, a.deps.DB, enclosure, pageURL, siteIDRaw, siteNameHint)

	// 2. 复用 ResolveTargetStrict：显式指定 > 站点绑定下载器 > 公开 BT 站 bt_default (+bt_save_path) > 系统默认 > 首个可用
	siteDownloader := ""
	sitePublic := false
	if siteRow != nil {
		siteDownloader = strings.TrimSpace(siteRow.Downloader)
		sitePublic = siteRow.Public != 0
	}
	explicitDL := strings.TrimSpace(dlNameHint)
	dlName, btSavePath, resolveErr := a.deps.Downloader.ResolveTargetStrict(explicitDL, siteDownloader, sitePublic)
	if resolveErr != nil {
		if explicitDL != "" {
			msg := fmt.Sprintf("指定的下载器不存在: %s", explicitDL)
			return false, msg, nil, errors.New(msg)
		}
		return false, "未找到可用下载器", nil, errors.New("未找到可用下载器")
	}
	drv, err := a.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		return false, "未找到可用下载器", nil, errors.New("未找到可用下载器")
	}

	// 3. 轻量识别媒体上下文（供自动分配下载目录、downloadhistory 落库与 EventDownloadAdded 通知使用）
	rawTitle := strings.TrimSpace(title)
	var (
		mediaTitle        string
		hasRealMediaTitle bool
		mediaYear         string
		mediaType         = "未知"
		mediaCat          string
		seasons           string
		episodes          string
		posterURL         string
		backdropURL       string
		resTerm           string
		resEffect         string
		webSource         string
		genreIDs          []int
		doubanID          = strings.TrimSpace(doubanIDArg)
		bangumiID         = bangumiIDArg
		anilistID         = anilistIDArg
		imdbID            = strings.TrimSpace(imdbIDArg)
		parsedTorrent     *domain.ParsedMedia
	)
	if a.deps.Recognizer != nil && rawTitle != "" {
		if pm, perr := a.deps.Recognizer.Parse(ctx, rawTitle, description, nil, false); perr == nil && pm != nil {
			parsedTorrent = pm
			if pm.Type != "" && pm.Type != domain.MediaTypeUnknown {
				mediaType = string(pm.Type)
			}
			if pm.Year != "" {
				mediaYear = pm.Year
			}
			resTerm = domain.FormatResourceTerm(pm)
			resEffect = strings.TrimSpace(pm.ResourceEffect)
			webSource = strings.TrimSpace(pm.WebSource)
			if domain.NormalizeMediaType(mediaType) == domain.MediaTypeTV {
				pS, pE := formatParsedSeasonEpisodes(pm)
				seasons = pS
				episodes = pE
			}
		}
	}
	lookupSource, lookupID := resolveDownloadMediaLookup(mediaSource, mediaID, tmdbID, doubanID, bangumiID, anilistID, imdbID)
	if lookupSource != "" && lookupID != "" {
		var med *domain.MediaInfo
		if a.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			med, _ = a.deps.MediaChain.GetDetail(qCtx, lookupSource, lookupID, domain.NormalizeMediaType(mediaType))
			cancel()
		} else if a.deps.Metadata != nil {
			if q, ok := buildDownloadMetadataScrapeQuery(lookupSource, lookupID, domain.NormalizeMediaType(mediaType)); ok {
				qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if mRes, merr := a.deps.Metadata.Scrape(qCtx, q); merr == nil && mRes != nil {
					med = mRes.Media
				}
				cancel()
			}
		}
		if med != nil {
			if strings.TrimSpace(med.Title) != "" {
				mediaTitle = strings.TrimSpace(med.Title)
				hasRealMediaTitle = true
			}
			if strings.TrimSpace(med.Year) != "" {
				mediaYear = strings.TrimSpace(med.Year)
			}
			if med.Type != "" && med.Type != domain.MediaTypeUnknown {
				mediaType = string(med.Type)
			}
			if strings.TrimSpace(med.Category) != "" {
				mediaCat = strings.TrimSpace(med.Category)
			} else if a.deps.CategoryMatcher != nil {
				mediaCat = strings.TrimSpace(a.deps.CategoryMatcher.MatchMediaInfo(med))
			}
			if med.TMDBID > 0 {
				tmdbID = med.TMDBID
			}
			if med.GenreIDs != nil {
				genreIDs = cloneIntSlicePreserveEmptyAPI(med.GenreIDs)
			}
			if strings.TrimSpace(med.DoubanID) != "" {
				doubanID = strings.TrimSpace(med.DoubanID)
			}
			if med.BangumiID > 0 {
				bangumiID = med.BangumiID
			}
			if strings.TrimSpace(med.IMDBID) != "" {
				imdbID = strings.TrimSpace(med.IMDBID)
			}
			posterURL = strings.TrimSpace(med.PosterPath)
			backdropURL = strings.TrimSpace(med.BackdropPath)
			if backdropURL == "" {
				backdropURL = posterURL
			}
			if parsedTorrent != nil && domain.NormalizeMediaType(mediaType) == domain.MediaTypeTV && (seasons == "" || episodes == "") {
				pS, pE := formatParsedSeasonEpisodes(parsedTorrent)
				if seasons == "" && pS != "" {
					seasons = pS
				}
				if episodes == "" && pE != "" {
					episodes = pE
				}
			}
		}
	}

	// 4. save_path 安全守卫（拦截敏感目录与 ..），为空时回退 btSavePath -> Directories 自动目录分配；
	//    非空且精确匹配 Directories 中已开启子目录开关的根目录时，同样按该规则拼接子目录。
	savePath := ""
	mType := ""
	if mediaType != "" && mediaType != "未知" {
		mType = normalizeMediaTypeLabel(mediaType)
	}
	if strings.TrimSpace(rawSavePath) != "" {
		cleanSP, spErr := validateSafeSavePathForDeps(a.deps, rawSavePath)
		if spErr != nil {
			return false, spErr.Error(), nil, spErr
		}
		savePath = cleanSP
	} else if btSavePath != "" {
		savePath = stripLocalStoragePrefix(btSavePath)
	}
	if a.deps.DB != nil {
		if savePath == "" {
			savePath = stripLocalStoragePrefix(resolveDownloadPathFromDirectories(ctx, a.deps.DB, mType, mediaCat))
		} else if dirRules := loadDirectoriesConfig(ctx, a.deps.DB); len(dirRules) > 0 {
			savePath = stripLocalStoragePrefix(domain.ResolveExplicitDownloadDirFromRules(dirRules, savePath, domain.MediaType(mType), mediaCat))
		}
	}

	var extraTags []string
	if rawTags, exists := args["tags"]; exists && rawTags != nil {
		if tags, terr := mcpArgStringSlice(rawTags); terr == nil {
			extraTags = tags
		}
	}
	opts := downloader.AddOptions{
		SavePath: strings.TrimSpace(savePath),
		Category: strings.TrimSpace(category),
		Tags:     a.deps.Downloader.MergeTorrentTags(extraTags),
	}
	if rawPaused, exists := args["paused"]; exists && rawPaused != nil {
		if b, ok := mcpArgBool(rawPaused); ok {
			opts.Paused = b
		}
	}

	// 5. 解码并校验 torrent_content Bencode 合法性，或带站点认证与代理 Transport 预拉 HTTP(S) .torrent
	if torrentContent != "" {
		rawBytes, derr := decodeMCPTorrentContent(torrentContent)
		if derr != nil {
			return false, derr.Error(), nil, derr
		}
		if _, verr := downloader.ExtractRawInfoBytes(rawBytes); verr != nil {
			msg := fmt.Sprintf("torrent_content 不是有效的 .torrent 文件: %v", verr)
			return false, msg, nil, errors.New(msg)
		}
		opts.TorrentBytes = rawBytes
		fn := strings.TrimSpace(title)
		if fn == "" {
			fn = "upload.torrent"
		} else if !strings.HasSuffix(strings.ToLower(fn), ".torrent") {
			fn += ".torrent"
		}
		opts.FileName = fn
	}
	if enclosure != "" && len(opts.TorrentBytes) == 0 {
		if strings.HasPrefix(strings.ToLower(enclosure), "magnet:") {
			opts.Magnet = enclosure
		} else if strings.HasPrefix(strings.ToLower(enclosure), "http://") || strings.HasPrefix(strings.ToLower(enclosure), "https://") {
			cookie := ""
			apiKey := ""
			ua := ""
			referer := strings.TrimSpace(pageURL)
			siteName := strings.TrimSpace(siteNameHint)
			allowedSiteDomain := ""
			allowedSiteURL := ""
			useProxy := false
			hasSiteCtx := siteRow != nil || strings.TrimSpace(siteNameHint) != "" || siteIDRaw != nil
			isPublicSite := false
			if siteRow != nil {
				if !indexer.TorrentURLMatchesSite(ctx, enclosure, siteRow.Domain, siteRow.URL) {
					if a.deps.Logs != nil {
						a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载链接与指定站点域名不匹配，已拒绝发送站点凭据",
							"channel", "MCP", "downloader", dlName, "site", siteRow.Name, "site_id", siteRow.ID, "reason", "site_domain_mismatch")
					}
					return false, indexer.ErrTorrentSiteMismatch.Error(), nil, indexer.ErrTorrentSiteMismatch
				}
				cookie = siteRow.Cookie
				apiKey = strings.TrimSpace(siteRow.APIKey)
				if apiKey == "" {
					apiKey = strings.TrimSpace(siteRow.Token)
				}
				ua = siteRow.UA
				useProxy = siteRow.Proxy > 0
				if referer == "" {
					referer = siteRow.URL
				}
				if siteName == "" {
					siteName = siteRow.Name
				}
				isPublicSite = siteRow.Public != 0
				allowedSiteDomain = strings.TrimSpace(siteRow.Domain)
				allowedSiteURL = strings.TrimSpace(siteRow.URL)
			}
			pool := a.httpPool
			if pool == nil {
				pool = &sharedProxyTransportPool{}
			}
			httpCli := pool.newHTTPClient(ctx, a.deps, 25*time.Second, useProxy)
			fetched, ferr := fetchTorrentWithSiteClient(ctx, httpCli, indexer.TorrentFetchOptions{
				URL:               enclosure,
				Cookie:            cookie,
				APIKey:            apiKey,
				UA:                ua,
				Referer:           referer,
				SiteName:          siteName,
				AllowedSiteDomain: allowedSiteDomain,
				AllowedSiteURL:    allowedSiteURL,
			})
			if ferr != nil {
				if indexer.ShouldBlockDirectURLFallback(indexer.FallbackBlockCheck{
					URL:        enclosure,
					Cookie:     cookie,
					APIKey:     apiKey,
					HasSite:    hasSiteCtx,
					SitePublic: isPublicSite,
					FetchErr:   ferr,
				}) {
					if a.deps.Logs != nil {
						a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 预拉取私有站点种子失败，禁止回退裸链",
							"channel", "MCP", "downloader", dlName, "site", siteName, "title", strings.TrimSpace(title), "error", ferr.Error())
					}
					return false, ferr.Error(), nil, ferr
				}
				opts.URL = enclosure
			} else if fetched.Magnet != "" {
				opts.Magnet = fetched.Magnet
			} else if len(fetched.TorrentBytes) > 0 {
				opts.TorrentBytes = fetched.TorrentBytes
				fn := strings.TrimSpace(title)
				if fn == "" {
					fn = "moviepilot.torrent"
				} else if !strings.HasSuffix(strings.ToLower(fn), ".torrent") {
					fn += ".torrent"
				}
				opts.FileName = fn
			} else {
				opts.URL = enclosure
			}
		} else {
			opts.URL = enclosure
		}
	}

	submittedRemoteURLOnly := len(opts.TorrentBytes) == 0 && strings.TrimSpace(opts.Magnet) == "" && strings.TrimSpace(opts.URL) != ""
	preHashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyAPI(opts.Magnet, opts.URL))
	preHashCandidates := preHashes.Candidates()
	unlockDownloadAdd, lockedDownloadKeys := sharedDownloadAddLocker.LockAll(dlName, preHashCandidates...)
	defer func() {
		if unlockDownloadAdd != nil {
			unlockDownloadAdd()
		}
	}()

	preVerifiedOwned := false
	if len(preHashCandidates) > 0 {
		preCheck := checkExistingTorrentOwnershipForAPI(ctx, a.deps.Downloader, drv, a.deps.DB, dlName, opts, preHashCandidates, false)
		if preCheck.Found {
			if preCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载命中外部实例同 hash 任务，已拒绝接管且未修改原任务标签",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", preCheck.MatchedHash,
						"existing_save_path", preCheck.Existing.SavePath,
						"existing_tags", strings.Join(preCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", preCheck.Ownership.Reason,
					)
				}
				return false, msg, map[string]any{
					"downloader":    dlName,
					"hash":          preCheck.MatchedHash,
					"foreign_owned": true,
					"reason":        preCheck.Ownership.Reason,
				}, fmt.Errorf("%w: %s", downloader.ErrTorrentOwnedByForeignInstance, preCheck.Ownership.Reason)
			}
			preVerifiedOwned = true
		}
	}

	startAt := time.Now()
	res, err := drv.AddTorrent(ctx, opts)
	if err != nil {
		return false, err.Error(), nil, err
	}
	resHash := ""
	resName := ""
	resAlreadyExists := false
	resUnconfirmed := false
	if res != nil {
		resHash = strings.TrimSpace(res.Hash)
		resName = strings.TrimSpace(res.Name)
		resAlreadyExists = res.AlreadyExists
		resUnconfirmed = res.Unconfirmed
	}
	if (submittedRemoteURLOnly && resHash == "" && !resAlreadyExists) || (resUnconfirmed && resHash == "" && !resAlreadyExists) {
		msg := "链接已提交给下载器，但未确认下载任务创建（目标链接可能无法访问或不是有效的 .torrent 文件）"
		if a.deps.Logs != nil {
			a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 下载链接已提交但未确认下载器创建任务，跳过历史落库与开始下载通知",
				"channel", "MCP", "downloader", dlName, "title", strings.TrimSpace(title), "reason", "download_task_unconfirmed",
				"span_ms", time.Since(startAt).Milliseconds())
		}
		return false, msg, res, errors.New(msg)
	}
	if resAlreadyExists {
		if !preVerifiedOwned {
			var postHashes []string
			if resHash != "" {
				postHashes = append(postHashes, resHash)
			}
			postHashes = append(postHashes, preHashCandidates...)
			postCheck := checkExistingTorrentOwnershipForAPI(ctx, a.deps.Downloader, drv, a.deps.DB, dlName, opts, postHashes, true)
			if postCheck.Err != nil || !postCheck.Found {
				verifyReason := "下载器未返回该已存在任务的详细信息，无法核验归属"
				if postCheck.Err != nil {
					verifyReason = postCheck.Err.Error()
				}
				msg := "下载器中已存在相同任务但归属核验失败，已拒绝接管以免串扰外部任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载返回已存在任务但 Post-Add 归属校验失败，已 Fail-Closed 拒绝修改标签与落库",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", resHash,
						"reason", verifyReason,
					)
				}
				var retErr error
				if postCheck.Err != nil {
					retErr = fmt.Errorf("%s: %w", msg, postCheck.Err)
				} else {
					retErr = fmt.Errorf("%s: %s", msg, verifyReason)
				}
				return false, msg, map[string]any{
					"downloader":           dlName,
					"hash":                 resHash,
					"ownership_unverified": true,
					"reason":               verifyReason,
				}, retErr
			}
			if postCheck.ForeignOwned {
				msg := "下载器中已存在相同任务但归属/保存路径不属于当前实例，已拒绝接管以免串扰原任务"
				if a.deps.Logs != nil {
					a.deps.Logs.Logger(domain.ScopeDownload).WarnContext(ctx, "MCP 推送下载返回已存在外部实例同 hash 任务，已拒绝修改标签与落库",
						"channel", "MCP",
						"downloader", dlName,
						"title", strings.TrimSpace(title),
						"hash", postCheck.MatchedHash,
						"existing_save_path", postCheck.Existing.SavePath,
						"existing_tags", strings.Join(postCheck.Existing.Tags, ","),
						"expected_save_path", opts.SavePath,
						"reason", postCheck.Ownership.Reason,
					)
				}
				return false, msg, map[string]any{
					"downloader":    dlName,
					"hash":          postCheck.MatchedHash,
					"foreign_owned": true,
					"reason":        postCheck.Ownership.Reason,
				}, fmt.Errorf("%w: %s", downloader.ErrTorrentOwnedByForeignInstance, postCheck.Ownership.Reason)
			}
		}
		if resHash != "" {
			if len(opts.Tags) > 0 {
				_ = drv.SetTorrentTags(ctx, []string{resHash}, opts.Tags, true)
			}
			if strings.TrimSpace(opts.Category) != "" {
				_ = drv.SetTorrentCategory(ctx, []string{resHash}, opts.Category)
			}
			// 已有种子重新下单时移除旧「已整理」标签，使自动整理巡检可重新接管入库
			_ = downloader.RemoveTorrentTags(ctx, drv, []string{resHash}, []string{downloader.TransferredTag})
		}
	}

	// 6. 写入 downloadhistory 表、广播 EventDownloadAdded 并记录 ScopeDownload 结构化日志
	eventHash := strings.TrimSpace(resHash)
	if eventHash == "" {
		eventHash = strings.ToLower(strings.TrimSpace(preHashes.Primary()))
	}
	if eventHash != "" {
		resLockKey := strings.ToLower(strings.TrimSpace(dlName)) + "\x00" + strings.ToLower(eventHash)
		if _, alreadyLocked := lockedDownloadKeys[resLockKey]; !alreadyLocked {
			if unlockDownloadAdd != nil {
				unlockDownloadAdd()
			}
			unlockDownloadAdd, lockedDownloadKeys = sharedDownloadAddLocker.LockAll(dlName, eventHash)
		}
	}
	torrentName := rawTitle
	if torrentName == "" {
		torrentName = resName
	}
	if !hasRealMediaTitle {
		hadParsed := parsedTorrent != nil
		mediaTitle, parsedTorrent = resolveDownloadFallbackTitle(ctx, a.deps.Recognizer, parsedTorrent, torrentName, description)
		if !hadParsed && parsedTorrent != nil {
			if mediaType == "未知" && parsedTorrent.Type != "" && parsedTorrent.Type != domain.MediaTypeUnknown {
				mediaType = string(parsedTorrent.Type)
			}
			if mediaYear == "" && strings.TrimSpace(parsedTorrent.Year) != "" {
				mediaYear = strings.TrimSpace(parsedTorrent.Year)
			}
			if resTerm == "" {
				resTerm = domain.FormatResourceTerm(parsedTorrent)
			}
			if resEffect == "" {
				resEffect = strings.TrimSpace(parsedTorrent.ResourceEffect)
			}
			if webSource == "" {
				webSource = strings.TrimSpace(parsedTorrent.WebSource)
			}
			if domain.NormalizeMediaType(mediaType) == domain.MediaTypeTV {
				pS, pE := formatParsedSeasonEpisodes(parsedTorrent)
				if seasons == "" && pS != "" {
					seasons = pS
				}
				if episodes == "" && pE != "" {
					episodes = pE
				}
			}
		}
	}
	titleIsFallback := !hasRealMediaTitle && mediaTitle != ""
	torrentSite := strings.TrimSpace(siteNameHint)
	if torrentSite == "" && siteRow != nil {
		torrentSite = siteRow.Name
	}
	histSavePath := opts.SavePath
	if histSavePath == "" {
		histSavePath = "/"
	}
	skipHistInsert := false
	if a.deps.DB != nil {
		histCheckHashes := make([]string, 0, 1+len(preHashCandidates))
		if eventHash != "" {
			histCheckHashes = append(histCheckHashes, eventHash)
		}
		histCheckHashes = append(histCheckHashes, preHashCandidates...)
		skipHistInsert = hasExistingDownloadHistoryLocked(ctx, a.deps.DB, dlName, resAlreadyExists, histCheckHashes...)
		if !skipHistInsert {
			histRow := &db.DownloadHistoryRow{
				Path:               histSavePath,
				Type:               mediaType,
				Title:              mediaTitle,
				Year:               mediaYear,
				TMDBID:             tmdbID,
				IMDBID:             imdbID,
				DoubanID:           doubanID,
				BangumiID:          bangumiID,
				AniListID:          anilistID,
				MediaSource:        strings.TrimSpace(mediaSource),
				MediaID:            strings.TrimSpace(mediaID),
				Seasons:            seasons,
				Episodes:           episodes,
				Image:              backdropURL,
				Poster:             posterURL,
				Downloader:         dlName,
				DownloadHash:       eventHash,
				TorrentName:        torrentName,
				TorrentDescription: strings.TrimSpace(description),
				TorrentSite:        torrentSite,
				Username:           strings.TrimSpace(username),
				Channel:            "MCP",
			}
			if subscribeID > 0 {
				subIDCopy := subscribeID
				histRow.SubscribeID = &subIDCopy
			}
			_, _ = a.deps.DB.InsertDownloadHistory(ctx, histRow)
		}
	}
	if a.deps.Bus != nil && !resAlreadyExists && !skipHistInsert {
		if resTerm == "" && parsedTorrent == nil && a.deps.Recognizer != nil && torrentName != "" {
			if pm, perr := a.deps.Recognizer.Parse(ctx, torrentName, description, nil, false); perr == nil && pm != nil {
				parsedTorrent = pm
				resTerm = domain.FormatResourceTerm(pm)
				if resEffect == "" {
					resEffect = strings.TrimSpace(pm.ResourceEffect)
				}
				if webSource == "" {
					webSource = strings.TrimSpace(pm.WebSource)
				}
			}
		}
		var sizeBytes int64
		if rawSize, ok := mcpArgInt64(args["size_bytes"]); ok && rawSize > 0 {
			sizeBytes = rawSize
		} else if rawSize, ok := mcpArgInt64(args["size"]); ok && rawSize > 0 {
			sizeBytes = rawSize
		}
		sizeText := indexer.FormatTorrentSizeForDisplay(sizeBytes)
		titleYear := mediaTitle
		if mediaYear != "" && !strings.Contains(titleYear, mediaYear) {
			titleYear = fmt.Sprintf("%s (%s)", mediaTitle, mediaYear)
		}
		dlPayload := map[string]any{
			"download_hash":     eventHash,
			"downloader":        strings.TrimSpace(dlName),
			"save_path":         stripLocalStoragePrefix(opts.SavePath),
			"title":             mediaTitle,
			"title_year":        titleYear,
			"type":              mediaType,
			"category":          mediaCat,
			"season_fmt":        seasons,
			"season_episode":    strings.TrimSpace(seasons + episodes),
			"download_episodes": episodes,
			"site_name":         torrentSite,
			"webSource":         webSource,
			"resource_term":     resTerm,
			"resource_effect":   resEffect,
			"size":              sizeText,
			"original_name":     torrentName,
			"torrent_title":     torrentName,
			"page_url":          strings.TrimSpace(pageURL),
			"description":       indexer.CleanTorrentDescriptionForDisplay(description, torrentName, mediaTitle),
			"image":             backdropURL,
			"username":          strings.TrimSpace(username),
			"channel":           "MCP",
		}
		if sizeBytes > 0 {
			dlPayload["size_bytes"] = sizeBytes
		}
		if subscribeID > 0 {
			dlPayload["subscribe_id"] = subscribeID
		}
		if tmdbID > 0 {
			dlPayload["tmdbid"] = tmdbID
		}
		if genreIDs != nil {
			dlPayload["genre_ids"] = genreIDs
		}
		if doubanID != "" {
			dlPayload["doubanid"] = doubanID
		}
		if bangumiID > 0 {
			dlPayload["bangumiid"] = bangumiID
		}
		if anilistID > 0 {
			dlPayload["anilistid"] = anilistID
		}
		if imdbID != "" {
			dlPayload["imdbid"] = imdbID
		}
		if ms := strings.TrimSpace(mediaSource); ms != "" {
			dlPayload["media_source"] = ms
		}
		if mid := strings.TrimSpace(mediaID); mid != "" {
			dlPayload["media_id"] = mid
		}
		if titleIsFallback {
			dlPayload["title_is_fallback"] = true
		}
		a.deps.Bus.Publish(ctx, domain.EventDownloadAdded, dlPayload)
	}
	if a.deps.Logs != nil {
		a.deps.Logs.Logger(domain.ScopeDownload).InfoContext(ctx, fmt.Sprintf("MCP 已推送下载任务至 %s", dlName),
			"channel", "MCP",
			"downloader", dlName,
			"site", torrentSite,
			"title", torrentName,
			"hash", resHash,
			"save_path", opts.SavePath,
			"category", opts.Category,
			"tags", strings.Join(opts.Tags, ","),
			"username", strings.TrimSpace(username),
			"span_ms", time.Since(startAt).Milliseconds(),
		)
	}
	return true, "已添加下载任务", res, nil
}

func (a *mcpDownloadAdapter) History(ctx context.Context, page, count int) ([]mcp.DownloadHistoryItem, error) {
	rows, err := a.deps.DB.ListDownloadHistory(ctx, page, count)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.DownloadHistoryItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, mcp.DownloadHistoryItem{
			ID: r.ID, Title: r.Title, Type: r.Type, Year: r.Year,
			Downloader: r.Downloader, DownloadHash: r.DownloadHash, Date: r.Date,
		})
	}
	return out, nil
}

type mcpTransferAdapter struct{ deps Dependencies }

func (a *mcpTransferAdapter) Preview(ctx context.Context, args map[string]any) (bool, string, any, error) {
	// BUG-073：统一支持 Schema 声明的 title/subtitle/custom_words/media_source/media_id/type（同时向后兼容 path）
	title, _ := args["title"].(string)
	title = strings.TrimSpace(title)
	if title == "" {
		pathStr, _ := args["path"].(string)
		title = strings.TrimSpace(pathStr)
	}
	if title == "" {
		return false, "缺少必填参数 title", nil, errors.New("缺少必填参数 title")
	}
	subtitle, _ := args["subtitle"].(string)
	subtitle = strings.TrimSpace(subtitle)
	customWordsRaw, _ := args["custom_words"].(string)
	mediaSource, _ := args["media_source"].(string)
	mediaSource = strings.ToLower(strings.TrimSpace(mediaSource))
	mediaID, _ := args["media_id"].(string)
	mediaID = strings.TrimSpace(mediaID)
	rawType, _ := args["type"].(string)
	explicitType := domain.NormalizeMediaType(rawType)

	var dirChain []string
	baseInput := title
	looksLikePath := metainfo.LooksLikeFilePath(title)
	if looksLikePath {
		dirChain = extractDirChain(title)
		if strings.Contains(title, "/") {
			baseInput = filepath.Base(title)
		}
	}
	isFile := metainfo.ExtractSafeMediaExt(title) != "" || looksLikePath

	var (
		parsed *domain.ParsedMedia
		media  *domain.MediaInfo
	)

	// 若提供了临时 custom_words，使用临时词法引擎按指令（@no-global/@isolated/@global）隔离或叠加全局/同步识别词解析
	if customWords := parseTemporaryCustomWords(customWordsRaw); len(customWords) > 0 {
		opts := applyTemporaryCustomWordsToOptions(LoadNeoLexOptions(ctx, a.deps.DB), customWords, true)
		tmpEngine := metainfo.NewEngine(opts)
		parsed, _ = tmpEngine.Parse(ctx, baseInput, subtitle, dirChain, isFile)
	}

	// 按 media_source + media_id 精准获取媒体元数据
	if mediaID != "" && a.deps.Metadata != nil {
		sq := metadata.ScrapeQuery{
			MediaType:     explicitType,
			RecognizeMode: true,
		}
		switch mediaSource {
		case "", "themoviedb", "tmdb":
			if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
				sq.TMDBID = n
			}
		case "douban":
			sq.DoubanID = mediaID
		case "bangumi":
			if n, err := strconv.Atoi(mediaID); err == nil && n > 0 {
				sq.BangumiID = n
			}
		}
		if sq.TMDBID > 0 || sq.DoubanID != "" || sq.BangumiID > 0 {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			if res, err := a.deps.Metadata.Scrape(qCtx, sq); err == nil && res != nil && res.Media != nil {
				media = res.Media
			}
			cancel()
		}
	}

	if parsed == nil || (media == nil && mediaID == "") {
		if a.deps.MediaChain != nil {
			qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			if parsed != nil {
				// 已有临时词表解析结果时直接复用 RecognizeMedia 刮削，确保 custom_words 生效到元数据匹配与重命名路径
				m, _ := a.deps.MediaChain.RecognizeMedia(qCtx, parsed)
				if media == nil {
					media = m
				}
			} else {
				p, m, _ := a.deps.MediaChain.Recognize(qCtx, baseInput, subtitle, dirChain, isFile)
				parsed = p
				if media == nil {
					media = m
				}
			}
			cancel()
		} else if parsed == nil && a.deps.Recognizer != nil {
			parsed, _ = a.deps.Recognizer.Parse(ctx, baseInput, subtitle, dirChain, isFile)
		}
	}
	if parsed == nil {
		// 兜底使用内置默认词法解析器，确保无外部依赖时依然能正确解析标题
		parsed, _ = metainfo.NewEngine(metainfo.ParseOptions{}).Parse(ctx, baseInput, subtitle, dirChain, isFile)
	}

	mType := domain.MediaTypeUnknown
	if parsed != nil {
		mType = parsed.Type
	}
	if media != nil && media.Type != "" && media.Type != domain.MediaTypeUnknown {
		mType = media.Type
	}
	if explicitType != domain.MediaTypeUnknown {
		mType = explicitType
	}
	if mType == "" || mType == domain.MediaTypeUnknown {
		mType = domain.MediaTypeMovie
	}

	if media == nil {
		tName := title
		year := ""
		if parsed != nil {
			if strings.TrimSpace(parsed.Title) != "" {
				tName = parsed.Title
			}
			year = parsed.Year
		}
		media = &domain.MediaInfo{
			Title: tName,
			Year:  year,
			Type:  mType,
		}
	} else if explicitType != domain.MediaTypeUnknown {
		cp := *media
		cp.Type = explicitType
		media = &cp
	}
	if media.Category == "" && a.deps.CategoryMatcher != nil {
		media.Category = strings.TrimSpace(a.deps.CategoryMatcher.MatchMediaInfo(media))
	}
	var remapInvoker domain.EpisodeRemapHookInvoker
	if a.deps.PluginManager != nil {
		remapInvoker = a.deps.PluginManager
	} else if inv, ok := a.deps.PluginHost.(domain.EpisodeRemapHookInvoker); ok {
		remapInvoker = inv
	} else if a.deps.TransferChain != nil {
		remapInvoker = a.deps.TransferChain.EpisodeRemapHook()
	}
	if remapInvoker != nil && parsed != nil {
		parsed, _ = chain.ApplyTransferEpisodeRemap(ctx, remapInvoker, title, "", parsed, media, 0, nil, strings.TrimSpace(parsed.EpisodeGroup))
	}

	ext := metainfo.ExtractSafeMediaExt(title)
	if ext == "" {
		ext = ".mkv"
	}
	fmtKey := "MOVIE_RENAME_FORMAT"
	tpl := metainfo.MovieLibraryFormat
	if mType == domain.MediaTypeTV {
		fmtKey = "TV_RENAME_FORMAT"
		tpl = metainfo.TVLibraryFormat
	}
	if a.deps.DB != nil {
		for _, dbKey := range []string{"Env:" + fmtKey, fmtKey} {
			if v, ok, _ := a.deps.DB.GetConfig(ctx, dbKey); ok {
				if str, isStr := v.(string); isStr && strings.TrimSpace(str) != "" {
					tpl = strings.TrimSpace(str)
					break
				}
			}
		}
	}
	if a.deps.Config != nil && (tpl == metainfo.MovieLibraryFormat || tpl == metainfo.TVLibraryFormat) {
		if v := strings.TrimSpace(a.deps.Config.GetString(ctx, fmtKey, "")); v != "" {
			tpl = v
		}
	}
	ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
	chain.EnrichRenameContextWithEpisodeMeta(ctx, a.deps.MediaChain, tpl, ctxMap, parsed, media)
	rendered, rerr := metainfo.RenderRenamePath(tpl, ctxMap, "")
	if rerr != nil {
		return false, rerr.Error(), nil, rerr
	}
	if a.deps.PluginManager != nil {
		rendered = metainfo.ApplyTransferRenameHook(ctx, a.deps.PluginManager, tpl, ctxMap, media, rendered, "", metainfo.RenameContextOptions{
			DryRun: true,
			Stage:  "preview",
		})
	} else if inv, ok := a.deps.PluginHost.(domain.TransferRenameHookInvoker); ok {
		rendered = metainfo.ApplyTransferRenameHook(ctx, inv, tpl, ctxMap, media, rendered, "", metainfo.RenameContextOptions{
			DryRun: true,
			Stage:  "preview",
		})
	}
	rendered = filepath.ToSlash(rendered)
	variant := ""
	if parsed != nil {
		variant = string(parsed.ContentVariant)
	}
	return true, "ok", map[string]any{
		"title":           title,
		"path":            rendered,
		"dir":             filepath.ToSlash(filepath.Dir(rendered)),
		"filename":        filepath.Base(rendered),
		"type":            string(mType),
		"category":        strings.TrimSpace(media.Category),
		"content_variant": variant,
		"parsed":          parsed,
		"media":           media,
	}, nil
}

func (a *mcpTransferAdapter) History(ctx context.Context, title string, status *bool, page, count int) ([]mcp.TransferHistoryItem, error) {
	rows, _, err := a.deps.DB.ListTransferHistory(ctx, title, status, page, count)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.TransferHistoryItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, mcp.TransferHistoryItem{
			ID: r.ID, Src: r.Src, Dest: r.Dest, Mode: r.Mode, Type: r.Type,
			Title: r.Title, Status: r.Status, ErrMsg: r.ErrMsg, Date: r.Date,
		})
	}
	return out, nil
}

func (a *mcpTransferAdapter) Queue(_ context.Context) ([]mcp.TransferQueueJob, error) {
	if a.deps.TransferChain == nil {
		return []mcp.TransferQueueJob{}, nil
	}
	active := a.deps.TransferChain.ActiveTasks()
	if len(active) == 0 {
		return []mcp.TransferQueueJob{}, nil
	}
	type groupKey struct {
		title     string
		hasSeason bool
		season    int
	}
	jobs := make([]mcp.TransferQueueJob, 0, len(active))
	indexByKey := make(map[groupKey]int, len(active))
	for _, t := range active {
		title := strings.TrimSpace(t.Title)
		src := strings.TrimSpace(t.Src)
		if title == "" && src != "" {
			title = filepath.Base(src)
		}
		if title == "" {
			title = strings.TrimSpace(t.Key)
		}
		var seasonPtr *int
		var gk groupKey
		gk.title = title
		if t.SeasonNum > 0 {
			sn := t.SeasonNum
			seasonPtr = &sn
			gk.hasSeason = true
			gk.season = sn
		} else if sn, ok := parseMCPTransferSeasonNum(t.Seasons); ok {
			seasonPtr = &sn
			gk.hasSeason = true
			gk.season = sn
		}
		maskedSrc := maskSensitiveURLCredentials(src)
		taskName := filepath.Base(maskedSrc)
		if u, uerr := url.Parse(maskedSrc); uerr == nil && u.Scheme != "" && u.Path != "" {
			taskName = filepath.Base(u.Path)
		}
		if maskedSrc == "" || taskName == "." || taskName == "/" {
			taskName = title
		}
		task := mcp.TransferQueueTask{
			Name:       taskName,
			Path:       maskedSrc,
			Size:       t.TotalBytes,
			State:      strings.TrimSpace(t.State),
			Mode:       strings.TrimSpace(t.Mode),
			Progress:   t.Progress,
			StageLabel: strings.TrimSpace(t.StageLabel),
		}
		if idx, exists := indexByKey[gk]; exists {
			jobs[idx].Tasks = append(jobs[idx].Tasks, task)
		} else {
			indexByKey[gk] = len(jobs)
			jobs = append(jobs, mcp.TransferQueueJob{
				Title:  title,
				Season: seasonPtr,
				Tasks:  []mcp.TransferQueueTask{task},
			})
		}
	}
	return jobs, nil
}

func parseMCPTransferSeasonNum(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	if s == "" {
		return 0, false
	}
	s = strings.TrimPrefix(s, "S")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (a *mcpTransferAdapter) RunAsync(ctx context.Context) error {
	if a.deps.Scheduler != nil {
		return a.deps.Scheduler.TriggerAsync(scheduler.JobTransfer)
	}
	return nil
}

type mcpSiteAdapter struct{ deps Dependencies }

func (a *mcpSiteAdapter) List(ctx context.Context, activeOnly bool) ([]mcp.SiteSummary, error) {
	if a.deps.DB == nil {
		return []mcp.SiteSummary{}, nil
	}
	rows, err := a.deps.DB.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.SiteSummary, 0, len(rows))
	for _, r := range rows {
		if activeOnly && !r.IsActive {
			continue
		}
		out = append(out, mcp.SiteSummary{
			ID: r.ID, Name: r.Name, Domain: r.Domain,
			Pri: r.Pri, IsActive: r.IsActive, Public: r.Public != 0,
			RSSConfigured: r.RSS != "", CookieConfigured: r.Cookie != "",
		})
	}
	return out, nil
}

type mcpWorkflowAdapter struct{ deps Dependencies }

func (a *mcpWorkflowAdapter) List(ctx context.Context) ([]mcp.WorkflowSummary, error) {
	rows, err := a.deps.DB.ListWorkflows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.WorkflowSummary, 0, len(rows))
	for _, w := range rows {
		out = append(out, mcp.WorkflowSummary{
			ID: w.ID, Name: w.Name, Description: w.Description, TriggerType: w.TriggerType,
			Timer: w.Timer, EventType: w.EventType, State: w.State, RunCount: w.RunCount,
			Result: w.Result, CurrentAction: w.CurrentAction,
		})
	}
	return out, nil
}

func (a *mcpWorkflowAdapter) Get(ctx context.Context, id int64) (*mcp.WorkflowSummary, error) {
	w, err := a.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil || w == nil {
		return nil, err
	}
	return &mcp.WorkflowSummary{
		ID: w.ID, Name: w.Name, Description: w.Description, TriggerType: w.TriggerType,
		Timer: w.Timer, EventType: w.EventType, State: w.State, RunCount: w.RunCount,
		Result: w.Result, CurrentAction: w.CurrentAction,
	}, nil
}

func (a *mcpWorkflowAdapter) Run(ctx context.Context, id int64, fromBegin bool) (bool, string, error) {
	if a.deps.WorkflowEngine == nil {
		return false, "工作流引擎未初始化", errors.New("工作流引擎未初始化")
	}
	if a.deps.DB == nil {
		return false, "数据库未初始化", errors.New("数据库未初始化")
	}
	row, err := a.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil {
		return false, err.Error(), err
	}
	if row == nil {
		return false, errWorkflowNotFound.Error(), errWorkflowNotFound
	}
	if strings.EqualFold(strings.TrimSpace(row.State), "P") {
		return false, errWorkflowPaused.Error(), errWorkflowPaused
	}
	res, execErr := ExecuteAndPersistWorkflow(ctx, a.deps.DB, a.deps.WorkflowEngine, row, fromBegin, "", nil)
	if execErr != nil {
		return false, execErr.Error(), execErr
	}
	return res.Success, res.ErrMsg, nil
}

type mcpLogAdapter struct{ logs *logging.Manager }

func (a *mcpLogAdapter) Query(_ context.Context, params domain.LogQueryParams) (*mcp.LogQueryResult, error) {
	if a.logs == nil {
		return &mcp.LogQueryResult{Items: []domain.LogRecord{}}, nil
	}
	res, err := a.logs.Query(params)
	if err != nil {
		return nil, err
	}
	return &mcp.LogQueryResult{
		HasMore: res.HasMore, Items: res.Items,
	}, nil
}

func decodeWorkflowFromRow(row *db.WorkflowRow) (*workflow.Workflow, error) {
	raw, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var wf workflow.Workflow
	if err := json.Unmarshal(raw, &wf); err != nil {
		return nil, err
	}
	return &wf, nil
}

// ==================== 9. Phase 2 配置加载辅助（NeoLex v2 / TSLM / StructuredFilterProfiles） ====================

// CategoryConfigKey 为数据库 systemconfig 存储结构化有序二级分类配置的单一真源键名。
const CategoryConfigKey = "CategoryConfig"

// CategoryYAMLConfigKey 为历史兼容的 YAML 原文配置键名（仅作启动升级兼容读取）。
const CategoryYAMLConfigKey = "CategoryYAML"

// DefaultCategoryYAML 提供二级分类的标准内置默认 YAML（统一由 metainfo 单一权威预设源生成）。
var DefaultCategoryYAML = metainfo.DefaultCategoryYAML()

// LoadCategoryMatcherOnStartup 按「DB CategoryConfig -> 历史 DB CategoryYAML -> 存量磁盘 category.yaml 一次性自动迁移 -> 内置标准预设」顺序初始化二级分类器。
// 全新安装不再自动向磁盘写入 category.yaml；存量迁移后保留原磁盘文件不删以便回退。
func LoadCategoryMatcherOnStartup(ctx context.Context, database *db.DB, configDir string, logger *slog.Logger) (*metainfo.CategoryMatcher, error) {
	// 1. 优先读取 DB 结构化真源 CategoryConfig
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, CategoryConfigKey); err == nil && ok && raw != nil {
			if cfg, found, perr := metainfo.ParseCategoryConfigFromAny(raw); perr == nil && found {
				return metainfo.NewCategoryMatcherFromConfig(cfg, metainfo.CategorySourceDB)
			} else if perr != nil && logger != nil {
				logger.WarnContext(ctx, "解析数据库二级分类 CategoryConfig 失败，尝试回退加载", "error", perr.Error())
			}
		}

		// 2. 兼容读取历史 DB CategoryYAML，并归一化升级写入 CategoryConfig
		if rawYAML, ok, err := database.GetConfig(ctx, CategoryYAMLConfigKey); err == nil && ok && rawYAML != nil {
			if str, isStr := rawYAML.(string); isStr && strings.TrimSpace(str) != "" {
				if cfg, perr := metainfo.ParseCategoryYAML(str); perr == nil {
					if clean, verr := metainfo.ValidateAndNormalizeCategoryConfig(cfg); verr == nil {
						_ = database.SetConfig(ctx, CategoryConfigKey, metainfo.CategoryConfigPayload{
							Version: 1,
							Movie:   clean.Movie,
							TV:      clean.TV,
						})
						m, merr := metainfo.NewCategoryMatcherFromYAML(str)
						if merr == nil {
							m.SetSource(metainfo.CategorySourceDB)
							return m, nil
						}
					}
				} else if logger != nil {
					logger.WarnContext(ctx, "解析历史数据库 CategoryYAML 失败，尝试回退加载", "error", perr.Error())
				}
			}
		}
	}

	// 3. 若 DB 无记录且存在存量磁盘 <CONFIG_DIR>/category.yaml，执行一次性自动迁移入库（保留原文件）
	if strings.TrimSpace(configDir) != "" {
		legacyPath := filepath.Join(configDir, "category.yaml")
		if data, err := os.ReadFile(legacyPath); err == nil {
			rawStr := string(data)
			if cfg, perr := metainfo.ParseCategoryYAML(rawStr); perr == nil {
				if clean, verr := metainfo.ValidateAndNormalizeCategoryConfig(cfg); verr == nil {
					if database != nil {
						if serr := database.SetConfig(ctx, CategoryConfigKey, metainfo.CategoryConfigPayload{
							Version: 1,
							Movie:   clean.Movie,
							TV:      clean.TV,
						}); serr != nil && logger != nil {
							logger.WarnContext(ctx, "自动迁移存量 category.yaml 写入数据库失败，本次仅加载到内存", "error", serr.Error())
						}
					}
					if logger != nil {
						logger.InfoContext(ctx, "已从存量 category.yaml 自动迁移二级分类策略至数据库（原文件保留）",
							"movie_rules", len(clean.Movie),
							"tv_rules", len(clean.TV),
						)
					}
					m, merr := metainfo.NewCategoryMatcherFromYAML(rawStr)
					if merr == nil {
						m.SetSource(metainfo.CategorySourceMigratedYAML)
						return m, nil
					}
					return metainfo.NewCategoryMatcherFromConfig(clean, metainfo.CategorySourceMigratedYAML)
				}
			} else if logger != nil {
				logger.WarnContext(ctx, "存量 category.yaml 校验失败，已安全回退内置标准二级分类预设", "error", perr.Error())
			}
		}
	}

	// 4. 全新安装或无有效外部配置：直接加载内置 standard 预设入内存，不向磁盘写盘
	return metainfo.NewCategoryMatcherFromConfig(metainfo.DefaultCategoryConfig(), metainfo.CategorySourceBuiltin)
}

// LoadNeoLexOptions 从数据库 systemconfig 读取 NeoLex v2 词表与变体/集数规则配置。
func LoadNeoLexOptions(ctx context.Context, database *db.DB) metainfo.ParseOptions {
	var opts metainfo.ParseOptions
	if database == nil {
		return opts
	}
	readStrings := func(key string, preserveReplaceTrailingSpace bool) []string {
		raw, ok, err := database.GetConfig(ctx, key)
		if err != nil || !ok || raw == nil {
			return nil
		}
		cleanLine := func(s string) (string, bool) {
			noCR := strings.TrimRight(s, "\r\n")
			trimmed := strings.TrimSpace(noCR)
			if trimmed == "" {
				return "", false
			}
			if preserveReplaceTrailingSpace && strings.Contains(noCR, "=>") {
				return strings.TrimLeft(noCR, " \t"), true
			}
			return trimmed, true
		}
		switch v := raw.(type) {
		case []string:
			out := make([]string, 0, len(v))
			for _, it := range v {
				if s, ok := cleanLine(it); ok {
					out = append(out, s)
				}
			}
			return out
		case []any:
			out := make([]string, 0, len(v))
			for _, it := range v {
				if s, ok := cleanLine(fmt.Sprint(it)); ok {
					out = append(out, s)
				}
			}
			return out
		case string:
			lines := strings.Split(v, "\n")
			out := make([]string, 0, len(lines))
			for _, ln := range lines {
				if s, ok := cleanLine(ln); ok {
					out = append(out, s)
				}
			}
			return out
		}
		return nil
	}
	opts.CustomIdentifiers = readStrings("CustomIdentifiers", true)
	opts.CustomReleaseGroups = readStrings("CustomReleaseGroups", false)
	opts.ContentVariantRules = readStrings("ContentVariantRules", false)
	opts.CustomizationMarkers = readStrings("Customization", false)
	if len(opts.CustomizationMarkers) == 0 {
		opts.CustomizationMarkers = readStrings("CustomizationMarkers", false)
	}
	if raw, ok, err := database.GetConfig(ctx, "EpisodeFormatRules"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var rules []metainfo.EpisodeFormatRule
			if json.Unmarshal(b, &rules) == nil {
				opts.EpisodeFormatRules = rules
			}
		}
	}
	if raw, ok, err := database.GetConfig(ctx, "WordsSyncSources"); err == nil && ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			var srcs []metainfo.WordsSyncSource
			if json.Unmarshal(b, &srcs) == nil {
				opts.WordsSyncSources = srcs
				appendUniqueStrings := func(dst *[]string, items []string) {
					seen := make(map[string]struct{}, len(*dst)+len(items))
					for _, s := range *dst {
						seen[s] = struct{}{}
					}
					for _, rawLine := range items {
						s := strings.TrimSpace(rawLine)
						if s == "" || strings.HasPrefix(s, "#") {
							continue
						}
						if _, exists := seen[s]; exists {
							continue
						}
						seen[s] = struct{}{}
						*dst = append(*dst, s)
					}
				}
				for _, src := range srcs {
					if !src.Enabled || len(src.Words) == 0 {
						continue
					}
					if src.IncludesReleaseGroups() {
						appendUniqueStrings(&opts.CustomReleaseGroups, src.Words)
					}
					if src.IncludesCustomization() {
						appendUniqueStrings(&opts.CustomizationMarkers, src.Words)
					}
				}
			}
		}
	}
	return opts
}

// LoadStructuredFilterProfiles 从数据库 systemconfig 加载全部三层过滤洗版规则组（兼容 JSON 字符串与局部损坏条目容错）。
func LoadStructuredFilterProfiles(ctx context.Context, database *db.DB) []domain.StructuredFilterProfile {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "StructuredFilterProfiles")
	if err != nil || !ok || raw == nil {
		return nil
	}
	var b []byte
	if s, isStr := raw.(string); isStr {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		b = []byte(s)
	} else {
		b, err = json.Marshal(raw)
		if err != nil {
			return nil
		}
	}
	var profiles []domain.StructuredFilterProfile
	if err := json.Unmarshal(b, &profiles); err == nil {
		return profiles
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(b, &rawItems); err != nil {
		return nil
	}
	for _, item := range rawItems {
		var p domain.StructuredFilterProfile
		if json.Unmarshal(item, &p) == nil && strings.TrimSpace(p.Name) != "" {
			profiles = append(profiles, p)
		}
	}
	return profiles
}

// LoadCustomFilterRules 从数据库 systemconfig 加载全部可复用自定义原子规则（兼容 JSON 字符串与局部损坏条目容错）。
func LoadCustomFilterRules(ctx context.Context, database *db.DB) []domain.CustomFilterRule {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "CustomFilterRules")
	if err != nil || !ok || raw == nil {
		return nil
	}
	var b []byte
	if s, isStr := raw.(string); isStr {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		b = []byte(s)
	} else {
		b, err = json.Marshal(raw)
		if err != nil {
			return nil
		}
	}
	var rules []domain.CustomFilterRule
	if err := json.Unmarshal(b, &rules); err == nil {
		return rules
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(b, &rawItems); err != nil {
		return nil
	}
	for _, item := range rawItems {
		var r domain.CustomFilterRule
		if json.Unmarshal(item, &r) == nil && (strings.TrimSpace(r.ID) != "" || strings.TrimSpace(r.Name) != "") {
			rules = append(rules, r)
		}
	}
	return rules
}

// LoadSceneFilterRuleGroups 从数据库 systemconfig 读取指定场景（Search/Subscribe/BestVersion）的有序过滤规则组名称列表。
func LoadSceneFilterRuleGroups(ctx context.Context, database *db.DB, configKey string) []string {
	if database == nil || strings.TrimSpace(configKey) == "" {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, configKey)
	if err != nil || !ok || raw == nil {
		return nil
	}
	var names []string
	switch v := raw.(type) {
	case []string:
		names = v
	case []any:
		for _, it := range v {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				names = append(names, strings.TrimSpace(s))
			}
		}
	case string:
		for _, s := range strings.Split(v, ",") {
			if t := strings.TrimSpace(s); t != "" {
				names = append(names, t)
			}
		}
	default:
		if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &names)
		}
	}
	return names
}

// SyncAllSceneFilterRuleGroups 将搜索、订阅与洗版三套全局有序规则组同步加载至过滤引擎。
func SyncAllSceneFilterRuleGroups(ctx context.Context, database *db.DB, eng *filter.Engine) {
	if database == nil || eng == nil {
		return
	}
	eng.SetSceneRuleGroups("search", LoadSceneFilterRuleGroups(ctx, database, "SearchFilterRuleGroups"))
	eng.SetSceneRuleGroups("subscribe", LoadSceneFilterRuleGroups(ctx, database, "SubscribeFilterRuleGroups"))
	eng.SetSceneRuleGroups("best_version", LoadSceneFilterRuleGroups(ctx, database, "BestVersionFilterRuleGroups"))
}

// LoadExtModelConfig 从数据库 systemconfig 读取外置 TSLM v1/v2 网关配置（默认 mode=off 零额外延迟）。
func LoadExtModelConfig(ctx context.Context, database *db.DB) extmodel.Config {
	cfg := extmodel.Config{
		Mode:                extmodel.ModeOff,
		ConfidenceThreshold: 0.85,
		Timeout:             3 * time.Second,
		BatchSize:           32,
	}
	if database == nil {
		return cfg
	}
	raw, ok, err := database.GetConfig(ctx, "ExtModelConfig")
	if err != nil || !ok || raw == nil {
		return cfg
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return cfg
	}
	if ep, ok := m["endpoint"].(string); ok {
		cfg.Endpoint = strings.TrimSpace(ep)
	}
	if tok, ok := m["bearer_token"].(string); ok && tok != "" {
		cfg.BearerToken = tok
	} else if tok, ok := m["token"].(string); ok && tok != "" {
		cfg.BearerToken = tok
	}
	if mode, ok := m["mode"].(string); ok && strings.TrimSpace(mode) != "" {
		cfg.Mode = extmodel.Mode(strings.TrimSpace(mode))
	}
	if th, ok := m["confidence_threshold"].(float64); ok && th > 0 && th <= 1 {
		cfg.ConfidenceThreshold = th
	}
	var timeoutMs int64
	switch tv := m["timeout_ms"].(type) {
	case float64:
		timeoutMs = int64(tv)
	case int:
		timeoutMs = int64(tv)
	case int64:
		timeoutMs = tv
	case string:
		if parsed, perr := strconv.ParseInt(strings.TrimSpace(tv), 10, 64); perr == nil {
			timeoutMs = parsed
		}
	}
	if timeoutMs >= 200 && timeoutMs <= 30000 {
		cfg.Timeout = time.Duration(timeoutMs) * time.Millisecond
	}
	return cfg
}
