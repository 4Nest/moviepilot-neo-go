package cloudguangya

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CalculateFileMD5 流式计算本地文件 MD5（小写十六进制）。
func CalculateFileMD5(localPath string) (string, int64, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if info.IsDir() {
		return "", 0, errors.New("不能上传目录")
	}
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), info.Size(), nil
}

// CalculateCID 计算迅雷系 CID 指纹（<=60 KiB 全文件 SHA1，否则取首/1/3/尾三段各 20 KiB 拼接 SHA1，大写十六进制）。
func CalculateCID(localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	const sampleSize int64 = 0x5000 // 20 KiB
	h := sha1.New()
	if info.Size() <= 3*sampleSize {
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	} else {
		for _, off := range []int64{0, info.Size() / 3, info.Size() - sampleSize} {
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				return "", err
			}
			if _, err := io.CopyN(h, f, sampleSize); err != nil {
				return "", err
			}
		}
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

// CalculateGCID 计算迅雷系 GCID 分块树 SHA1 指纹（大写十六进制）。
func CalculateGCID(localPath string) (string, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return "", err
	}
	chunkSize := int64(262144) // 256 KiB
	switch {
	case info.Size() <= 0x8000000: // <= 128 MiB
	case info.Size() <= 0x10000000: // <= 256 MiB
		chunkSize = 524288
	case info.Size() <= 0x20000000: // <= 512 MiB
		chunkSize = 1048576
	default:
		chunkSize = 2097152
	}
	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, chunkSize)
	var hashes []byte
	for {
		n, rerr := io.ReadFull(f, buf)
		if rerr == io.EOF {
			break
		}
		if rerr != nil && rerr != io.ErrUnexpectedEOF {
			return "", rerr
		}
		sum := sha1.Sum(buf[:n])
		hashes = append(hashes, sum[:]...)
		if rerr == io.ErrUnexpectedEOF {
			break
		}
	}
	final := sha1.Sum(hashes)
	return strings.ToUpper(hex.EncodeToString(final[:])), nil
}

type uploadTokenData struct {
	TaskID          string `json:"taskId"`
	ObjectPath      string `json:"objectPath"`
	BucketName      string `json:"bucketName"`
	EndPoint        string `json:"endPoint"`
	FullEndPoint    string `json:"fullEndPoint"`
	AccessKeyID     string `json:"accessKeyID"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	Creds           struct {
		AccessKeyID     string `json:"accessKeyID"`
		SecretAccessKey string `json:"secretAccessKey"`
		SessionToken    string `json:"sessionToken"`
	} `json:"creds"`
	AlreadyDone bool `json:"-"`
}

func isUploadAlreadyDoneMsg(msg string) bool {
	m := strings.TrimSpace(msg)
	if m == "" {
		return false
	}
	return strings.EqualFold(m, "上传已完成") ||
		strings.EqualFold(m, "upload completed") ||
		strings.EqualFold(m, "already uploaded") ||
		strings.EqualFold(m, "秒传成功")
}

func (c *Client) requestUploadToken(ctx context.Context, parentID, fileName string, fileSize int64, md5sum string) (*uploadTokenData, int, error) {
	resPayload := map[string]any{
		"fileSize": fileSize,
	}
	if md5sum != "" {
		resPayload["md5"] = md5sum
	}
	var resp struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data uploadTokenData `json:"data"`
	}
	if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/get_res_center_token", map[string]any{
		"capacity": 2,
		"name":     fileName,
		"parentId": parentID,
		"res":      resPayload,
	}, &resp); err != nil {
		return nil, 0, err
	}
	msg := strings.TrimSpace(resp.Msg)
	alreadyDone := resp.Code == 156 || (resp.Code == 0 && isUploadAlreadyDoneMsg(msg))
	if !alreadyDone && !isBizSuccess(resp.Code, msg) {
		return nil, resp.Code, fmt.Errorf("申请光鸭上传令牌失败 (code=%d): %s", resp.Code, msg)
	}
	if strings.TrimSpace(resp.Data.TaskID) == "" {
		return nil, resp.Code, errors.New("光鸭上传令牌缺少 taskId")
	}
	if alreadyDone {
		resp.Data.AlreadyDone = true
	}
	if resp.Data.AccessKeyID == "" {
		resp.Data.AccessKeyID = resp.Data.Creds.AccessKeyID
	}
	if resp.Data.SecretAccessKey == "" {
		resp.Data.SecretAccessKey = resp.Data.Creds.SecretAccessKey
	}
	if resp.Data.SessionToken == "" {
		resp.Data.SessionToken = resp.Data.Creds.SessionToken
	}
	if strings.TrimSpace(resp.Data.EndPoint) == "" {
		resp.Data.EndPoint = strings.TrimSpace(resp.Data.FullEndPoint)
	}
	return &resp.Data, resp.Code, nil
}

// checkCanFlashUpload 调用 /userres/v1/check_can_flash_upload 执行迅雷系 GCID + CID 二次秒传探测。
// 仅在业务成功且 canFlashUpload == true 且返回非空 fileId 时判秒传命中；网络/鉴权/取消/服务端错误原样向上透传。
func (c *Client) checkCanFlashUpload(ctx context.Context, taskID, gcid, cid string) (hit bool, fileID string, err error) {
	if taskID == "" || gcid == "" || cid == "" {
		return false, "", nil
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			CanFlashUpload bool   `json:"canFlashUpload"`
			FileID         string `json:"fileId"`
			FileInfo       *struct {
				FileID string `json:"fileId"`
			} `json:"fileInfo"`
		} `json:"data"`
	}
	if err := c.postAPI(ctx, "/userres/v1/check_can_flash_upload", map[string]any{
		"taskId": taskID,
		"gcid":   gcid,
		"cid":    cid,
	}, &resp); err != nil {
		return false, "", err
	}
	msg := strings.TrimSpace(resp.Msg)
	bizOK := resp.Code == 156 || isBizSuccess(resp.Code, msg) || (resp.Code == 0 && isUploadAlreadyDoneMsg(msg))
	if !bizOK {
		return false, "", nil
	}
	fid := strings.TrimSpace(resp.Data.FileID)
	if fid == "" && resp.Data.FileInfo != nil {
		fid = strings.TrimSpace(resp.Data.FileInfo.FileID)
	}
	if resp.Data.CanFlashUpload && fid != "" {
		return true, fid, nil
	}
	return false, "", nil
}

func (c *Client) waitUploadTaskFileID(ctx context.Context, taskID string) (string, error) {
	const (
		maxTry   = 300
		interval = 1 * time.Second
	)
	for i := 0; i < maxTry; i++ {
		var resp struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				FileID   string `json:"fileId"`
				FileInfo *struct {
					FileID string `json:"fileId"`
				} `json:"fileInfo"`
			} `json:"data"`
		}
		if err := c.postAPI(ctx, "/nd.bizuserres.s/v1/file/get_info_by_task_id", map[string]any{
			"taskId": taskID,
		}, &resp); err != nil {
			return "", err
		}
		fid := strings.TrimSpace(resp.Data.FileID)
		if fid == "" && resp.Data.FileInfo != nil {
			fid = strings.TrimSpace(resp.Data.FileInfo.FileID)
		}
		switch resp.Code {
		case 0, 156:
			if fid != "" && (isSuccessMsg(resp.Msg) || isUploadAlreadyDoneMsg(resp.Msg)) {
				return fid, nil
			}
		case 145, 146, 147, 155, 163:
			// 上传/校验/落盘处理中
		default:
			return "", fmt.Errorf("光鸭上传入库失败 (code=%d): %s", resp.Code, strings.TrimSpace(resp.Msg))
		}
		if i == maxTry-1 {
			break
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", fmt.Errorf("光鸭上传任务 %s 等待入库超时", taskID)
}

const (
	ossMaxParts                  = 10000
	ossTargetParts               = 9500
	ossMaxPartSize               = int64(5) * 1024 * 1024 * 1024 // 5 GiB
	defaultAbortMultipartTimeout = 15 * time.Second
)

func calcUploadPartSize(size int64) int64 {
	const (
		mb = int64(1024 * 1024)
		gb = int64(1024 * 1024 * 1024)
	)
	var base int64
	switch {
	case size <= 100*mb:
		base = 1 * mb
	case size <= 16*gb:
		base = 2 * mb
	case size <= 32*gb:
		base = 4 * mb
	default:
		base = 8 * mb
	}
	if size <= 0 {
		return base
	}
	// 动态按 <=9500 片留余量放大并向上对齐 MiB，确保严格不超过阿里云 OSS 10,000 分片硬上限，且单片 <=5 GiB
	minForTarget := (size + ossTargetParts - 1) / ossTargetParts
	minForTarget = ((minForTarget + mb - 1) / mb) * mb
	partSize := base
	if minForTarget > partSize {
		partSize = minForTarget
	}
	if partSize > ossMaxPartSize {
		partSize = ossMaxPartSize
	}
	return partSize
}

func abortMultipartWithTimeout(oc *ossClient, objectKey, uploadID string) {
	abortCtx, cancel := context.WithTimeout(context.Background(), defaultAbortMultipartTimeout)
	defer cancel()
	oc.abortMultipart(abortCtx, objectKey, uploadID)
}

// UploadWithOptions 将本地文件上传至光鸭云盘目标目录：
//  1. 优先尝试 MD5 秒传（get_res_center_token 命中 code=156）；
//  2. 未命中时自动探测迅雷系 GCID/CID 二次秒传（check_can_flash_upload）；
//  3. 两路均未命中时：若 RapidOnly=true 返回 ErrRapidUploadMiss，否则走纯 Go 阿里云 OSS STS 分片上传。
func (c *Client) UploadWithOptions(ctx context.Context, parent FileItem, localPath, fileName string, opts UploadOptions) (*UploadResult, error) {
	if c == nil || !c.HasAuth() {
		return nil, ErrNotConfigured
	}
	cleanName := strings.TrimSpace(filepath.Base(strings.TrimSpace(fileName)))
	if cleanName == "" || cleanName == "." || cleanName == "/" {
		cleanName = filepath.Base(localPath)
	}

	md5sum, fileSize, err := CalculateFileMD5(localPath)
	if err != nil {
		return nil, fmt.Errorf("计算本地文件 MD5 失败: %w", err)
	}

	tokenData, code, err := c.requestUploadToken(ctx, parent.FileID, cleanName, fileSize, md5sum)
	if err != nil {
		return nil, err
	}
	taskID := strings.TrimSpace(tokenData.TaskID)

	// 1. MD5 秒传命中
	if code == 156 || tokenData.AlreadyDone {
		fid, werr := c.waitUploadTaskFileID(ctx, taskID)
		if werr != nil {
			return nil, werr
		}
		if opts.OnProgress != nil {
			opts.OnProgress(fileSize, fileSize)
		}
		c.invalidateParentCache(parent.FileID, parent.Path)
		return &UploadResult{
			FileID:   fid,
			FileName: cleanName,
			Size:     fileSize,
			MD5:      md5sum,
			Rapid:    true,
			RapidBy:  "md5",
		}, nil
	}

	// 2. 迅雷 GCID + CID 二次秒传探测（非空文件）
	var gcid string
	if fileSize > 0 {
		if g, gerr := CalculateGCID(localPath); gerr == nil && g != "" {
			gcid = g
			if cid, cerr := CalculateCID(localPath); cerr == nil && cid != "" {
				hit, immediateFID, ferr := c.checkCanFlashUpload(ctx, taskID, gcid, cid)
				if ferr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, ferr
				}
				if hit {
					fid := immediateFID
					if fid == "" {
						var werr error
						fid, werr = c.waitUploadTaskFileID(ctx, taskID)
						if werr != nil {
							return nil, werr
						}
					}
					if opts.OnProgress != nil {
						opts.OnProgress(fileSize, fileSize)
					}
					c.invalidateParentCache(parent.FileID, parent.Path)
					return &UploadResult{
						FileID:   fid,
						FileName: cleanName,
						Size:     fileSize,
						MD5:      md5sum,
						GCID:     gcid,
						Rapid:    true,
						RapidBy:  "gcid",
					}, nil
				}
			}
		}
	}

	// 仅秒传模式下未命中两路秒传，立即止损不消耗上行带宽
	if opts.RapidOnly {
		return nil, ErrRapidUploadMiss
	}

	// 3. 纯 Go 阿里云 OSS 分片上传
	if tokenData.ObjectPath == "" || tokenData.BucketName == "" || tokenData.EndPoint == "" ||
		tokenData.AccessKeyID == "" || tokenData.SecretAccessKey == "" {
		return nil, errors.New("光鸭上传令牌缺少 OSS 临时凭证，无法执行分片上传")
	}
	oc, err := newOSSClient(ossCredentials{
		Endpoint:        tokenData.EndPoint,
		Bucket:          tokenData.BucketName,
		ObjectKey:       tokenData.ObjectPath,
		AccessKeyID:     tokenData.AccessKeyID,
		AccessKeySecret: tokenData.SecretAccessKey,
		SecurityToken:   tokenData.SessionToken,
	}, c.uploadHTTPClient, c.allowAnyHost)
	if err != nil {
		return nil, err
	}

	if fileSize == 0 {
		if err := oc.putEmptyObject(ctx, tokenData.ObjectPath); err != nil {
			return nil, fmt.Errorf("光鸭上传空文件失败: %w", err)
		}
	} else {
		if err := c.multipartUploadLocalFile(ctx, oc, tokenData.ObjectPath, localPath, fileSize, opts.OnProgress); err != nil {
			return nil, err
		}
	}

	fid, err := c.waitUploadTaskFileID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if opts.OnProgress != nil {
		opts.OnProgress(fileSize, fileSize)
	}
	c.invalidateParentCache(parent.FileID, parent.Path)
	return &UploadResult{
		FileID:   fid,
		FileName: cleanName,
		Size:     fileSize,
		MD5:      md5sum,
		GCID:     gcid,
		Rapid:    false,
	}, nil
}

func (c *Client) multipartUploadLocalFile(
	ctx context.Context,
	oc *ossClient,
	objectKey, localPath string,
	totalSize int64,
	onProgress func(uploaded, total int64),
) error {
	partSize := calcUploadPartSize(totalSize)
	partCount64 := (totalSize + partSize - 1) / partSize
	if partCount64 > ossMaxParts {
		return fmt.Errorf("文件体积 %d 字节超出光鸭 OSS 最大分片数限制 (%d)", totalSize, ossMaxParts)
	}
	partCount := int(partCount64)

	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	uploadID, err := oc.initiateMultipart(ctx, objectKey)
	if err != nil {
		return fmt.Errorf("初始化光鸭 OSS 分片上传失败: %w", err)
	}

	parts := make([]ossPart, 0, partCount)
	var uploaded int64

	for i := 0; i < partCount; i++ {
		if err := ctx.Err(); err != nil {
			abortMultipartWithTimeout(oc, objectKey, uploadID)
			return err
		}
		offset := int64(i) * partSize
		length := partSize
		if remain := totalSize - offset; length > remain {
			length = remain
		}

		var part ossPart
		var partErr error
		for attempt := 0; attempt < 3; attempt++ {
			sr := io.NewSectionReader(f, offset, length)
			part, partErr = oc.uploadPart(ctx, objectKey, uploadID, i+1, sr, length)
			if partErr == nil {
				break
			}
			if ctx.Err() != nil {
				break
			}
			var oe *ossError
			if errors.As(partErr, &oe) && oe.Status >= 400 && oe.Status < 500 &&
				oe.Status != 408 && oe.Status != 429 {
				break
			}
			backoff := time.Duration(attempt+1) * time.Second
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				abortMultipartWithTimeout(oc, objectKey, uploadID)
				return ctx.Err()
			case <-timer.C:
			}
		}
		if partErr != nil {
			abortMultipartWithTimeout(oc, objectKey, uploadID)
			return fmt.Errorf("上传光鸭 OSS 分片 %d/%d 失败: %w", i+1, partCount, partErr)
		}
		parts = append(parts, part)
		uploaded += length
		if onProgress != nil {
			onProgress(uploaded, totalSize)
		}
	}

	if err := oc.completeMultipart(ctx, objectKey, uploadID, parts); err != nil {
		abortMultipartWithTimeout(oc, objectKey, uploadID)
		return fmt.Errorf("完成光鸭 OSS 分片合并失败: %w", err)
	}
	return nil
}
