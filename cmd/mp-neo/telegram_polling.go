package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

// telegramPollingController 并发安全地托管 Telegram Bot 长轮询与斜杠命令菜单注册生命周期，
// 支持配置热更新时原子停止旧轮询、启动新轮询（避免 409 Conflict）以及进程退出时优雅收尾。
type telegramPollingController struct {
	mu       sync.Mutex
	handler  *notify.TelegramInteractionHandler
	logger   *slog.Logger
	disabled bool
	closed   bool

	// rootCtx / rootCancel 作为控制器级根上下文，Stop() 时统一取消所有由本控制器派生的轮询协程。
	rootCtx    context.Context
	rootCancel context.CancelFunc

	// gen 单调递增代际号：确保并发 Sync 在锁外等待旧轮询退出后，陈旧 Sync 绝不覆盖新 Sync 的状态或启动孤儿 poller。
	gen          uint64
	curClient    *notify.TelegramClient
	cancel       context.CancelFunc
	done         chan struct{}
	stoppingDone chan struct{}
}

func newTelegramPollingController(
	handler *notify.TelegramInteractionHandler,
	logger *slog.Logger,
	disabled bool,
) *telegramPollingController {
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &telegramPollingController{
		handler:    handler,
		logger:     logger,
		disabled:   disabled,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
	}
}

// Sync 将后台长轮询切换至指定 TelegramClient；传 nil 或客户端未启用轮询时仅停止旧轮询。
func (c *telegramPollingController) Sync(cli *notify.TelegramClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.disabled {
		c.mu.Unlock()
		return
	}
	if cli == c.curClient && c.cancel != nil && c.stoppingDone == nil {
		c.mu.Unlock()
		return
	}
	c.gen++
	myGen := c.gen
	oldCancel := c.cancel
	oldDone := c.done
	oldClient := c.curClient
	waitDone := oldDone
	if waitDone == nil {
		waitDone = c.stoppingDone
	} else {
		c.stoppingDone = oldDone
	}
	c.cancel = nil
	c.done = nil
	c.curClient = nil
	rootCtx := c.rootCtx
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	if waitDone != nil {
		if rootCtx != nil {
			select {
			case <-waitDone:
			case <-rootCtx.Done():
			case <-time.After(3 * time.Second):
			}
		} else {
			select {
			case <-waitDone:
			case <-time.After(3 * time.Second):
			}
		}
	}
	if oldClient != nil && oldClient != cli {
		oldClient.CloseIdleConnections()
	}

	c.mu.Lock()
	if waitDone != nil && c.stoppingDone == waitDone {
		select {
		case <-waitDone:
			c.stoppingDone = nil
		default:
		}
	}
	// 代际校验：若等待旧轮询期间已被更新的 Sync 或 Stop 超越，直接退出，杜绝孤儿 poller 与状态覆盖。
	if c.closed || c.disabled || c.gen != myGen {
		c.mu.Unlock()
		return
	}
	if cli == nil || !cli.PollingEnabled() || c.handler == nil {
		c.mu.Unlock()
		return
	}
	parentCtx := c.rootCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	pollCtx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	c.curClient = cli
	c.cancel = cancel
	c.done = done
	handlerCopy := *c.handler
	logger := c.logger
	c.mu.Unlock()

	go func() {
		defer close(done)
		setupCtx, setupCancel := context.WithTimeout(pollCtx, 12*time.Second)
		if !cli.HasWebhookSecret() {
			if err := cli.DeleteWebhook(setupCtx, false); err != nil && logger != nil {
				logger.WarnContext(setupCtx, "Telegram 启动前清理残留 Webhook 失败（将继续尝试长轮询）",
					"channel", cli.Name(), "error", err.Error())
			}
		}
		cmds := api.DefaultTelegramCommands()
		if err := cli.SetMyCommands(setupCtx, cmds); err != nil && logger != nil {
			logger.WarnContext(setupCtx, "Telegram 注册斜杠命令菜单失败",
				"channel", cli.Name(), "error", err.Error())
		} else if logger != nil {
			logger.InfoContext(setupCtx, "Telegram Bot 命令菜单已注册并启动双向长轮询",
				"channel", cli.Name(), "command_count", len(cmds))
		}
		setupCancel()

		_ = cli.StartPolling(pollCtx, handlerCopy)
		if logger != nil {
			logger.InfoContext(context.Background(), "Telegram Bot 长轮询已停止", "channel", cli.Name())
		}
	}()
}

// Stop 永久停止 Telegram 长轮询控制器并等待后台协程优雅退出。
func (c *telegramPollingController) Stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	c.gen++
	cancel := c.cancel
	done := c.done
	stoppingDone := c.stoppingDone
	oldClient := c.curClient
	rootCancel := c.rootCancel
	c.cancel = nil
	c.done = nil
	c.curClient = nil
	c.stoppingDone = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if rootCancel != nil {
		rootCancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	if stoppingDone != nil && stoppingDone != done {
		select {
		case <-stoppingDone:
		case <-time.After(3 * time.Second):
		}
	}
	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
}
