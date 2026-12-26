package main

import (
	"context"
	"fmt"
	"time"
)

// ShutdownSteps 定义计划第 12 章锁定的 6 步确定性 SIGTERM 优雅停机顺序：
// 1. HTTP 停接新请求并排空在途短连接（10s）
// 2. 停止调度器新触发
// 3. 排空后台批量整理、等待在途异步 115 上传与整理收尾并保存分片断点（8s）
// 4. 优雅收割外挂插件子进程（超时强杀防僵尸）
// 5. 先排空 EventBus 在途事件，再解绑订阅、刷出通知队列、关闭总线与 NeoLog v2 落盘（6s）
// 6. 执行 SQLite PRAGMA wal_checkpoint(TRUNCATE) 并关闭读写双连接池
type ShutdownSteps struct {
	DrainHTTP        func(ctx context.Context) error
	StopScheduler    func(ctx context.Context) error
	Save115Resume    func(ctx context.Context) error
	ReapPlugins      func(ctx context.Context) error
	DrainLogsAndBus  func(ctx context.Context) error
	TruncateAndClose func(ctx context.Context) error
	OnStep           func(step int, name string, err error)
}

// RunDeterministicShutdown 严格按 1 -> 6 步顺序执行优雅停机，每步自带确定性超时保护，单步报错或超时不中断后续清理（特别是第 6 步 WAL 落盘）。
func RunDeterministicShutdown(steps ShutdownSteps) []error {
	return RunDeterministicShutdownContext(context.Background(), steps)
}

// RunDeterministicShutdownContext 在给定父上下文控制下严格按 1 -> 6 步顺序执行优雅停机：
// - 每步在独立协程中执行并强制受本步超时预算约束，即使步骤内部忽略 ctx 也不会无限阻塞后续步骤；
// - 若父上下文被取消（例如停机期间收到第二次 SIGTERM/SIGINT），立即中断当前等待并快速结束停机流程。
func RunDeterministicShutdownContext(parentCtx context.Context, steps ShutdownSteps) []error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	type stage struct {
		num     int
		name    string
		timeout time.Duration
		fn      func(context.Context) error
	}
	plan := []stage{
		{1, "排空 HTTP 在途请求", 10 * time.Second, steps.DrainHTTP},
		{2, "停止调度器新触发", 3 * time.Second, steps.StopScheduler},
		{3, "排空后台整理与保存 115 分片上传断点", 8 * time.Second, steps.Save115Resume},
		{4, "收割外挂插件子进程", 5 * time.Second, steps.ReapPlugins},
		{5, "排空事件总线、通知与 NeoLog v2", 6 * time.Second, steps.DrainLogsAndBus},
		{6, "SQLite WAL TRUNCATE 与关闭双连接池", 15 * time.Second, steps.TruncateAndClose},
	}

	var errs []error
	for _, st := range plan {
		if parentCtx.Err() != nil {
			err := parentCtx.Err()
			if steps.OnStep != nil {
				steps.OnStep(st.num, st.name, err)
			}
			errs = append(errs, fmt.Errorf("停机步骤 %d (%s) 已中止: %w", st.num, st.name, err))
			break
		}
		if st.fn == nil {
			if steps.OnStep != nil {
				steps.OnStep(st.num, st.name, nil)
			}
			continue
		}
		err := runShutdownStepWithTimeout(parentCtx, st.timeout, st.fn)
		if steps.OnStep != nil {
			steps.OnStep(st.num, st.name, err)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("停机步骤 %d (%s) 失败: %w", st.num, st.name, err))
		}
		if parentCtx.Err() != nil {
			break
		}
	}
	return errs
}

// runShutdownStepWithTimeout 在派生协程中执行单步停机闭包并严格施加超时与父取消边界。
// 使用容量为 1 的缓冲通道接收结果，确保慢步骤在超时后返回时不会发生发送端永久阻塞泄漏。
func runShutdownStepWithTimeout(parentCtx context.Context, timeout time.Duration, fn func(context.Context) error) error {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	stepCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	resCh := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				resCh <- fmt.Errorf("panic: %v", r)
			}
		}()
		resCh <- fn(stepCtx)
	}()

	select {
	case err := <-resCh:
		return err
	case <-stepCtx.Done():
		return stepCtx.Err()
	}
}
