// Package cd2 封装 CloudDrive2 的 gRPC 数据面接口（文件列表、目录/文件操作、上传、空间与账号信息），
// 供 MoviePilot-Neo 的 115 通道把原本走 115 OpenAPI 的能力切换到 CD2；115 Cookie 直链解析不经过本包。
package cd2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115/cd2/cd2pb"
)

const (
	// DefaultAddr 是 CD2 gRPC 服务默认地址（host 网络端口 19798）。
	DefaultAddr = "127.0.0.1:19798"
	// DefaultRoot 是 115 OpenAPI 账号在 CD2 中的默认挂载路径。
	DefaultRoot = "/115open"
	// DefaultTimeout 是普通元数据 RPC 的默认超时。
	DefaultTimeout = 60 * time.Second
	// DefaultUploadWaitTimeout 是上传写入完成后等待云端真正落盘（拿到真实文件 ID）的默认等待上限。
	DefaultUploadWaitTimeout = 30 * time.Minute
	// uploadChunkSize 是 WriteToFile 单次写入的数据块大小。
	uploadChunkSize = 4 << 20
	// hashTypeSha1 对应 CloudDriveFile.HashType.Sha1。
	hashTypeSha1 = 2
)

// ErrNotFound 表示 CD2 云端路径不存在。
var ErrNotFound = errors.New("cd2: 云端路径不存在")

// ErrAlreadyExists 表示 CD2 云端路径已存在。
var ErrAlreadyExists = errors.New("cd2: 云端路径已存在")

// Config 是 CD2 gRPC 客户端配置。
type Config struct {
	// Addr 形如 127.0.0.1:19798。
	Addr string
	// Token 是 CD2 API 令牌（api_tokens.json 的 key），只通过 gRPC metadata 传递，绝不打印。
	Token string
	// Root 是云盘挂载根路径，默认 /115open。
	Root string
	// Timeout 是普通元数据 RPC 超时，默认 60s。
	Timeout time.Duration
	// UploadWaitTimeout 是上传完成后等待云端回写真实文件 ID 的默认上限。
	UploadWaitTimeout time.Duration
}

// Entry 是 CD2 返回的文件/目录元数据（Path 为相对于云盘根的路径，例如 /媒体库/xxx）。
type Entry struct {
	ID         string
	Name       string
	Path       string
	Size       int64
	IsDir      bool
	SHA1       string
	ModifyTime int64
}

// Space 是 CD2 云盘空间信息（字节）。
type Space struct {
	Total int64
	Used  int64
	Free  int64
}

// Membership 是 CD2 账号会员信息。
type Membership struct {
	Identity string
	Level    string
	Expire   time.Time
}

// Account 是 CD2 账号信息（含 115open 云账号名与会员等级）。
type Account struct {
	SystemUserName string
	CloudUserName  string
	CloudNickName  string
	Memberships    []Membership
}

// SystemInfo 是 CD2 服务状态。
type SystemInfo struct {
	IsLogin     bool
	UserName    string
	SystemReady bool
	HasError    bool
}

// Client 是 CD2 gRPC 客户端，按文件 ID 缓存云端路径以支持只带 file_id 的操作。
type Client struct {
	cfg  Config
	conn *grpc.ClientConn
	stub cd2pb.CloudDriveFileSrvClient

	mu       sync.RWMutex
	pathByID map[string]string
	idByPath map[string]string
	closed   bool
}

// New 创建 CD2 客户端。注意：grpc.NewClient 懒连接，首次 RPC 时才建立连接（断线会自动重连）。
func New(cfg Config) (*Client, error) {
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.Token == "" {
		return nil, errors.New("cd2: API token 为空，拒绝创建未鉴权客户端")
	}
	cfg.Root = normalizeRoot(cfg.Root)
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.UploadWaitTimeout <= 0 {
		cfg.UploadWaitTimeout = DefaultUploadWaitTimeout
	}
	conn, err := grpc.NewClient(cfg.Addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("cd2: 创建 gRPC 连接失败: %w", err)
	}
	return &Client{
		cfg:      cfg,
		conn:     conn,
		stub:     cd2pb.NewCloudDriveFileSrvClient(conn),
		pathByID: make(map[string]string),
		idByPath: make(map[string]string),
	}, nil
}

// Close 关闭底层 gRPC 连接（幂等）。
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	return c.conn.Close()
}

// Root 返回规范化后的云盘根路径。
func (c *Client) Root() string { return c.cfg.Root }

// Address 返回 CD2 地址。
func (c *Client) Address() string { return c.cfg.Addr }

// normalizeRoot 规范化云盘根路径（以 / 开头、无尾部 /）。
func normalizeRoot(root string) string {
	r := strings.TrimSpace(strings.ReplaceAll(root, "\\", "/"))
	r = "/" + strings.Trim(strings.TrimSpace(r), "/")
	if r == "/" || r == "" {
		return DefaultRoot
	}
	return r
}

// normalizeRel 将 Neo 云盘相对路径（如 /媒体库/x）规范为无首尾斜杠的相对路径；
// 根路径返回空串。
func normalizeRel(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	s = strings.Trim(s, "/")
	if s == "" {
		return ""
	}
	cleaned := path.Clean("/" + s)
	cleaned = strings.TrimPrefix(cleaned, "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// joinRel 在云盘相对路径下拼接单级名称，返回带前导 / 的相对路径。
func joinRel(parent, name string) string {
	parts := make([]string, 0, 2)
	if p := normalizeRel(parent); p != "" {
		parts = append(parts, p)
	}
	if n := strings.Trim(strings.TrimSpace(strings.ReplaceAll(name, "\\", "/")), "/"); n != "" {
		parts = append(parts, n)
	}
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

// parentRel 返回相对路径的父路径列表（/ 的父仍是 /）。
func parentRel(rel string) string {
	r := normalizeRel(rel)
	if r == "" {
		return "/"
	}
	dir := path.Dir("/" + r)
	if dir == "." || dir == "/" {
		return "/"
	}
	return dir
}

// fullPath 把 Neo 云盘相对路径转换为 CD2 绝对路径（带 Root 前缀）。
func (c *Client) fullPath(cloudPath string) string {
	rel := normalizeRel(cloudPath)
	root := strings.TrimRight(c.cfg.Root, "/")
	if rel == "" {
		return root
	}
	return root + "/" + rel
}

// relPath 把 CD2 绝对路径转换为 Neo 云盘相对路径（带前导 /）。
func (c *Client) relPath(full string) string {
	f := path.Clean("/" + strings.TrimSpace(strings.ReplaceAll(full, "\\", "/")))
	root := strings.TrimRight(c.cfg.Root, "/")
	if f == root {
		return "/"
	}
	if strings.HasPrefix(f, root+"/") {
		return "/" + strings.TrimPrefix(f, root+"/")
	}
	// CD2 返回路径不在挂载根下时原样保留（应为挂载根内部的路径）。
	return f
}

func (c *Client) authCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.cfg.Token), cancel
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.cfg.Token), func() {}
}

// uploadCtx 为上传流程准备带鉴权的上下文；调用方未设置 deadline 时使用 UploadWaitTimeout 兜底。
func (c *Client) uploadCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.UploadWaitTimeout)
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.cfg.Token), cancel
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.cfg.Token), func() {}
}

// mapError 把 gRPC 错误映射为包级错误（保留 NotFound/AlreadyExists 语义）。
func mapError(op string, err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.NotFound:
			return fmt.Errorf("%w: %s", ErrNotFound, st.Message())
		case codes.AlreadyExists:
			return fmt.Errorf("%w: %s", ErrAlreadyExists, st.Message())
		}
		return fmt.Errorf("cd2 %s: %s: %s", op, st.Code(), st.Message())
	}
	return fmt.Errorf("cd2 %s: %w", op, err)
}

func (c *Client) remember(e *Entry) {
	if e == nil || e.ID == "" || e.Path == "" {
		return
	}
	p := normalizePath(e.Path)
	c.mu.Lock()
	if old, ok := c.pathByID[e.ID]; ok && old != p && c.idByPath[old] == e.ID {
		delete(c.idByPath, old)
	}
	c.pathByID[e.ID] = p
	c.idByPath[p] = e.ID
	c.mu.Unlock()
}

func (c *Client) forgetID(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	if p, ok := c.pathByID[id]; ok {
		if c.idByPath[p] == id {
			delete(c.idByPath, p)
		}
		delete(c.pathByID, id)
	}
	c.mu.Unlock()
}

func (c *Client) updatePath(id, newPath string) {
	if id == "" || strings.TrimSpace(newPath) == "" {
		return
	}
	newPath = normalizePath(newPath)
	c.mu.Lock()
	if old, ok := c.pathByID[id]; ok && c.idByPath[old] == id {
		delete(c.idByPath, old)
	}
	c.pathByID[id] = newPath
	c.idByPath[newPath] = id
	c.mu.Unlock()
}

// PathByID 返回本客户端见过的 file_id 对应云盘路径。
func (c *Client) PathByID(id string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.pathByID[strings.TrimSpace(id)]
	return p, ok
}

// RememberPath 由上层显式回填 file_id 与云盘路径的映射（不触发网络请求）。
func (c *Client) RememberPath(id, cloudPath string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	full := normalizePath(cloudPath)
	c.mu.Lock()
	if old, ok := c.pathByID[id]; ok && old != full && c.idByPath[old] == id {
		delete(c.idByPath, old)
	}
	c.pathByID[id] = full
	c.idByPath[full] = id
	c.mu.Unlock()
}

// IDByPath 返回本客户端见过的云盘路径对应 file_id。
func (c *Client) IDByPath(cloudPath string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	id, ok := c.idByPath[normalizePath(cloudPath)]
	return id, ok
}

func (c *Client) entryFromPB(f *cd2pb.CloudDriveFile, fallbackRel string) *Entry {
	if f == nil {
		return nil
	}
	e := &Entry{
		ID:    strings.TrimSpace(f.GetId()),
		Name:  strings.TrimSpace(f.GetName()),
		Size:  f.GetSize(),
		IsDir: f.GetIsDirectory() || f.GetFileType() == cd2pb.CloudDriveFile_Directory,
	}
	if fp := strings.TrimSpace(f.GetFullPathName()); fp != "" {
		e.Path = c.relPath(fp)
	} else {
		e.Path = fallbackRel
	}
	if e.Path == "" {
		e.Path = "/"
	}
	if hashes := f.GetFileHashes(); len(hashes) > 0 {
		e.SHA1 = strings.ToUpper(strings.TrimSpace(hashes[hashTypeSha1]))
	}
	if wt := f.GetWriteTime(); wt != nil {
		e.ModifyTime = wt.AsTime().Unix()
	}
	return e
}

// SystemInfo 获取 CD2 服务状态（无需鉴权）。
func (c *Client) SystemInfo(ctx context.Context) (*SystemInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	info, err := c.stub.GetSystemInfo(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, mapError("GetSystemInfo", err)
	}
	return &SystemInfo{
		IsLogin:     info.GetIsLogin(),
		UserName:    info.GetUserName(),
		SystemReady: info.GetSystemReady(),
		HasError:    info.GetHasError(),
	}, nil
}

// List 列出云盘目录（cloudPath 为相对云盘根的路径）。
func (c *Client) List(ctx context.Context, cloudPath string) ([]Entry, error) {
	full := c.fullPath(cloudPath)
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	stream, err := c.stub.GetSubFiles(cctx, &cd2pb.ListSubFileRequest{Path: full})
	if err != nil {
		return nil, mapError("GetSubFiles", err)
	}
	var out []Entry
	for {
		reply, rerr := stream.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, mapError("GetSubFiles.recv", rerr)
		}
		for _, f := range reply.GetSubFiles() {
			fallback := joinRel(cloudPath, f.GetName())
			e := c.entryFromPB(f, fallback)
			if e == nil || e.ID == "" {
				continue
			}
			if e.Name == "" {
				e.Name = f.GetName()
			}
			c.remember(e)
			out = append(out, *e)
		}
	}
	return out, nil
}

// Stat 按云盘相对路径查询元数据；不存在返回 (nil, nil)。
func (c *Client) Stat(ctx context.Context, cloudPath string) (*Entry, error) {
	full := c.fullPath(cloudPath)
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	parent := path.Dir(full)
	name := path.Base(full)
	r, err := c.stub.FindFileByPath(cctx, &cd2pb.FindFileByPathRequest{ParentPath: parent, Path: name})
	if err != nil {
		if code := status.Code(err); code == codes.NotFound {
			return nil, nil
		}
		return nil, mapError("FindFileByPath", err)
	}
	e := c.entryFromPB(r, joinRel(cloudPath, ""))
	if e == nil || e.ID == "" {
		return nil, nil
	}
	if e.Name == "" {
		e.Name = path.Base(full)
	}
	e.Path = normalizePath(cloudPath)
	c.remember(e)
	return e, nil
}

func normalizePath(p string) string {
	r := normalizeRel(p)
	if r == "" {
		return "/"
	}
	return "/" + r
}

// CreateFolder 在 parentPath 下创建目录；已存在时返回已存在目录的元数据。
func (c *Client) CreateFolder(ctx context.Context, parentPath, name string) (*Entry, error) {
	fullParent := c.fullPath(parentPath)
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	r, err := c.stub.CreateFolder(cctx, &cd2pb.CreateFolderRequest{ParentPath: fullParent, FolderName: name})
	if err != nil {
		if status.Code(err) == codes.AlreadyExists {
			if e, serr := c.Stat(ctx, joinRel(parentPath, name)); serr == nil && e != nil {
				return e, nil
			}
		}
		return nil, mapError("CreateFolder", err)
	}
	e := c.entryFromPB(r, joinRel(parentPath, name))
	if e == nil || e.ID == "" {
		if e2, serr := c.Stat(ctx, joinRel(parentPath, name)); serr == nil && e2 != nil {
			return e2, nil
		}
		return nil, fmt.Errorf("cd2 CreateFolder: 未返回目录元数据 (%s)", name)
	}
	if e.Name == "" {
		e.Name = name
	}
	if e.Path == "" || e.Path == "/" {
		e.Path = joinRel(parentPath, name)
	}
	e.IsDir = true
	c.remember(e)
	return e, nil
}

// Rename 重命名云盘文件/目录。
func (c *Client) Rename(ctx context.Context, cloudPath, newName string) error {
	full := c.fullPath(cloudPath)
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	res, err := c.stub.RenameFile(cctx, &cd2pb.RenameFileRequest{
		TheFilePath: full,
		NewName:     newName,
	})
	if err != nil {
		return mapError("RenameFile", err)
	}
	if !res.GetSuccess() {
		return fmt.Errorf("cd2 RenameFile: %s", strings.TrimSpace(res.GetErrorMessage()))
	}
	rel := normalizePath(cloudPath)
	newRel := normalizePath(joinRel(parentRel(rel), newName))
	c.mu.Lock()
	if id, ok := c.idByPath[rel]; ok {
		delete(c.idByPath, rel)
		c.pathByID[id] = newRel
		c.idByPath[newRel] = id
	}
	c.mu.Unlock()
	return nil
}

// Move 把云盘路径列表移动到目标目录（destDir 为相对云盘根的目录路径）。
func (c *Client) Move(ctx context.Context, cloudPaths []string, destDir string) error {
	if len(cloudPaths) == 0 {
		return errors.New("cd2 Move: 空路径列表")
	}
	fulls := make([]string, 0, len(cloudPaths))
	for _, p := range cloudPaths {
		fulls = append(fulls, c.fullPath(p))
	}
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	res, err := c.stub.MoveFile(cctx, &cd2pb.MoveFileRequest{
		TheFilePaths: fulls,
		DestPath:     c.fullPath(destDir),
	})
	if err != nil {
		return mapError("MoveFile", err)
	}
	if !res.GetSuccess() {
		return fmt.Errorf("cd2 MoveFile: %s", strings.TrimSpace(res.GetErrorMessage()))
	}
	for _, p := range cloudPaths {
		rel := normalizePath(p)
		newRel := normalizePath(joinRel(destDir, path.Base(rel)))
		c.mu.Lock()
		if id, ok := c.idByPath[rel]; ok {
			delete(c.idByPath, rel)
			c.pathByID[id] = newRel
			c.idByPath[newRel] = id
		}
		c.mu.Unlock()
	}
	return nil
}

// Copy 把云盘路径列表复制到目标目录（destDir 为相对云盘根的目录路径）。
func (c *Client) Copy(ctx context.Context, cloudPaths []string, destDir string) error {
	if len(cloudPaths) == 0 {
		return errors.New("cd2 Copy: 空路径列表")
	}
	fulls := make([]string, 0, len(cloudPaths))
	for _, p := range cloudPaths {
		fulls = append(fulls, c.fullPath(p))
	}
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	res, err := c.stub.CopyFile(cctx, &cd2pb.CopyFileRequest{
		TheFilePaths: fulls,
		DestPath:     c.fullPath(destDir),
	})
	if err != nil {
		return mapError("CopyFile", err)
	}
	if !res.GetSuccess() {
		return fmt.Errorf("cd2 CopyFile: %s", strings.TrimSpace(res.GetErrorMessage()))
	}
	return nil
}

// Delete 把云盘路径列表移入 CD2 回收站。
func (c *Client) Delete(ctx context.Context, cloudPaths []string) error {
	if len(cloudPaths) == 0 {
		return errors.New("cd2 Delete: 空路径列表")
	}
	fulls := make([]string, 0, len(cloudPaths))
	for _, p := range cloudPaths {
		fulls = append(fulls, c.fullPath(p))
	}
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	res, err := c.stub.DeleteFiles(cctx, &cd2pb.MultiFileRequest{Path: fulls})
	if err != nil {
		return mapError("DeleteFiles", err)
	}
	if !res.GetSuccess() {
		return fmt.Errorf("cd2 DeleteFiles: %s", strings.TrimSpace(res.GetErrorMessage()))
	}
	for _, p := range cloudPaths {
		rel := normalizePath(p)
		c.mu.Lock()
		if id, ok := c.idByPath[rel]; ok {
			delete(c.idByPath, rel)
			delete(c.pathByID, id)
		}
		c.mu.Unlock()
	}
	return nil
}

// Space 查询云盘空间。
func (c *Client) Space(ctx context.Context) (*Space, error) {
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	r, err := c.stub.GetSpaceInfo(cctx, &cd2pb.FileRequest{Path: c.cfg.Root})
	if err != nil {
		return nil, mapError("GetSpaceInfo", err)
	}
	return &Space{Total: r.GetTotalSpace(), Used: r.GetUsedSpace(), Free: r.GetFreeSpace()}, nil
}

// Account 查询账号信息（CD2 登录用户、云 API 名称与会员等级）。
func (c *Client) Account(ctx context.Context) (*Account, error) {
	out := &Account{}
	if si, err := c.SystemInfo(ctx); err == nil && si != nil {
		out.SystemUserName = si.UserName
	}
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	if apis, err := c.stub.GetAllCloudApis(cctx, &emptypb.Empty{}); err == nil {
		for _, api := range apis.GetApis() {
			if api.GetReadOnly() {
				continue
			}
			if out.CloudUserName == "" {
				out.CloudUserName = strings.TrimSpace(api.GetUserName())
			}
			if out.CloudNickName == "" {
				out.CloudNickName = strings.TrimSpace(api.GetNickName())
			}
			if api.GetName() == "115open" || api.GetName() == "115" {
				out.CloudUserName = strings.TrimSpace(api.GetUserName())
				out.CloudNickName = strings.TrimSpace(api.GetNickName())
				break
			}
		}
	}
	if ms, err := c.stub.GetCloudMemberships(cctx, &cd2pb.FileRequest{Path: c.cfg.Root}); err == nil {
		for _, m := range ms.GetMemberships() {
			item := Membership{Identity: m.GetIdentity(), Level: m.GetLevel()}
			if ts := m.GetExpireTime(); ts != nil {
				item.Expire = ts.AsTime()
			}
			out.Memberships = append(out.Memberships, item)
		}
	}
	return out, nil
}

// Upload 把本地文件写入 CD2 云端路径（CreateFile → 分块 WriteToFile → closeFile），
// 并等待 CD2 回写真实云文件 ID（非临时的 "parentID/name" 形态）。
// onProgress 在每块写入确认后回调（uploaded, total）。
func (c *Client) Upload(ctx context.Context, localPath, cloudPath string, onProgress func(uploaded, total int64)) error {
	fi, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("cd2 Upload: 读取本地文件失败: %w", err)
	}
	if fi.IsDir() {
		return fmt.Errorf("cd2 Upload: 本地路径是目录: %s", localPath)
	}
	size := fi.Size()
	full := c.fullPath(cloudPath)
	parent := path.Dir(full)
	fileName := path.Base(full)

	cctx, cancel := c.uploadCtx(ctx)
	defer cancel()

	createCtx, createCancel := context.WithTimeout(cctx, 2*time.Minute)
	created, err := c.stub.CreateFile(createCtx, &cd2pb.CreateFileRequest{ParentPath: parent, FileName: fileName})
	createCancel()
	if err != nil {
		return mapError("CreateFile", err)
	}
	handle := created.GetFileHandle()
	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("cd2 Upload: 打开本地文件失败: %w", err)
	}
	defer f.Close()

	buf := make([]byte, uploadChunkSize)
	var offset int64
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			last := offset+int64(n) >= size
			wctx, wcancel := context.WithTimeout(cctx, 5*time.Minute)
			wr, werr := c.stub.WriteToFile(wctx, &cd2pb.WriteFileRequest{
				FileHandle: handle,
				StartPos:   uint64(offset),
				Length:     uint64(n),
				Buffer:     buf[:n],
				CloseFile:  last,
			})
			wcancel()
			if werr != nil {
				return mapError("WriteToFile", werr)
			}
			if got := int64(wr.GetBytesWritten()); got != int64(n) {
				return fmt.Errorf("cd2 WriteToFile: 写入字节数不一致，期望 %d 实际 %d", n, got)
			}
			offset += int64(n)
			if onProgress != nil {
				onProgress(offset, size)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return fmt.Errorf("cd2 Upload: 读取本地文件失败: %w", rerr)
		}
	}
	if size == 0 {
		wctx, wcancel := context.WithTimeout(cctx, 2*time.Minute)
		_, werr := c.stub.WriteToFile(wctx, &cd2pb.WriteFileRequest{
			FileHandle: handle,
			CloseFile:  true,
		})
		wcancel()
		if werr != nil {
			return mapError("WriteToFile(close empty)", werr)
		}
	}

	// 等待 CD2 完成向云盘的上传，并拿到真实云文件 ID（未完成前 id 形如 "<parentID>/<name>"）。
	waitCtx, waitCancel := c.uploadCtx(ctx)
	defer waitCancel()
	deadlineCtx := waitCtx
	interval := 500 * time.Millisecond
	lastListCheck := time.Time{}
	for {
		if e, serr := c.Stat(deadlineCtx, cloudPath); serr == nil && e != nil && e.ID != "" && !strings.Contains(e.ID, "/") && e.Size == size {
			c.remember(&Entry{ID: e.ID, Name: fileName, Path: normalizePath(cloudPath)})
			return nil
		}
		if time.Since(lastListCheck) >= 3*time.Second {
			lastListCheck = time.Now()
			if uerr := c.checkUploadError(deadlineCtx, full); uerr != nil {
				return uerr
			}
		}
		select {
		case <-deadlineCtx.Done():
			return fmt.Errorf("cd2 Upload: 等待云端完成上传超时: %s (%w)", fileName, deadlineCtx.Err())
		case <-time.After(interval):
		}
		if interval < 2*time.Second {
			interval += 250 * time.Millisecond
		}
	}
}

// checkUploadError 检查上传任务列表中目标文件是否进入 Error/FatalError 状态。
func (c *Client) checkUploadError(ctx context.Context, fullDestPath string) error {
	lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	reqCtx := metadata.AppendToOutgoingContext(lctx, "authorization", "Bearer "+c.cfg.Token)
	res, err := c.stub.GetUploadFileList(reqCtx, &cd2pb.GetUploadFileListRequest{
		GetAll:       false,
		ItemsPerPage: 200,
		PageNumber:   0,
	})
	if err != nil {
		// 上传列表查询失败不影响主流程：继续依赖 Stat 轮询。
		return nil
	}
	for _, u := range res.GetUploadFiles() {
		if strings.TrimSpace(u.GetDestPath()) != fullDestPath {
			continue
		}
		if st := u.GetStatusEnum(); st == cd2pb.UploadFileInfo_Error || st == cd2pb.UploadFileInfo_FatalError {
			return fmt.Errorf("cd2 Upload: 上传失败 (%s): %s", u.GetStatus(), strings.TrimSpace(u.GetErrorMessage()))
		}
	}
	return nil
}

// DownloadURLPathInfo 是 CD2 GetDownloadUrlPath 返回的下载地址信息。
// direct=false 时 Path 为 CD2 HTTP 静态下载路径（含 {SCHEME}/{HOST} 占位符），
// 由上层替换为真实地址后作为 302/STRM 直链使用；DirectURL 为云盘直链（可能绑定 UA）。
type DownloadURLPathInfo struct {
	Path      string
	DirectURL string
	UserAgent string
	ExpiresIn uint64
	Headers   map[string]string
}

// DownloadURLPath 获取文件的下载地址信息（get_direct_url=false 时返回 CD2 HTTP static 路径）。
func (c *Client) DownloadURLPath(ctx context.Context, cloudPath string, direct bool) (*DownloadURLPathInfo, error) {
	full := c.fullPath(cloudPath)
	cctx, cancel := c.authCtx(ctx)
	defer cancel()
	r, err := c.stub.GetDownloadUrlPath(cctx, &cd2pb.GetDownloadUrlPathRequest{
		Path:         full,
		GetDirectUrl: direct,
	})
	if err != nil {
		return nil, mapError("GetDownloadUrlPath", err)
	}
	return &DownloadURLPathInfo{
		Path:      strings.TrimSpace(r.GetDownloadUrlPath()),
		DirectURL: strings.TrimSpace(r.GetDirectUrl()),
		UserAgent: strings.TrimSpace(r.GetUserAgent()),
		ExpiresIn: r.GetExpiresIn(),
		Headers:   r.GetAdditionalHeaders(),
	}, nil
}

// BuildDownloadURL 把 GetDownloadUrlPath 返回的 downloadUrlPath（可能含 {SCHEME}/{HOST} 占位符）
// 补全为可访问的 CD2 HTTP 地址。
func BuildDownloadURL(addr, raw string) string {
	a := strings.TrimSpace(addr)
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	u = strings.ReplaceAll(u, "{SCHEME}", "http")
	u = strings.ReplaceAll(u, "{HOST}", a)
	if strings.HasPrefix(u, "/") {
		return "http://" + a + u
	}
	if !strings.Contains(u, "://") {
		return "http://" + a + "/" + u
	}
	return u
}
