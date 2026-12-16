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

	curClient *notify.TelegramClient
	cancel    context.CancelFunc
	done      chan struct{}
}

func newTelegramPollingController(
	handler *notify.TelegramInteractionHandler,
	logger *slog.Logger,
	disabled bool,
) *telegramPollingController {
	return &telegramPollingController{
		handler:  handler,
		logger:   logger,
		disabled: disabled,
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
	if cli == c.curClient && c.cancel != nil {
		c.mu.Unlock()
		return
	}
	oldCancel := c.cancel
	oldDone := c.done
	c.cancel = nil
	c.done = nil
	c.curClient = nil
	c.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
		if oldDone != nil {
			select {
			case <-oldDone:
			case <-time.After(3 * time.Second):
			}
		}
	}

	if cli == nil || !cli.PollingEnabled() || c.handler == nil {
		return
	}

	pollCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		close(done)
		return
	}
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
	cancel := c.cancel
	done := c.done
	c.cancel = nil
	c.done = nil
	c.curClient = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
		}
	}
}
