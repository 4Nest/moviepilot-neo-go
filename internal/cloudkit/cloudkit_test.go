package cloudkit

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestAdaptiveLimiter_ZeroDebtCancelAndAIMD(t *testing.T) {
	lim := NewAdaptiveLimiter(10, 1)
	lim.SetBucketRate("api", 2, 1) // 500ms 间隔

	ctx := context.Background()
	if err := lim.Wait(ctx, "api"); err != nil {
		t.Fatalf("first wait failed: %v", err)
	}

	// 并发 5 个短超时请求，全部在等待中取消，不应造成槽位债务
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			defer cancel()
			_ = lim.Wait(c, "api")
		}()
	}
	wg.Wait()

	// 热更新为高 QPS 后应立即唤醒并放行
	lim.SetBucketRate("api", 50, 4)
	start := time.Now()
	for i := 0; i < 4; i++ {
		if err := lim.Wait(ctx, "api"); err != nil {
			t.Fatalf("burst wait %d failed: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("burst should pass quickly, elapsed=%v", elapsed)
	}

	// AIMD 降速与恢复
	lim.SetBucketRate("aimd", 8, 4)
	lim.RecordThrottle("aimd", 10*time.Millisecond)
	if q := lim.BucketQPS("aimd"); q != 4 {
		t.Fatalf("expected AIMD halved QPS=4, got %.2f", q)
	}
	for i := 0; i < 8; i++ {
		lim.RecordSuccess("aimd")
	}
	if q := lim.BucketQPS("aimd"); q <= 4 {
		t.Fatalf("expected AIMD recovery > 4, got %.2f", q)
	}
}

func TestLinkCache_CredGenAndQuotaCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	lc := NewLinkCache(2, 30*time.Second)
	lc.SetNowFunc(func() time.Time { return now })

	lc.Put("f1", 1, domain.CloudDirectLink{URL: "https://cdn/1", ExpiresAt: now.Add(5 * time.Minute)})
	lc.Put("f2", 1, domain.CloudDirectLink{URL: "https://cdn/2", ExpiresAt: now.Add(10 * time.Minute)})

	if got, ok := lc.Get("f1", 1, false); !ok || got.URL != "https://cdn/1" || !got.FromCache {
		t.Fatalf("expected cache hit for f1, got=%+v ok=%v", got, ok)
	}
	// 切号后 credGen 变化不可命中旧账号直链
	if _, ok := lc.Get("f1", 2, false); ok {
		t.Fatal("stale credGen must not hit linkCache")
	}
	// 超容量驱逐最早过期的 f1
	lc.Put("f1", 1, domain.CloudDirectLink{URL: "https://cdn/1", ExpiresAt: now.Add(5 * time.Minute)})
	lc.Put("f3", 1, domain.CloudDirectLink{URL: "https://cdn/3", ExpiresAt: now.Add(15 * time.Minute)})
	if lc.Len() != 2 {
		t.Fatalf("expected cache len=2, got %d", lc.Len())
	}
	if _, ok := lc.Get("f1", 1, false); ok {
		t.Fatal("expected earliest expiring f1 evicted")
	}

	// QuotaCache 折叠并发请求
	qc := NewQuotaCache[int](60 * time.Second)
	var calls atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := qc.GetOrFetch(context.Background(), 1, func(ctx context.Context) (int, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond)
				return 42, nil
			})
			if err != nil || v != 42 {
				t.Errorf("unexpected quota result: v=%d err=%v", v, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected QuotaCache singleflight 1 call, got %d", calls.Load())
	}
}

func TestDoSingleflightDetached_FirstCancelDoesNotPoisonSecond(t *testing.T) {
	var sf singleflight.Group
	started := make(chan struct{})
	release := make(chan struct{})

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := DoSingleflightDetached(ctx1, &sf, "k1", 5*time.Second, func(sfCtx context.Context) (any, error) {
			close(started)
			<-release
			return "ok", nil
		})
		errCh1 <- err
	}()
	<-started

	resCh2 := make(chan string, 1)
	errCh2 := make(chan error, 1)
	go func() {
		v, err := DoSingleflightDetached(context.Background(), &sf, "k1", 5*time.Second, func(sfCtx context.Context) (any, error) {
			return "unexpected", nil
		})
		if err != nil {
			errCh2 <- err
			return
		}
		resCh2 <- v.(string)
	}()

	time.Sleep(15 * time.Millisecond)
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller 1 canceled, got %v", err)
	}
	close(release)
	select {
	case v := <-resCh2:
		if v != "ok" {
			t.Fatalf("expected ok, got %q", v)
		}
	case err := <-errCh2:
		t.Fatalf("caller 2 must not be poisoned: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting caller 2")
	}
}

func TestSinglePassDigestsAndConcurrentUpload(t *testing.T) {
	tmp := t.TempDir()
	fpath := filepath.Join(tmp, "sample.bin")
	// 构造 600 KiB 测试数据（> 256 KiB GCID 分块 & > 60 KiB CID 采样）
	data := bytes.Repeat([]byte("0123456789ABCDEF"), 38400) // 614,400 bytes
	if err := os.WriteFile(fpath, data, 0o600); err != nil {
		t.Fatalf("write sample: %v", err)
	}

	cache := NewFileDigestCache(8)
	d, err := cache.GetOrCompute(context.Background(), fpath, DigestMD5|DigestSHA256|DigestGCID|DigestCID, nil)
	if err != nil {
		t.Fatalf("compute digests: %v", err)
	}

	wantMD5 := md5.Sum(data)
	wantSHA256 := sha256.Sum256(data)
	if d.MD5 != hex.EncodeToString(wantMD5[:]) {
		t.Fatalf("md5 mismatch: got %s", d.MD5)
	}
	if d.SHA256 != hex.EncodeToString(wantSHA256[:]) {
		t.Fatalf("sha256 mismatch: got %s", d.SHA256)
	}

	// 验证 GCID（256 KiB 分块 SHA1 树）
	var gcidRaw []byte
	for off := 0; off < len(data); off += 262144 {
		end := min(off+262144, len(data))
		s := sha1.Sum(data[off:end])
		gcidRaw = append(gcidRaw, s[:]...)
	}
	wantGCID := sha1.Sum(gcidRaw)
	if d.GCID != strings.ToUpper(hex.EncodeToString(wantGCID[:])) {
		t.Fatalf("gcid mismatch: got %s", d.GCID)
	}

	// 验证 CID（首/三分之一/尾各 20 KiB 拼接 SHA1）
	const s20k = 0x5000
	cidH := sha1.New()
	cidH.Write(data[:s20k])
	cidH.Write(data[len(data)/3 : len(data)/3+s20k])
	cidH.Write(data[len(data)-s20k:])
	wantCID := strings.ToUpper(hex.EncodeToString(cidH.Sum(nil)))
	if d.CID != wantCID {
		t.Fatalf("cid mismatch: got %s want %s", d.CID, wantCID)
	}

	// 测试并发分片上传（含断点跳过、单次失败重试、数据完整性校验）
	var (
		mu       sync.Mutex
		received = make(map[int][]byte)
		failOnce atomic.Bool
		maxConc  atomic.Int32
		curConc  atomic.Int32
	)
	parts, err := UploadPartsConcurrent(context.Background(), ConcurrentUploadConfig{
		LocalPath:      fpath,
		TotalSize:      int64(len(data)),
		PartSize:       100 * 1024, // 7 片
		Concurrency:    4,
		MaxRetries:     3,
		CompletedParts: map[int]string{1: "etag-resume-1"},
		ShouldRetry:    func(err error) bool { return true },
	}, func(ctx context.Context, partNumber int, body io.Reader, size int64) (string, error) {
		c := curConc.Add(1)
		for {
			m := maxConc.Load()
			if c <= m || maxConc.CompareAndSwap(m, c) {
				break
			}
		}
		defer curConc.Add(-1)

		b, rerr := io.ReadAll(body)
		if rerr != nil {
			return "", rerr
		}
		if partNumber == 3 && failOnce.CompareAndSwap(false, true) {
			return "", errors.New("transient part 3 error")
		}
		time.Sleep(15 * time.Millisecond)
		mu.Lock()
		received[partNumber] = b
		mu.Unlock()
		return "etag-" + string(rune('0'+partNumber)), nil
	})
	if err != nil {
		t.Fatalf("concurrent upload failed: %v", err)
	}
	if len(parts) != 6 {
		t.Fatalf("expected 6 parts, got %d", len(parts))
	}
	if parts[0].ETag != "etag-resume-1" {
		t.Fatalf("expected part 1 resumed, got %+v", parts[0])
	}
	if _, uploadedPart1 := received[1]; uploadedPart1 {
		t.Fatal("resumed part 1 must not be re-uploaded")
	}
	if maxConc.Load() < 2 {
		t.Fatalf("expected concurrent upload >=2, got %d", maxConc.Load())
	}
	// 拼装验证所有未跳过分片与原数据字节完全一致
	for p := 2; p <= 6; p++ {
		off := (p - 1) * 100 * 1024
		end := min(off+100*1024, len(data))
		if !bytes.Equal(received[p], data[off:end]) {
			t.Fatalf("part %d content mismatch", p)
		}
	}
}

func TestFetchRemainingPagesConcurrentAndPollBackoff(t *testing.T) {
	pages, err := FetchRemainingPagesConcurrent(context.Background(), 1, 6, 3, func(ctx context.Context, page int) ([]int, error) {
		return []int{page * 10, page*10 + 1}, nil
	})
	if err != nil {
		t.Fatalf("fetch pages: %v", err)
	}
	if len(pages) != 5 || pages[0][0] != 10 || pages[4][0] != 50 {
		t.Fatalf("unexpected pages order: %+v", pages)
	}

	val, err := PollBackoff(context.Background(), PollConfig{
		MaxAttempts: 5,
		InitialWait: 5 * time.Millisecond,
		MaxWait:     20 * time.Millisecond,
		Factor:      2.0,
	}, func(ctx context.Context, attempt int) (bool, string, error) {
		if attempt < 2 {
			return false, "", nil
		}
		return true, "done-ok", nil
	})
	if err != nil || val != "done-ok" {
		t.Fatalf("poll backoff failed: val=%q err=%v", val, err)
	}
}

func TestTransport_CheckIPBlocksLoopback(t *testing.T) {
	tr := NewHTTP2Transport(TransportOptions{
		CheckIP: func(ip net.IP) error {
			if ip.IsLoopback() {
				return errors.New("loopback blocked")
			}
			return nil
		},
	})
	_, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:80")
	if err == nil || !strings.Contains(err.Error(), "loopback blocked") {
		t.Fatalf("expected loopback blocked error, got %v", err)
	}
}
