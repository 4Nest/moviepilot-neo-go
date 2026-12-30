package cloudkit

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UploadedPart 表示一个已完成上传的分片及其 ETag。
type UploadedPart struct {
	PartNumber int
	ETag       string
	Size       int64
}

// ConcurrentUploadConfig 描述并发分片上传引擎参数。
type ConcurrentUploadConfig struct {
	LocalPath          string
	TotalSize          int64
	PartSize           int64
	Concurrency        int            // 默认 4，范围 [1, 8]
	MaxRetries         int            // 默认 3
	KeepInflightOnFail bool           // 默认 false：首片失败立即 cancel 兄弟 Worker 防浪费上行带宽；开启断点续传时可置 true 让在途健康分片落盘
	CompletedParts     map[int]string // 可选：断点续传已完成分片 partNumber -> ETag
	ShouldRetry        func(err error) bool
	OnPartDone         func(part UploadedPart) // 每片上传成功后回调（已加锁串行化调用，可直接安全更新 map 与节流落盘）
	OnProgress         func(uploaded, total int64)
}

// PartUploadFunc 上传单个分片（partNumber 为 1-based）并返回 ETag。
// body 每次重试都会构造全新的 io.Reader，调用方无需 Reset。
type PartUploadFunc func(ctx context.Context, partNumber int, body io.Reader, size int64) (etag string, err error)

type countingSectionReader struct {
	r        io.Reader
	reported int64
	onDelta  func(delta int64)
}

func (c *countingSectionReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.onDelta != nil {
		c.reported += int64(n)
		c.onDelta(int64(n))
	}
	return n, err
}

// UploadPartsConcurrent 使用并发 Worker Pool + SectionReader 零拷贝并发上传全部分片，
// 内置分片级指数退避重试、字节级节流进度上报与断点续传跳过。
func UploadPartsConcurrent(ctx context.Context, cfg ConcurrentUploadConfig, uploadFn PartUploadFunc) ([]UploadedPart, error) {
	if cfg.TotalSize <= 0 || cfg.PartSize <= 0 {
		return nil, errors.New("cloudkit: 无效的文件大小或分片大小")
	}
	if uploadFn == nil {
		return nil, errors.New("cloudkit: 缺少分片上传回调")
	}
	partCount64 := (cfg.TotalSize + cfg.PartSize - 1) / cfg.PartSize
	partCount := int(partCount64)
	workers := cfg.Concurrency
	if workers <= 0 {
		workers = 4
	}
	if workers > 8 {
		workers = 8
	}
	if workers > partCount {
		workers = partCount
	}
	maxRetries := cfg.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}

	f, err := os.Open(cfg.LocalPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	results := make([]UploadedPart, partCount)
	pending := make([]int, 0, partCount)
	var uploadedBytes atomic.Int64

	for p := 1; p <= partCount; p++ {
		off := int64(p-1) * cfg.PartSize
		sz := cfg.PartSize
		if rem := cfg.TotalSize - off; sz > rem {
			sz = rem
		}
		if etag, ok := cfg.CompletedParts[p]; ok && strings.TrimSpace(etag) != "" {
			results[p-1] = UploadedPart{PartNumber: p, ETag: strings.TrimSpace(etag), Size: sz}
			uploadedBytes.Add(sz)
			continue
		}
		pending = append(pending, p)
	}
	if len(pending) == 0 {
		if cfg.OnProgress != nil {
			cfg.OnProgress(cfg.TotalSize, cfg.TotalSize)
		}
		return results, nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		cbMu        sync.Mutex
		lastProgAt  time.Time
		firstErr    error
		firstErrSet bool
		errMu       sync.Mutex
		stopNewJobs atomic.Bool
	)
	emitProgress := func(force bool) {
		if cfg.OnProgress == nil {
			return
		}
		cur := uploadedBytes.Load()
		if cur > cfg.TotalSize {
			cur = cfg.TotalSize
		}
		now := time.Now()
		cbMu.Lock()
		should := force || lastProgAt.IsZero() || now.Sub(lastProgAt) >= 250*time.Millisecond || cur >= cfg.TotalSize
		if should {
			lastProgAt = now
		}
		cbMu.Unlock()
		if should {
			cfg.OnProgress(cur, cfg.TotalSize)
		}
	}

	jobs := make(chan int, len(pending))
	for _, p := range pending {
		jobs <- p
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for partNum := range jobs {
				if runCtx.Err() != nil || stopNewJobs.Load() {
					return
				}
				off := int64(partNum-1) * cfg.PartSize
				sz := cfg.PartSize
				if rem := cfg.TotalSize - off; sz > rem {
					sz = rem
				}

				var etag string
				var partErr error
				for attempt := 0; attempt < maxRetries; attempt++ {
					if attempt > 0 {
						if stopNewJobs.Load() {
							break
						}
						backoff := time.Duration(attempt) * time.Second
						timer := time.NewTimer(backoff)
						select {
						case <-runCtx.Done():
							timer.Stop()
							partErr = runCtx.Err()
						case <-timer.C:
							partErr = nil
						}
						if partErr != nil {
							break
						}
					}

					sr := io.NewSectionReader(f, off, sz)
					var attemptBytes int64
					cr := &countingSectionReader{
						r: sr,
						onDelta: func(delta int64) {
							attemptBytes += delta
							uploadedBytes.Add(delta)
							emitProgress(false)
						},
					}
					etag, partErr = uploadFn(runCtx, partNum, cr, sz)
					if partErr == nil {
						// 若 uploadFn 未消耗全部进度或读完未补齐，校准本片总字节数
						if diff := sz - attemptBytes; diff != 0 {
							uploadedBytes.Add(diff)
						}
						break
					}
					// 本次尝试失败，回退本轮增量字节避免进度超 100%
					if attemptBytes > 0 {
						uploadedBytes.Add(-attemptBytes)
					}
					if runCtx.Err() != nil {
						break
					}
					if cfg.ShouldRetry != nil && !cfg.ShouldRetry(partErr) {
						break
					}
				}

				if partErr != nil {
					errMu.Lock()
					if !firstErrSet {
						firstErr = fmt.Errorf("分片 %d/%d 上传失败: %w", partNum, partCount, partErr)
						firstErrSet = true
						stopNewJobs.Store(true)
						if !cfg.KeepInflightOnFail {
							// CK-18: 默认首错立即 cancel 兄弟 Worker，避免在途大块分片继续空耗上行带宽
							cancel()
						}
					}
					errMu.Unlock()
					return
				}

				donePart := UploadedPart{
					PartNumber: partNum,
					ETag:       etag,
					Size:       sz,
				}
				results[partNum-1] = donePart
				if cfg.OnPartDone != nil {
					cbMu.Lock()
					cfg.OnPartDone(donePart)
					cbMu.Unlock()
				}
				emitProgress(false)
			}
		}()
	}

	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	emitProgress(true)
	return results, nil
}

// FileDigests 保存单次顺序扫描计算出的多协议文件指纹。
type FileDigests struct {
	Size   int64
	MD5    string // 小写 32 位十六进制
	SHA256 string // 小写 64 位十六进制
	GCID   string // 迅雷/光鸭分块树 SHA1 大写 40 位十六进制
	CID    string // 迅雷/光鸭三段采样 SHA1 大写 40 位十六进制
}

// DigestMask 指定单次流式扫描需要计算的指纹集合。
type DigestMask uint8

const (
	DigestMD5 DigestMask = 1 << iota
	DigestSHA256
	DigestGCID
	DigestCID
)

func gcidChunkSize(fileSize int64) int64 {
	switch {
	case fileSize <= 0x8000000: // <= 128 MiB
		return 262144
	case fileSize <= 0x10000000: // <= 256 MiB
		return 524288
	case fileSize <= 0x20000000: // <= 512 MiB
		return 1048576
	default:
		return 2097152
	}
}

// ComputeFileDigestsSinglePass 单次顺序读取本地文件同时计算所需的多协议指纹（MD5 / SHA256 / GCID / CID），
// 消除光鸭等场景先读全盘算 MD5、未命中再重读全盘算 GCID 的双倍磁盘 I/O。
func ComputeFileDigestsSinglePass(ctx context.Context, localPath string, mask DigestMask, onProgress func(done, total int64)) (FileDigests, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return FileDigests{}, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return FileDigests{}, err
	}
	if fi.IsDir() {
		return FileDigests{}, errors.New("cloudkit: 不能对目录计算文件指纹")
	}
	totalSize := fi.Size()
	res := FileDigests{Size: totalSize}

	// 仅算 CID 时无需全文件扫描，直接三段 Seek 采样
	if mask == DigestCID {
		cid, cerr := computeCIDOnly(f, totalSize)
		if cerr != nil {
			return FileDigests{}, cerr
		}
		res.CID = cid
		return res, nil
	}

	var md5H = md5.New()
	var sha256H = sha256.New()
	wantMD5 := mask&DigestMD5 != 0
	wantSHA256 := mask&DigestSHA256 != 0
	wantGCID := mask&DigestGCID != 0
	wantCID := mask&DigestCID != 0

	chunkSz := int64(256 * 1024)
	if wantGCID {
		chunkSz = gcidChunkSize(totalSize)
	}
	buf := make([]byte, chunkSz)

	var gcidHashes []byte
	if wantGCID && totalSize > 0 {
		numChunks := (totalSize + chunkSz - 1) / chunkSz
		gcidHashes = make([]byte, 0, numChunks*sha1.Size)
	}

	// CID 采样：<= 60 KiB 全文件 SHA1；否则取 [0, 20K)、[size/3, size/3+20K)、[size-20K, size) 三段
	const cidSampleSize int64 = 0x5000 // 20 KiB
	var cidSmallH = sha1.New()
	cidSmall := totalSize <= 3*cidSampleSize
	var cidSeg [3][]byte
	var cidOffsets [3]int64
	if wantCID && !cidSmall {
		cidOffsets = [3]int64{0, totalSize / 3, totalSize - cidSampleSize}
		for i := 0; i < 3; i++ {
			cidSeg[i] = make([]byte, 0, cidSampleSize)
		}
	}

	var offset int64
	var lastEmit time.Time
	for {
		if err := ctx.Err(); err != nil {
			return FileDigests{}, err
		}
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			chunk := buf[:n]
			if wantMD5 {
				_, _ = md5H.Write(chunk)
			}
			if wantSHA256 {
				_, _ = sha256H.Write(chunk)
			}
			if wantGCID {
				sum := sha1.Sum(chunk)
				gcidHashes = append(gcidHashes, sum[:]...)
			}
			if wantCID {
				if cidSmall {
					_, _ = cidSmallH.Write(chunk)
				} else {
					chunkStart := offset
					chunkEnd := offset + int64(n)
					for idx := 0; idx < 3; idx++ {
						segStart := cidOffsets[idx]
						segEnd := segStart + cidSampleSize
						ovStart := max(chunkStart, segStart)
						ovEnd := min(chunkEnd, segEnd)
						if ovStart < ovEnd {
							cidSeg[idx] = append(cidSeg[idx], chunk[ovStart-chunkStart:ovEnd-chunkStart]...)
						}
					}
				}
			}
			offset += int64(n)
			if onProgress != nil && (lastEmit.IsZero() || time.Since(lastEmit) >= 250*time.Millisecond || offset >= totalSize) {
				lastEmit = time.Now()
				onProgress(offset, totalSize)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return FileDigests{}, rerr
		}
	}

	if wantMD5 {
		res.MD5 = hex.EncodeToString(md5H.Sum(nil))
	}
	if wantSHA256 {
		res.SHA256 = hex.EncodeToString(sha256H.Sum(nil))
	}
	if wantGCID {
		final := sha1.Sum(gcidHashes)
		res.GCID = strings.ToUpper(hex.EncodeToString(final[:]))
	}
	if wantCID {
		if cidSmall {
			res.CID = strings.ToUpper(hex.EncodeToString(cidSmallH.Sum(nil)))
		} else {
			h := sha1.New()
			for i := 0; i < 3; i++ {
				_, _ = h.Write(cidSeg[i])
			}
			res.CID = strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
		}
	}
	return res, nil
}

func computeCIDOnly(f *os.File, totalSize int64) (string, error) {
	const sampleSize int64 = 0x5000
	h := sha1.New()
	if totalSize <= 3*sampleSize {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	} else {
		for _, off := range []int64{0, totalSize / 3, totalSize - sampleSize} {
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

type digestCacheKey struct {
	path      string
	size      int64
	mtimeNano int64
}

type digestCacheEntry struct {
	digests FileDigests
	mask    DigestMask
	usedAt  time.Time
}

// FileDigestCache 基于 (path, size, mtimeNano) 缓存本地大文件指纹，避免秒传重试或多次整理重复扫盘。
type FileDigestCache struct {
	mu         sync.RWMutex
	maxEntries int
	entries    map[digestCacheKey]digestCacheEntry
}

// NewFileDigestCache 创建本地文件指纹缓存，默认上限 512 条。
func NewFileDigestCache(maxEntries int) *FileDigestCache {
	if maxEntries <= 0 {
		maxEntries = 512
	}
	return &FileDigestCache{
		maxEntries: maxEntries,
		entries:    make(map[digestCacheKey]digestCacheEntry),
	}
}

// GetOrCompute 优先命中 (path, size, mtime) 缓存，未命中或缺少请求的 mask 字段时单次顺序读盘计算并缓存。
func (c *FileDigestCache) GetOrCompute(ctx context.Context, localPath string, mask DigestMask, onProgress func(done, total int64)) (FileDigests, error) {
	fi, err := os.Stat(localPath)
	if err != nil {
		return FileDigests{}, err
	}
	key := digestCacheKey{
		path:      localPath,
		size:      fi.Size(),
		mtimeNano: fi.ModTime().UnixNano(),
	}
	if c != nil {
		c.mu.RLock()
		ent, ok := c.entries[key]
		c.mu.RUnlock()
		if ok && ent.mask&mask == mask {
			return ent.digests, nil
		}
	}

	digests, err := ComputeFileDigestsSinglePass(ctx, localPath, mask, onProgress)
	if err != nil {
		return FileDigests{}, err
	}
	// 计算结束后复检文件未在中途变更再入缓存
	if c != nil {
		if after, serr := os.Stat(localPath); serr == nil && after.Size() == key.size && after.ModTime().UnixNano() == key.mtimeNano {
			now := time.Now()
			c.mu.Lock()
			if existing, ok := c.entries[key]; ok {
				merged := mergeDigests(existing.digests, existing.mask, digests, mask)
				c.entries[key] = digestCacheEntry{
					digests: merged,
					mask:    existing.mask | mask,
					usedAt:  now,
				}
			} else {
				if len(c.entries) >= c.maxEntries {
					var oldestK digestCacheKey
					var oldestT time.Time
					first := true
					for k, v := range c.entries {
						if first || v.usedAt.Before(oldestT) {
							oldestK = k
							oldestT = v.usedAt
							first = false
						}
					}
					delete(c.entries, oldestK)
				}
				c.entries[key] = digestCacheEntry{
					digests: digests,
					mask:    mask,
					usedAt:  now,
				}
			}
			c.mu.Unlock()
		}
	}
	return digests, nil
}

func mergeDigests(base FileDigests, baseMask DigestMask, added FileDigests, addMask DigestMask) FileDigests {
	out := base
	out.Size = added.Size
	if addMask&DigestMD5 != 0 {
		out.MD5 = added.MD5
	}
	if addMask&DigestSHA256 != 0 {
		out.SHA256 = added.SHA256
	}
	if addMask&DigestGCID != 0 {
		out.GCID = added.GCID
	}
	if addMask&DigestCID != 0 {
		out.CID = added.CID
	}
	return out
}
