package cloudkit

import (
	"context"
	"errors"
	"time"
)

// ErrPollTimeout 表示异步任务轮询超过最大尝试次数仍未到达终态。
var ErrPollTimeout = errors.New("cloudkit: 异步任务轮询超时")

// PollConfig 控制异步任务指数退避轮询参数。
type PollConfig struct {
	MaxAttempts int           // 默认 40
	InitialWait time.Duration // 首次重试前的等待，默认 150ms
	MaxWait     time.Duration // 最大单次等待间隔，默认 1.5s
	Factor      float64       // 退避倍率，默认 1.6
}

// PollBackoff 执行带指数退避的异步任务轮询：
// checkFn 返回 (done=true, val, nil) 立即结束；返回非 nil err 立即报错退出；
// 返回 (false, zero, nil) 则按指数退避等待后继续下一次查询。
func PollBackoff[T any](ctx context.Context, cfg PollConfig, checkFn func(ctx context.Context, attempt int) (done bool, val T, err error)) (T, error) {
	var zero T
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 40
	}
	wait := cfg.InitialWait
	if wait <= 0 {
		wait = 150 * time.Millisecond
	}
	maxWait := cfg.MaxWait
	if maxWait <= 0 {
		maxWait = 1500 * time.Millisecond
	}
	factor := cfg.Factor
	if factor < 1.0 {
		factor = 1.6
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		done, val, err := checkFn(ctx, attempt)
		if err != nil {
			return zero, err
		}
		if done {
			return val, nil
		}
		if attempt == maxAttempts-1 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ctx.Err()
		case <-timer.C:
		}
		nextWait := time.Duration(float64(wait) * factor)
		if nextWait > maxWait {
			nextWait = maxWait
		}
		wait = nextWait
	}
	return zero, ErrPollTimeout
}
