package cloud115

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	cd2 "github.com/4Nest/moviepilot-neo-go/internal/cloud115/cd2"
)

// CD2Entry 是 CD2 返回的文件/目录条目（Path 为相对云盘根的 Neo 云盘路径）。
type CD2Entry struct {
	ID         string
	Name       string
	Path       string
	Size       int64
	IsDir      bool
	SHA1       string
	ModifyTime int64
}

// CD2Space 是 CD2 云盘空间信息（字节）。
type CD2Space struct {
	Total int64
	Used  int64
	Free  int64
}

// CD2Membership 是 CD2 侧云盘会员信息。
type CD2Membership struct {
	Identity string
	Level    string
	Expire   int64
}

// CD2Account 是 CD2 账号与云盘账号信息。
type CD2Account struct {
	SystemUserName string
	CloudUserName  string
	CloudNickName  string
	Memberships    []CD2Membership
}

// CD2 直链模式取值。
const (
	// CD2DirectLinkCookie：直链由 115 Cookie 通道签发（115 CDN 直连，播放流量不经 NAS，外网播放必须用这个）。
	CD2DirectLinkCookie = "cookie"
	// CD2DirectLinkStatic：直链走 CD2 HTTP static（流量经 NAS 上的 CD2 中转，只适合内网或想省 115 取链调用时）。
	CD2DirectLinkStatic = "cd2"
)

// NormalizeCD2DirectLink 归一化直链模式，缺省/未知值回退 115 CDN 直链。
func NormalizeCD2DirectLink(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "cd2", "static", "cd2_static", "http_static":
		return CD2DirectLinkStatic
	default:
		return CD2DirectLinkCookie
	}
}

// CD2Config 配置 CloudDrive2 gRPC 通道。
// 启用后：115 原本走 OpenAPI 的能力（目录/查项/建档/改名/移动/删除/复制）改由 CD2 执行；
// 上传/秒传与账号容量仍走 115 Cookie；直链默认走 115 Cookie 的 CDN 直链（外网播放不经过 NAS 上行），
// 只有 DirectLink=CD2DirectLinkStatic 时才改走 CD2 HTTP static（流量经 NAS）。
type CD2Config struct {
	Enabled    bool   `json:"enabled,omitempty"`
	Addr       string `json:"addr,omitempty"`
	Token      string `json:"token,omitempty"`
	Root       string `json:"root,omitempty"`
	DirectLink string `json:"direct_link,omitempty"`
}

// CD2Backend 是 115 客户端内部使用的 CD2 数据面窄接口（便于单测注入假实现）。
type CD2Backend interface {
	List(ctx context.Context, cloudPath string) ([]CD2Entry, error)
	Stat(ctx context.Context, cloudPath string) (*CD2Entry, error)
	CreateFolder(ctx context.Context, parentPath, name string) (*CD2Entry, error)
	Rename(ctx context.Context, cloudPath, newName string) error
	Move(ctx context.Context, cloudPaths []string, destDir string) error
	Copy(ctx context.Context, cloudPaths []string, destDir string) error
	Delete(ctx context.Context, cloudPaths []string) error
	// DirectURL 返回该云盘路径经 CD2 HTTP static 站点的可播放直链（含过期时间与附加请求头）。
	DirectURL(ctx context.Context, cloudPath string) (string, time.Time, map[string]string, error)
	PathByID(id string) (string, bool)
	RememberPath(id, cloudPath string)
	Close() error
}

// cd2BackendAdapter 把 cd2.Client 适配为 CD2Backend。
type cd2BackendAdapter struct {
	client *cd2.Client
}

func (a *cd2BackendAdapter) List(ctx context.Context, cloudPath string) ([]CD2Entry, error) {
	entries, err := a.client.List(ctx, cloudPath)
	if err != nil {
		return nil, err
	}
	out := make([]CD2Entry, 0, len(entries))
	for _, e := range entries {
		out = append(out, CD2Entry{
			ID: e.ID, Name: e.Name, Path: e.Path,
			Size: e.Size, IsDir: e.IsDir, SHA1: e.SHA1, ModifyTime: e.ModifyTime,
		})
	}
	return out, nil
}

func (a *cd2BackendAdapter) Stat(ctx context.Context, cloudPath string) (*CD2Entry, error) {
	e, err := a.client.Stat(ctx, cloudPath)
	if err != nil || e == nil {
		return nil, err
	}
	return &CD2Entry{ID: e.ID, Name: e.Name, Path: e.Path, Size: e.Size, IsDir: e.IsDir, SHA1: e.SHA1, ModifyTime: e.ModifyTime}, nil
}

func (a *cd2BackendAdapter) CreateFolder(ctx context.Context, parentPath, name string) (*CD2Entry, error) {
	e, err := a.client.CreateFolder(ctx, parentPath, name)
	if err != nil || e == nil {
		return nil, err
	}
	return &CD2Entry{ID: e.ID, Name: e.Name, Path: e.Path, Size: e.Size, IsDir: true, ModifyTime: e.ModifyTime}, nil
}

func (a *cd2BackendAdapter) Rename(ctx context.Context, cloudPath, newName string) error {
	return a.client.Rename(ctx, cloudPath, newName)
}

func (a *cd2BackendAdapter) Move(ctx context.Context, cloudPaths []string, destDir string) error {
	return a.client.Move(ctx, cloudPaths, destDir)
}

func (a *cd2BackendAdapter) Copy(ctx context.Context, cloudPaths []string, destDir string) error {
	return a.client.Copy(ctx, cloudPaths, destDir)
}

func (a *cd2BackendAdapter) Delete(ctx context.Context, cloudPaths []string) error {
	return a.client.Delete(ctx, cloudPaths)
}

func (a *cd2BackendAdapter) DirectURL(ctx context.Context, cloudPath string) (string, time.Time, map[string]string, error) {
	info, err := a.client.DownloadURLPath(ctx, cloudPath, false)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	raw := strings.TrimSpace(info.Path)
	if raw == "" {
		return "", time.Time{}, nil, errors.New("cd2: 下载地址为空")
	}
	raw = cd2.BuildDownloadURL(a.client.Address(), raw)
	exp := time.Now().Add(30 * time.Minute)
	if info.ExpiresIn > 0 {
		exp = time.Now().Add(time.Duration(info.ExpiresIn) * time.Second)
	}
	headers := make(map[string]string, len(info.Headers))
	for k, v := range info.Headers {
		headers[k] = v
	}
	return raw, exp, headers, nil
}

func (a *cd2BackendAdapter) PathByID(id string) (string, bool) {
	return a.client.PathByID(id)
}

func (a *cd2BackendAdapter) RememberPath(id, cloudPath string) {
	a.client.RememberPath(id, cloudPath)
}

func (a *cd2BackendAdapter) Close() error {
	return a.client.Close()
}

// newCD2Backend 构建 CD2 后端；未启用返回 (nil, nil)，缺少必要参数或初始化失败返回 (nil, err)。
func newCD2Backend(cfg CD2Config) (CD2Backend, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		return nil, errors.New("cd2 通道已启用但 U115_CD2_ADDR 为空")
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("cd2 通道已启用但 U115_CD2_TOKEN 为空")
	}
	cli, err := cd2.New(cd2.Config{
		Addr:  addr,
		Token: cfg.Token,
		Root:  cfg.Root,
	})
	if err != nil {
		return nil, err
	}
	return &cd2BackendAdapter{client: cli}, nil
}

// UpdateCD2 热更新 CD2 通道配置（Token 不写日志）。禁用时关闭旧连接。
func (c *Client) UpdateCD2(cfg CD2Config) {
	if c == nil {
		return
	}
	cfg.DirectLink = NormalizeCD2DirectLink(cfg.DirectLink)
	c.cd2Mu.RLock()
	sameState := c.cd2Config == cfg && c.cd2Err == nil &&
		((cfg.Enabled && c.cd2 != nil) || (!cfg.Enabled && c.cd2 == nil))
	c.cd2Mu.RUnlock()
	if sameState {
		return
	}
	backend, err := newCD2Backend(cfg)
	c.cd2Mu.Lock()
	old := c.cd2
	c.cd2 = backend
	c.cd2Err = err
	c.cd2Config = cfg
	c.cd2Mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	logger := c.Logger()
	if err != nil {
		if logger != nil {
			logger.WarnContext(context.Background(), "115 CD2 通道不可用："+err.Error())
		}
		return
	}
	if backend != nil && logger != nil {
		logger.InfoContext(context.Background(), "115 CD2 通道已启用（OpenAPI 能力改走 CloudDrive2，Cookie 直链保持不变）",
			"addr", strings.TrimSpace(cfg.Addr), "root", strings.TrimSpace(cfg.Root))
	}
}

// CD2Enabled 判断 CD2 通道是否已启用且初始化成功。
func (c *Client) CD2Enabled() bool {
	if c == nil {
		return false
	}
	c.cd2Mu.RLock()
	defer c.cd2Mu.RUnlock()
	return c.cd2 != nil
}

// cd2DirectLinkStatic 返回当前直链是否走 CD2 HTTP static（经 NAS 中转）；默认 false 表示 115 CDN 直连。
func (c *Client) cd2DirectLinkStatic() bool {
	if c == nil {
		return false
	}
	c.cd2Mu.RLock()
	defer c.cd2Mu.RUnlock()
	return c.cd2 != nil && NormalizeCD2DirectLink(c.cd2Config.DirectLink) == CD2DirectLinkStatic
}

// cd2Backend 返回当前 CD2 后端；未启用返回 (nil, nil)，启用但初始化失败返回 (nil, err)。
func (c *Client) cd2Backend() (CD2Backend, error) {
	if c == nil {
		return nil, nil
	}
	c.cd2Mu.RLock()
	defer c.cd2Mu.RUnlock()
	return c.cd2, c.cd2Err
}

// resolveCD2PathByID 将 file_id 解析为云盘路径：优先用调用方给的提示路径，其次内存索引，最后由上层 DB 回调兜底。
func (c *Client) resolveCD2PathByID(ctx context.Context, backend CD2Backend, fileID, hintPath string) (string, error) {
	fid := strings.TrimSpace(fileID)
	if fid == "" || fid == "0" {
		return "/", nil
	}
	if p := normalizeCloudPath(hintPath, false); strings.TrimSpace(hintPath) != "" {
		return p, nil
	}
	if backend != nil {
		if p, ok := backend.PathByID(fid); ok && p != "" {
			return p, nil
		}
	}
	if c.cfg.ResolveCloudPathByID != nil {
		if p, err := c.cfg.ResolveCloudPathByID(ctx, fid); err == nil && strings.TrimSpace(p) != "" {
			p = normalizeCloudPath(p, false)
			if backend != nil {
				backend.RememberPath(fid, p)
			}
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: 无法定位 file_id=%s 对应的云盘路径", ErrNotFound, fid)
}

// cd2EntryToFileItem 把 CD2 条目映射为 FileItem（PickCode 由 Cookie 直链链路按需补全，CD2 不提供）。
func cd2EntryToFileItem(storage, parentCID, dirPath string, e CD2Entry) FileItem {
	name := strings.TrimSpace(e.Name)
	p := normalizeCloudPath(e.Path, e.IsDir)
	if p == "/" && name != "" {
		p = normalizeCloudPath(strings.TrimSuffix(dirPath, "/")+"/"+name, e.IsDir)
	}
	ext := ""
	if !e.IsDir {
		ext = strings.TrimPrefix(path.Ext(name), ".")
	}
	return FileItem{
		Storage:    storage,
		FileID:     strings.TrimSpace(e.ID),
		ParentCID:  strings.TrimSpace(parentCID),
		Name:       name,
		Path:       p,
		Size:       e.Size,
		SHA1:       strings.ToUpper(strings.TrimSpace(e.SHA1)),
		IsDir:      e.IsDir,
		Extension:  ext,
		ModifyTime: e.ModifyTime,
	}
}
