package cloud139

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloudkit"
)

const (
	defaultPartSize   int64 = 100 << 20 // 100 MiB
	largePartSize     int64 = 512 << 20 // >30 GiB 使用 512 MiB
	largeFileCutoff   int64 = 30 << 30
	maxPartCount            = 10000
	partBatchSize           = 100
)

// UploadWithOptions 将本地文件上传至移动云盘指定目录，原生支持 SHA256 秒传、RapidOnly 探测与分片流式进度上报。
func (c *Client) UploadWithOptions(ctx context.Context, parent FileItem, localPath, fileName string, opts UploadOptions) (*UploadResult, error) {
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	if cred.Mode == ModePersonalOld {
		return nil, ErrUnsupportedMode
	}

	fi, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("cloud139: 无法读取本地源文件: %w", err)
	}
	if fi.IsDir() {
		return nil, errors.New("cloud139: 仅支持上传单个文件")
	}
	totalSize := fi.Size()
	targetName := strings.TrimSpace(fileName)
	if targetName == "" {
		targetName = fi.Name()
	}

	// 1. 流式计算全文件 SHA256（优先命中 FileDigestCache，消除重试/二次整理重复扫盘）
	var fileSHA256 string
	if c.digestCache != nil {
		dig, derr := c.digestCache.GetOrCompute(ctx, localPath, cloudkit.DigestSHA256, func(done, total int64) {
			if opts.OnProgressEvent != nil {
				pct := 0.0
				if total > 0 {
					pct = float64(done) * 100 / float64(total)
				}
				emitProgress(opts.OnProgressEvent, UploadProgress{
					Stage:         "hashing",
					UploadedBytes: done,
					TotalBytes:    total,
					Percent:       pct,
				})
			}
		})
		if derr != nil {
			return nil, fmt.Errorf("cloud139: 计算源文件 SHA256 失败: %w", derr)
		}
		fileSHA256 = dig.SHA256
	} else {
		fileSHA256, err = hashFileSHA256(ctx, localPath, totalSize, opts.OnProgressEvent)
		if err != nil {
			return nil, err
		}
	}

	partSize := choosePartSize(totalSize)
	totalParts := countUploadParts(totalSize, partSize)
	if totalParts > maxPartCount {
		return nil, errors.New("cloud139: 文件超出移动云盘 10000 分片上限")
	}

	parentID := strings.TrimSpace(parent.FileID)
	if parentID == "" {
		parentID = cred.RootID
	}
	parentPath := normalizeCloudPath(parent.Path)
	targetPath := "/" + targetName
	if parentPath != "/" {
		targetPath = parentPath + "/" + targetName
	}

	// 2. 发起 /file/create（支持 SHA256 秒传与同名拒绝）
	initialBatchEnd := min(partBatchSize, totalParts)
	createBody := object{
		"contentHash":          fileSHA256,
		"contentHashAlgorithm": "SHA256",
		"contentType":          "application/octet-stream",
		"parallelUpload":       false,
		"partInfos":            buildMobilePartSpecs(1, initialBatchEnd, totalSize, partSize),
		"size":                 totalSize,
		"parentFileId":         parentID,
		"name":                 targetName,
		"type":                 "file",
		"fileRenameMode":       "refuse",
	}
	createRes, err := c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/create", createBody, false)
	if err != nil {
		return nil, err
	}
	data := objVal(createRes["data"])
	if retName := strVal(data["name"]); retName != "" && retName != targetName {
		return nil, fmt.Errorf("cloud139: 移动云盘返回了改名文件 %q（期望 %q），已中止传输", retName, targetName)
	}
	fileID := strVal(data["fileId"])
	if fileID == "" {
		return nil, &CloudError{Kind: "protocol", Code: "missing_file_id", Message: "移动云盘创建上传任务未返回 fileId"}
	}

	buildResultItem := func() *FileItem {
		return &FileItem{
			Storage:    c.storageSlug,
			FileID:     fileID,
			ParentID:   parentID,
			Name:       targetName,
			Path:       targetPath,
			Extension:  strings.TrimPrefix(path.Ext(targetName), "."),
			Size:       totalSize,
			IsDir:      false,
			ModifyTime: time.Now().Unix(),
			SHA256:     fileSHA256,
		}
	}

	// 已存在或命中 SHA256 秒传
	if data["exist"] == true || data["rapidUpload"] == true {
		c.invalidatePathPrefix(parentPath)
		emitProgress(opts.OnProgressEvent, UploadProgress{
			Stage:         "rapid",
			UploadedBytes: totalSize,
			TotalBytes:    totalSize,
			Percent:       100,
		})
		return &UploadResult{
			Item:       buildResultItem(),
			FileSize:   totalSize,
			FileSHA256: fileSHA256,
			Rapid:      true,
		}, nil
	}

	// 仅探测秒传模式：未命中秒传时主动回收本次 /file/create 产生的孤儿上传会话，
	// 防止云端残留未完成条目并导致紧随其后的正式上传命中 fileRenameMode=refuse 冲突。
	if opts.RapidOnly {
		if !isProtectedRootID(fileID, cred) {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_, terr := c.mobileDo(cleanupCtx, cred.Authorization, cred.APIHost+"/recyclebin/batchTrash", object{
				"fileIds": []string{fileID},
			}, false)
			cancel()
			if terr != nil {
				if c.logger != nil {
					c.logger.WarnContext(ctx, "移动云盘秒传探测未命中后清理临时创建会话失败",
						"file_id", fileID, "name", targetName, "error", terr.Error())
				}
			} else {
				c.invalidatePathPrefix(parentPath)
			}
		}
		return &UploadResult{
			FileSize:   totalSize,
			FileSHA256: fileSHA256,
			Rapid:      false,
			NeedUpload: true,
		}, nil
	}

	// CK-15: 正式上传在 /file/create 创建会话后，若后续分片 PUT 或 /file/complete 失败，
	// 必须主动回收未完成的孤儿条目，防止紧随其后的同名重试永久命中 fileRenameMode=refuse (FILE_EXISTS)。
	uploadCompleted := false
	defer func() {
		if uploadCompleted || isProtectedRootID(fileID, cred) {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, terr := c.mobileDo(cleanupCtx, cred.Authorization, cred.APIHost+"/recyclebin/batchTrash", object{
			"fileIds": []string{fileID},
		}, false)
		cancel()
		if terr != nil {
			if c.logger != nil {
				c.logger.WarnContext(ctx, "移动云盘上传失败后清理孤儿上传会话失败",
					"file_id", fileID, "name", targetName, "error", terr.Error())
			}
		} else {
			c.invalidatePathPrefix(parentPath)
		}
	}()

	uploadID := strVal(data["uploadId"])
	if totalParts > 0 && uploadID == "" {
		return nil, &CloudError{Kind: "protocol", Code: "missing_upload_id", Message: "移动云盘创建上传任务未返回 uploadId"}
	}

	initialPartURLs := extractPartURLs(data["partInfos"])

	// 3. 逐批（每批最多 100 片）获取签名 URL 并流式 PUT 上传
	f, err := os.Open(localPath)
	if err != nil {
		return nil, fmt.Errorf("cloud139: 打开本地文件失败: %w", err)
	}
	defer f.Close()

	uploadStart := time.Now()
	var uploadedTotal atomic.Int64
	var progMu sync.Mutex
	var lastEmit time.Time

	for start := 1; start <= totalParts; start += partBatchSize {
		end := min(start+partBatchSize-1, totalParts)

		var batchURLs map[int]string
		if start == 1 && hasCompletePartURLs(initialPartURLs, start, end) {
			batchURLs = initialPartURLs
		} else {
			// 长上传期间重新检查凭据是否临期续期
			if freshCred, rerr := c.ensureReady(ctx); rerr == nil {
				cred = freshCred
			}
			uRes, uerr := c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/getUploadUrl", object{
				"fileId":    fileID,
				"uploadId":  uploadID,
				"partInfos": buildMobilePartSpecs(start, end, totalSize, partSize),
			}, false)
			if uerr != nil {
				return nil, uerr
			}
			batchURLs = extractPartURLs(objVal(uRes["data"])["partInfos"])
			if !hasCompletePartURLs(batchURLs, start, end) {
				return nil, &CloudError{Kind: "protocol", Code: "incomplete_part_urls", Message: "移动云盘返回的分片上传地址不完整"}
			}
		}

		// 批内预检所有分片 URL 合法性后，启用最多 4 并发 Worker 推片，显著拉升大文件上行吞吐
		batchCount := end - start + 1
		for n := start; n <= end; n++ {
			if err := ValidateUploadURL(batchURLs[n], c.allowAnyHost); err != nil {
				return nil, err
			}
		}
		workers := min(4, batchCount)
		batchCtx, batchCancel := context.WithCancel(ctx)
		jobs := make(chan int, batchCount)
		for n := start; n <= end; n++ {
			jobs <- n
		}
		close(jobs)

		var (
			wg        sync.WaitGroup
			errMu     sync.Mutex
			firstErr  error
			doneParts atomic.Int64
		)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range jobs {
					if batchCtx.Err() != nil {
						return
					}
					off, sz := partOffsetAndSize(n, totalSize, partSize)
					perr := c.putPartWithRetry(batchCtx, batchURLs[n], f, off, sz, func(delta int64) {
						cur := uploadedTotal.Add(delta)
						if opts.OnProgressEvent != nil {
							progMu.Lock()
							should := time.Since(lastEmit) >= 300*time.Millisecond || cur >= totalSize
							if should {
								lastEmit = time.Now()
							}
							progMu.Unlock()
							if should {
								emitUploadByteProgress(opts.OnProgressEvent, cur, totalSize, uploadStart, int(doneParts.Load())+start-1, totalParts)
							}
						}
					})
					if perr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = perr
							batchCancel()
						}
						errMu.Unlock()
						return
					}
					completed := int(doneParts.Add(1)) + start - 1
					if opts.OnProgressEvent != nil {
						progMu.Lock()
						lastEmit = time.Now()
						progMu.Unlock()
						emitUploadByteProgress(opts.OnProgressEvent, uploadedTotal.Load(), totalSize, uploadStart, completed, totalParts)
					}
				}
			}()
		}
		wg.Wait()
		batchCancel()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// 4. 提交 /file/complete 完成合并
	if freshCred, rerr := c.ensureReady(ctx); rerr == nil {
		cred = freshCred
	}
	_, err = c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/complete", object{
		"contentHash":          fileSHA256,
		"contentHashAlgorithm": "SHA256",
		"fileId":               fileID,
		"uploadId":             uploadID,
	}, false)
	if err != nil {
		return nil, err
	}
	uploadCompleted = true

	c.invalidatePathPrefix(parentPath)
	c.quotaCache.Invalidate()
	emitProgress(opts.OnProgressEvent, UploadProgress{
		Stage:         "complete",
		UploadedBytes: totalSize,
		TotalBytes:    totalSize,
		Percent:       100,
		PartNumber:    totalParts,
		TotalParts:    totalParts,
	})

	return &UploadResult{
		Item:       buildResultItem(),
		FileSize:   totalSize,
		FileSHA256: fileSHA256,
		Rapid:      false,
	}, nil
}

func (c *Client) putPartWithRetry(ctx context.Context, uploadURL string, f *os.File, off, size int64, onDelta func(int64)) error {
	if err := ValidateUploadURL(uploadURL, c.allowAnyHost); err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		var sentThisAttempt int64
		sr := io.NewSectionReader(f, off, size)
		body := &progressReader{
			ctx: ctx,
			r:   sr,
			onRead: func(n int) {
				sentThisAttempt += int64(n)
				if onDelta != nil {
					onDelta(int64(n))
				}
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
		if err != nil {
			return err
		}
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Origin", "https://yun.139.com")
		req.Header.Set("Referer", "https://yun.139.com/")

		resp, err := c.uploadHTTPClient.Do(req)
		if err != nil {
			if onDelta != nil && sentThisAttempt > 0 {
				onDelta(-sentThisAttempt)
			}
			lastErr = wrapNetworkError(err)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				return err
			}
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		if onDelta != nil && sentThisAttempt > 0 {
			onDelta(-sentThisAttempt)
		}
		ce := httpStatusError(resp.StatusCode, resp.Header.Get("Retry-After"))
		lastErr = ce
		if !ce.Retryable {
			return ce
		}
	}
	return lastErr
}

type progressReader struct {
	ctx    context.Context
	r      io.Reader
	onRead func(int)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(buf)
	if n > 0 && p.onRead != nil {
		p.onRead(n)
	}
	return n, err
}

func hashFileSHA256(ctx context.Context, localPath string, totalSize int64, cb func(UploadProgress)) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", fmt.Errorf("cloud139: 打开源文件计算 SHA256 失败: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 256<<10)
	var hashed int64
	start := time.Now()
	var lastEmit time.Time

	emitProgress(cb, UploadProgress{
		Stage:      "hash",
		TotalBytes: totalSize,
	})
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			hashed += int64(n)
			if cb != nil && time.Since(lastEmit) >= 500*time.Millisecond {
				lastEmit = time.Now()
				elapsed := time.Since(start).Seconds()
				var speed int64
				if elapsed > 0 {
					speed = int64(float64(hashed) / elapsed)
				}
				pct := 0.0
				if totalSize > 0 {
					pct = float64(hashed) * 100 / float64(totalSize)
				}
				emitProgress(cb, UploadProgress{
					Stage:            "hash",
					UploadedBytes:    hashed,
					TotalBytes:       totalSize,
					Percent:          pct,
					SpeedBytesPerSec: speed,
				})
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", fmt.Errorf("cloud139: 读取源文件计算 SHA256 失败: %w", rerr)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func choosePartSize(totalSize int64) int64 {
	if totalSize > largeFileCutoff {
		return largePartSize
	}
	return defaultPartSize
}

func countUploadParts(totalSize, partSize int64) int {
	if totalSize <= 0 {
		return 0
	}
	return int((totalSize + partSize - 1) / partSize)
}

func partOffsetAndSize(partNumber int, totalSize, partSize int64) (int64, int64) {
	off := int64(partNumber-1) * partSize
	rem := totalSize - off
	if rem > partSize {
		rem = partSize
	}
	return off, rem
}

func buildMobilePartSpecs(start, end int, totalSize, partSize int64) []object {
	if end < start {
		return []object{}
	}
	specs := make([]object, 0, end-start+1)
	for n := start; n <= end; n++ {
		off, sz := partOffsetAndSize(n, totalSize, partSize)
		specs = append(specs, object{
			"partNumber": n,
			"partSize":   sz,
			"parallelHashCtx": object{
				"partOffset": off,
			},
		})
	}
	return specs
}

func extractPartURLs(raw any) map[int]string {
	out := make(map[int]string)
	for _, v := range arrVal(raw) {
		m := objVal(v)
		pn := int(numVal(m["partNumber"]))
		u := strings.TrimSpace(strVal(m["uploadUrl"]))
		if pn > 0 && u != "" {
			out[pn] = u
		}
	}
	return out
}

func hasCompletePartURLs(urls map[int]string, start, end int) bool {
	for n := start; n <= end; n++ {
		if strings.TrimSpace(urls[n]) == "" {
			return false
		}
	}
	return true
}

func emitProgress(cb func(UploadProgress), ev UploadProgress) {
	if cb != nil {
		cb(ev)
	}
}

func emitUploadByteProgress(cb func(UploadProgress), uploaded, total int64, started time.Time, partNum, totalParts int) {
	if cb == nil {
		return
	}
	pct := 0.0
	if total > 0 {
		pct = float64(uploaded) * 100 / float64(total)
		if pct > 100 {
			pct = 100
		}
	}
	elapsed := time.Since(started).Seconds()
	var speed, eta int64
	if elapsed > 0 && uploaded > 0 {
		speed = int64(float64(uploaded) / elapsed)
		if speed > 0 && total > uploaded {
			eta = (total - uploaded) / speed
		}
	}
	cb(UploadProgress{
		Stage:            "upload",
		UploadedBytes:    uploaded,
		TotalBytes:       total,
		Percent:          pct,
		SpeedBytesPerSec: speed,
		ETASeconds:       eta,
		PartNumber:       partNum,
		TotalParts:       totalParts,
	})
}
