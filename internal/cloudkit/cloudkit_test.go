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

func TestCloudkit_AuditRegressions_CK05_CK13_CK16_CK17_CK18(t *testing.T) {
	ctx := context.Background()

	// CK-05: cachedDialer 必须对域名解析出的全部 IP 预检，含任一受限 IP 即整域名拒绝（不可因首 IP 拨通短路）
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	cd := newCachedDialer(time.Second, 30*time.Second, time.Minute, func(ip net.IP) error {
		if ip.Equal(net.ParseIP("169.254.169.254")) {
			return errors.New("restricted link-local ip")
		}
		return nil
	})
	cd.mu.Lock()
	cd.cache["evil.example.com"] = dnsCacheEntry{
		ips:       []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("169.254.169.254")},
		expiresAt: time.Now().Add(time.Minute),
	}
	cd.mu.Unlock()
	if conn, derr := cd.DialContext(ctx, "tcp", net.JoinHostPort("EVIL.EXAMPLE.COM", port)); derr == nil {
		_ = conn.Close()
		t.Fatal("CK-05: expected DialContext rejected when any resolved IP is restricted")
	} else if !strings.Contains(derr.Error(), "restricted link-local ip") {
		t.Fatalf("CK-05: unexpected error: %v", derr)
	}

	// CK-13: QuotaCache.Invalidate 递增失效代际，在途旧 fetch 不可回填覆盖新状态
	qc := NewQuotaCache[int](60 * time.Second)
	fetchStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	var fetchCalls atomic.Int32
	doneOld := make(chan int, 1)
	go func() {
		v, _ := qc.GetOrFetch(ctx, 1, func(context.Context) (int, error) {
			fetchCalls.Add(1)
			close(fetchStarted)
			<-releaseOld
			return 100, nil
		})
		doneOld <- v
	}()
	<-fetchStarted
	qc.Invalidate()
	close(releaseOld)
	<-doneOld
	gotFresh, err := qc.GetOrFetch(ctx, 1, func(context.Context) (int, error) {
		fetchCalls.Add(1)
		return 200, nil
	})
	if err != nil || gotFresh != 200 || fetchCalls.Load() != 2 {
		t.Fatalf("CK-13: expected stale inflight fetch not cached after Invalidate, got=%d calls=%d err=%v", gotFresh, fetchCalls.Load(), err)
	}

	// CK-16: LinkCache.Get 携带滞后旧 credGen 查询不得误删新账号写入的有效缓存
	now := time.Unix(1_700_000_000, 0)
	lc := NewLinkCache(4, 30*time.Second)
	lc.SetNowFunc(func() time.Time { return now })
	lc.Put("k-file", 2, domain.CloudDirectLink{URL: "https://cdn/acct2", ExpiresAt: now.Add(10 * time.Minute)})
	if _, ok := lc.Get("k-file", 1, false); ok {
		t.Fatal("CK-16: stale credGen=1 must miss")
	}
	if got, ok := lc.Get("k-file", 2, false); !ok || got.URL != "https://cdn/acct2" {
		t.Fatalf("CK-16: valid credGen=2 cache was deleted by stale credGen=1 Get: ok=%v got=%+v", ok, got)
	}

	// CK-17: AdaptiveLimiter.RecordThrottle 对低速桶 (<0.5 QPS) 不可反向提速至 0.5 QPS
	lim := NewAdaptiveLimiter(0.2, 1)
	lim.SetBucketRate("slow", 0.2, 1)
	lim.RecordThrottle("slow", 10*time.Millisecond)
	if q := lim.BucketQPS("slow"); q > 0.2 || q <= 0 {
		t.Fatalf("CK-17: low-QPS bucket (0.2) must slow down on 429, not speed up; got %.3f", q)
	}

	// CK-18: UploadPartsConcurrent 默认首片不可重试失败应立即取消兄弟 Worker 上下文
	tmp := filepath.Join(t.TempDir(), "ck18.bin")
	if err := os.WriteFile(tmp, bytes.Repeat([]byte("A"), 4*64*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	var siblingCanceled atomic.Bool
	part2Started := make(chan struct{})
	_, uerr := UploadPartsConcurrent(ctx, ConcurrentUploadConfig{
		LocalPath:   tmp,
		TotalSize:   4 * 64 * 1024,
		PartSize:    64 * 1024,
		Concurrency: 2,
		MaxRetries:  1,
		ShouldRetry: func(error) bool { return false },
	}, func(pCtx context.Context, partNumber int, _ io.Reader, _ int64) (string, error) {
		if partNumber == 2 {
			close(part2Started)
			<-pCtx.Done()
			siblingCanceled.Store(true)
			return "", pCtx.Err()
		}
		if partNumber == 1 {
			select {
			case <-part2Started:
			case <-time.After(time.Second):
			}
			return "", errors.New("fatal part 1 error")
		}
		return "ok", nil
	})
	if uerr == nil || !siblingCanceled.Load() {
		t.Fatalf("CK-18: expected fatal part error to cancel sibling worker ctx, err=%v siblingCanceled=%v", uerr, siblingCanceled.Load())
	}
}
