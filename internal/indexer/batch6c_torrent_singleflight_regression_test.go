package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatch6C_H10R24_08_SingleflightLeaderCancelIsolatedFromFollower(t *testing.T) {
	t.Run("leader cancel does not poison healthy concurrent follower", func(t *testing.T) {
		const rounds = 8
		for r := range rounds {
			opts := TorrentFetchOptions{
				URL: fmt.Sprintf("https://batch6c-singleflight.invalid/torrent/cancel-%d-%d.torrent", time.Now().UnixNano(), r),
			}
			leaderEntered := make(chan struct{})
			releaseFetch := make(chan struct{})
			wantBytes := []byte(fmt.Sprintf("d4:infod4:name10:round-%04dee", r))
			var fetchCalls atomic.Int32

			fetchFn := func(ctx context.Context, _ *http.Client, _ TorrentFetchOptions) (*TorrentFetchResult, error) {
				fetchCalls.Add(1)
				select {
				case <-leaderEntered:
				default:
					close(leaderEntered)
				}
				select {
				case <-releaseFetch:
					return &TorrentFetchResult{TorrentBytes: wantBytes}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			leaderCtx, cancelLeader := context.WithCancel(context.Background())
			leaderErrCh := make(chan error, 1)
			go func() {
				_, err := fetchTorrentWithGuard(leaderCtx, nil, opts, fetchFn)
				leaderErrCh <- err
			}()
			<-leaderEntered

			type followerRes struct {
				res *TorrentFetchResult
				err error
			}
			followerCh := make(chan followerRes, 1)
			go func() {
				res, err := fetchTorrentWithGuard(context.Background(), nil, opts, fetchFn)
				followerCh <- followerRes{res: res, err: err}
			}()

			// 等待 follower 加入同一 flight（通过检查 waiters == 2 避免脆弱 sleep）
			deadline := time.Now().Add(2 * time.Second)
			cacheKey := buildTorrentFetchCacheKey(opts.URL, opts)
			for {
				torrentFetchSFMu.Lock()
				fl := torrentFetchFlights[cacheKey]
				waiters := 0
				if fl != nil {
					waiters = fl.waiters
				}
				torrentFetchSFMu.Unlock()
				if waiters >= 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("round %d: timed out waiting for follower to join flight", r)
				}
				time.Sleep(time.Millisecond)
			}

			// 取消 leader：leader 必须立即返回 context.Canceled，底层抓取继续运行
			cancelLeader()
			select {
			case errLeader := <-leaderErrCh:
				if !errors.Is(errLeader, context.Canceled) {
					t.Fatalf("round %d: expected leader context.Canceled, got %v", r, errLeader)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("round %d: leader did not return promptly after cancel", r)
			}

			// 放行底层抓取：健康 follower 必须完整拿到成功结果，且只发起 1 次真实抓取
			close(releaseFetch)
			select {
			case fRes := <-followerCh:
				if fRes.err != nil {
					t.Fatalf("round %d: healthy follower poisoned by leader cancel: %v", r, fRes.err)
				}
				if fRes.res == nil || !bytes.Equal(fRes.res.TorrentBytes, wantBytes) {
					t.Fatalf("round %d: unexpected follower payload: %+v", r, fRes.res)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("round %d: follower timed out waiting for result", r)
			}
			if got := fetchCalls.Load(); got != 1 {
				t.Fatalf("round %d: expected 1 shared fetch call, got %d", r, got)
			}
		}
	})

	t.Run("leader deadline exceeded does not abort healthy follower", func(t *testing.T) {
		opts := TorrentFetchOptions{
			URL: fmt.Sprintf("https://batch6c-singleflight.invalid/torrent/deadline-%d.torrent", time.Now().UnixNano()),
		}
		leaderEntered := make(chan struct{})
		releaseFetch := make(chan struct{})
		wantBytes := []byte("d4:infod4:name8:ok.torr!ee")

		fetchFn := func(ctx context.Context, _ *http.Client, _ TorrentFetchOptions) (*TorrentFetchResult, error) {
			close(leaderEntered)
			select {
			case <-releaseFetch:
				return &TorrentFetchResult{TorrentBytes: wantBytes}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		leaderCtx, cancelLeader := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancelLeader()
		leaderErrCh := make(chan error, 1)
		go func() {
			_, err := fetchTorrentWithGuard(leaderCtx, nil, opts, fetchFn)
			leaderErrCh <- err
		}()
		<-leaderEntered

		followerErrCh := make(chan error, 1)
		followerResCh := make(chan *TorrentFetchResult, 1)
		go func() {
			res, err := fetchTorrentWithGuard(context.Background(), nil, opts, fetchFn)
			followerResCh <- res
			followerErrCh <- err
		}()

		cacheKey := buildTorrentFetchCacheKey(opts.URL, opts)
		deadline := time.Now().Add(2 * time.Second)
		for {
			torrentFetchSFMu.Lock()
			fl := torrentFetchFlights[cacheKey]
			waiters := 0
			if fl != nil {
				waiters = fl.waiters
			}
			torrentFetchSFMu.Unlock()
			if waiters >= 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for follower to join flight")
			}
			time.Sleep(time.Millisecond)
		}

		if errLeader := <-leaderErrCh; !errors.Is(errLeader, context.DeadlineExceeded) {
			t.Fatalf("expected leader context.DeadlineExceeded, got %v", errLeader)
		}
		close(releaseFetch)
		if errFollower := <-followerErrCh; errFollower != nil {
			t.Fatalf("healthy follower failed after leader deadline exceeded: %v", errFollower)
		}
		if res := <-followerResCh; res == nil || !bytes.Equal(res.TorrentBytes, wantBytes) {
			t.Fatalf("unexpected follower result: %+v", res)
		}
	})

	t.Run("canceling all waiters cancels underlying flight without goroutine leak", func(t *testing.T) {
		opts := TorrentFetchOptions{
			URL: fmt.Sprintf("https://batch6c-singleflight.invalid/torrent/all-cancel-%d.torrent", time.Now().UnixNano()),
		}
		fetchStarted := make(chan struct{})
		fetchExited := make(chan error, 1)

		fetchFn := func(ctx context.Context, _ *http.Client, _ TorrentFetchOptions) (*TorrentFetchResult, error) {
			close(fetchStarted)
			<-ctx.Done()
			fetchExited <- ctx.Err()
			return nil, ctx.Err()
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := fetchTorrentWithGuard(ctx1, nil, opts, fetchFn)
			err1Ch <- err
		}()
		<-fetchStarted

		ctx2, cancel2 := context.WithCancel(context.Background())
		err2Ch := make(chan error, 1)
		go func() {
			_, err := fetchTorrentWithGuard(ctx2, nil, opts, fetchFn)
			err2Ch <- err
		}()

		cacheKey := buildTorrentFetchCacheKey(opts.URL, opts)
		deadline := time.Now().Add(2 * time.Second)
		for {
			torrentFetchSFMu.Lock()
			fl := torrentFetchFlights[cacheKey]
			waiters := 0
			if fl != nil {
				waiters = fl.waiters
			}
			torrentFetchSFMu.Unlock()
			if waiters >= 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for second waiter")
			}
			time.Sleep(time.Millisecond)
		}

		cancel1()
		if err := <-err1Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected waiter 1 context.Canceled, got %v", err)
		}
		// 仅取消 1 个 waiter 时底层拉取仍应保持存活
		select {
		case err := <-fetchExited:
			t.Fatalf("underlying fetch exited prematurely while waiter 2 still active: %v", err)
		case <-time.After(20 * time.Millisecond):
		}

		cancel2()
		if err := <-err2Ch; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected waiter 2 context.Canceled, got %v", err)
		}
		// 所有 waiter 退出后底层 flightCtx 必须立即取消，后台 goroutine 退出无泄漏
		select {
		case err := <-fetchExited:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected underlying fetch context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("underlying fetch goroutine leaked after all waiters canceled")
		}
	})
}
