package pluginhost

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	maxPluginCommandArgsRunes    = 1024
	maxPluginCommandRawTextRunes = 1536
)

// RegisteredPluginCommand 描述当前活跃插件注册表中的单条已生效远程命令。
type RegisteredPluginCommand struct {
	PluginID    string         `json:"plugin_id"`
	PluginName  string         `json:"plugin_name"`
	Command     string         `json:"command"` // 规范化小写且带前导 /，如 /subscribe_toggle
	Action      string         `json:"action"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"desc,omitempty"`
	Data        map[string]any `json:"data,omitempty"`
	Category    string         `json:"category,omitempty"`
	Order       int            `json:"order,omitempty"`
}

// PluginCommandDispatchInput 封装来自 IM 机器人或交互入口的已鉴权命令调用上下文。
type PluginCommandDispatchInput struct {
	Command  string
	Args     string
	RawText  string
	Channel  string
	UserID   string
	Username string
	ChatID   string
}

// ListPluginCommands 返回当前所有已启用且运行中插件注册的有效命令列表（按优先级确定性去重）：
// - 绝不覆盖宿主内置保留命令；
// - 跨插件命令冲突时，按 manifest.order 升序、其次 manifest.id 字典序确定性优先，并记录告警日志。
func (m *Manager) ListPluginCommands() []RegisteredPluginCommand {
	if m == nil {
		return nil
	}
	snaps := m.listPluginRuntimeSnapshots()
	seen := make(map[string]RegisteredPluginCommand)
	out := make([]RegisteredPluginCommand, 0)

	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled || len(s.commands) == 0 {
			continue
		}
		for _, spec := range s.commands {
			normCmd, err := pluginsdk.NormalizePluginCommand(spec.Cmd)
			if err != nil {
				continue
			}
			if prev, conflict := seen[normCmd]; conflict {
				m.logHost("WARN", "plugin:"+s.id, "插件命令注册冲突，已按优先级保留高优插件命令", map[string]any{
					"command":          normCmd,
					"winner_plugin_id": prev.PluginID,
					"loser_plugin_id":  s.id,
				})
				continue
			}
			action := strings.TrimSpace(spec.Action)
			if action == "" {
				action = strings.TrimPrefix(normCmd, "/")
			}
			desc := strings.TrimSpace(spec.Desc)
			if desc == "" {
				desc = strings.TrimSpace(spec.Title)
			}
			var cleanData map[string]any
			if len(spec.Data) > 0 {
				cleanData = SanitizeTemplateVars(spec.Data)
			}
			reg := RegisteredPluginCommand{
				PluginID:    s.id,
				PluginName:  s.name,
				Command:     normCmd,
				Action:      action,
				Title:       strings.TrimSpace(spec.Title),
				Description: desc,
				Data:        cleanData,
				Category:    strings.TrimSpace(spec.Category),
				Order:       s.order,
			}
			seen[normCmd] = reg
			out = append(out, reg)
		}
	}
	return out
}

// LookupPluginCommand 根据命令文本（可带或不带 /，大小写不敏感）查找活跃注册表中的目标插件命令。
func (m *Manager) LookupPluginCommand(rawCmd string) (*RegisteredPluginCommand, bool) {
	if m == nil {
		return nil, false
	}
	normCmd, err := pluginsdk.NormalizePluginCommand(rawCmd)
	if err != nil {
		return nil, false
	}
	for _, reg := range m.ListPluginCommands() {
		if reg.Command == normCmd {
			cp := reg
			return &cp, true
		}
	}
	return nil, false
}

// DispatchPluginCommand 将已通过聊天入口鉴权的 IM 命令构造为脱敏 plugin.action 事件，
// 并仅精准投递给注册该命令的目标插件（绝不广播至无关插件，绝不泄露 Bot Token/Secret）。
func (m *Manager) DispatchPluginCommand(ctx context.Context, in PluginCommandDispatchInput) (*RegisteredPluginCommand, bool, error) {
	if m == nil {
		return nil, false, nil
	}
	reg, ok := m.LookupPluginCommand(in.Command)
	if !ok || reg == nil {
		return nil, false, nil
	}

	cleanArgs := truncateRunes(SanitizeDownloadContextText(strings.TrimSpace(in.Args)), maxPluginCommandArgsRunes)
	cleanRaw := truncateRunes(SanitizeDownloadContextText(strings.TrimSpace(in.RawText)), maxPluginCommandRawTextRunes)
	if cleanRaw == "" {
		if cleanArgs != "" {
			cleanRaw = reg.Command + " " + cleanArgs
		} else {
			cleanRaw = reg.Command
		}
	}
	channel := truncateRunes(strings.ToLower(strings.TrimSpace(in.Channel)), maxNoticeMetaRunes)
	userID := truncateRunes(strings.TrimSpace(in.UserID), maxNoticeMetaRunes)
	username := truncateRunes(strings.TrimSpace(in.Username), maxNoticeMetaRunes)
	chatID := truncateRunes(strings.TrimSpace(in.ChatID), maxNoticeMetaRunes)

	dto := pluginsdk.PluginActionEventData{
		PluginID: reg.PluginID,
		Command:  reg.Command,
		Action:   reg.Action,
		Args:     cleanArgs,
		RawText:  cleanRaw,
		Channel:  channel,
		UserID:   userID,
		Username: username,
		ChatID:   chatID,
		Data:     SanitizeTemplateVars(reg.Data),
	}

	ev := pluginsdk.PluginEvent{
		Seq:        m.eventSeq.Add(1),
		Type:       pluginsdk.EventPluginAction,
		PrimaryKey: truncateRunes(reg.Command, maxPrimaryKeyRunes),
		Source:     channel,
		Timestamp:  time.Now().UTC(),
		Payload:    toPayloadMap(dto),
	}

	if !m.enqueueEventToPlugin(reg.PluginID, ev) {
		return reg, true, fmt.Errorf("插件 %s 当前不可接收命令事件 %s", reg.PluginID, reg.Command)
	}
	return reg, true, nil
}
