package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type mcpRuleAdapter struct {
	deps    Dependencies
	writeMu sync.Mutex
}

func newMCPRuleAdapter(deps Dependencies) *mcpRuleAdapter {
	return &mcpRuleAdapter{deps: deps}
}

func (a *mcpRuleAdapter) helperServer() *Server {
	return &Server{deps: a.deps}
}

func (a *mcpRuleAdapter) publishConfigUpdated(ctx context.Context, actor string, keys ...string) {
	if a.deps.Bus != nil {
		for _, k := range keys {
			if strings.TrimSpace(k) == "" {
				continue
			}
			a.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": k})
		}
	}
	if a.deps.Logs != nil && len(keys) > 0 {
		a.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已通过 MCP 更新规则配置",
			"keys", keys,
			"actor", actor,
		)
	}
}

func (a *mcpRuleAdapter) readStringListConfig(ctx context.Context, key string, preserveReplaceTrailingSpace bool) []string {
	if a.deps.DB == nil {
		return []string{}
	}
	raw, ok, err := a.deps.DB.GetConfig(ctx, key)
	if err != nil || !ok || raw == nil {
		return []string{}
	}
	cleanLine := func(s string) (string, bool) {
		noCR := strings.TrimRight(s, "\r\n")
		trimmed := strings.TrimSpace(noCR)
		if trimmed == "" {
			return "", false
		}
		if preserveReplaceTrailingSpace && strings.Contains(noCR, "=>") {
			return strings.TrimLeft(noCR, " \t"), true
		}
		return trimmed, true
	}
	out := make([]string, 0)
	switch v := raw.(type) {
	case []string:
		for _, it := range v {
			if s, ok := cleanLine(it); ok {
				out = append(out, s)
			}
		}
	case []any:
		for _, it := range v {
			if s, ok := cleanLine(fmt.Sprint(it)); ok {
				out = append(out, s)
			}
		}
	case string:
		for _, ln := range strings.Split(v, "\n") {
			if s, ok := cleanLine(ln); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func (a *mcpRuleAdapter) readRawConfig(ctx context.Context, key string) any {
	if a.deps.DB == nil {
		return nil
	}
	raw, ok, err := a.deps.DB.GetConfig(ctx, key)
	if err != nil || !ok {
		return nil
	}
	return raw
}

func (a *mcpRuleAdapter) readEnvOrConfigString(ctx context.Context, envKey string) string {
	if a.deps.Config != nil {
		if v := a.deps.Config.GetString(ctx, envKey, ""); v != "" {
			return v
		}
	}
	if a.deps.DB != nil {
		for _, k := range []string{config.EnvConfigKeyPrefix + envKey, envKey} {
			if raw, ok, err := a.deps.DB.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if s, ok := raw.(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

func (a *mcpRuleAdapter) GetFilterRules(ctx context.Context, section string) (*mcp.FilterRulesSnapshot, error) {
	if section == "" {
		section = "all"
	}
	snap := &mcp.FilterRulesSnapshot{Section: section}
	includeAll := section == "all"

	if includeAll || section == "profiles" {
		var profiles []domain.StructuredFilterProfile
		if a.deps.DB != nil {
			profiles = LoadStructuredFilterProfiles(ctx, a.deps.DB)
		} else if a.deps.FilterEngine != nil {
			profiles = a.deps.FilterEngine.ListProfiles()
		}
		if profiles == nil {
			profiles = []domain.StructuredFilterProfile{}
		}
		snap.Profiles = profiles
	}

	if includeAll || section == "custom_rules" {
		var rules []domain.CustomFilterRule
		if a.deps.DB != nil {
			rules = LoadCustomFilterRules(ctx, a.deps.DB)
		} else if a.deps.FilterEngine != nil {
			rules = a.deps.FilterEngine.ListCustomRules()
		}
		if rules == nil {
			rules = []domain.CustomFilterRule{}
		}
		snap.CustomRules = rules
	}

	if includeAll || section == "scene_bindings" {
		searchNames := LoadSceneFilterRuleGroups(ctx, a.deps.DB, "SearchFilterRuleGroups")
		subNames := LoadSceneFilterRuleGroups(ctx, a.deps.DB, "SubscribeFilterRuleGroups")
		bestNames := LoadSceneFilterRuleGroups(ctx, a.deps.DB, "BestVersionFilterRuleGroups")
		if searchNames == nil {
			searchNames = []string{}
		}
		if subNames == nil {
			subNames = []string{}
		}
		if bestNames == nil {
			bestNames = []string{}
		}
		snap.SceneBindings = &mcp.FilterRuleSceneBindings{
			Search:      searchNames,
			Subscribe:   subNames,
			BestVersion: bestNames,
		}
	}

	if includeAll || section == "subscribe_category_rules" {
		rules := a.helperServer().loadConfigMapSlice(ctx, "SubscribeCategoryRules")
		if rules == nil {
			rules = []map[string]any{}
		}
		snap.SubscribeCategoryRules = rules
	}

	if includeAll || section == "defaults" {
		snap.Defaults = map[string]any{
			"default_movie_subscribe":   a.readRawConfig(ctx, "DefaultMovieSubscribeConfig"),
			"default_tv_subscribe":      a.readRawConfig(ctx, "DefaultTvSubscribeConfig"),
			"filter_subscribe_strategy": a.readRawConfig(ctx, "FilterSubscribeStrategy"),
			"torrents_priority":         a.readRawConfig(ctx, "TorrentsPriority"),
			"search_strategy":           a.readRawConfig(ctx, "SearchStrategy"),
		}
	}

	return snap, nil
}

func (a *mcpRuleAdapter) UpdateFilterRules(ctx context.Context, actor string, req mcp.FilterRulesUpdateRequest) (*mcp.FilterRulesUpdateResult, error) {
	if a.deps.DB == nil {
		return nil, errors.New("数据库未装配，无法编辑规则配置")
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()

	srv := a.helperServer()
	res := &mcp.FilterRulesUpdateResult{
		Success: true,
		DryRun:  req.DryRun,
		Target:  req.Target,
		Action:  req.Action,
	}

	switch req.Target {
	case "profiles":
		curProfiles := LoadStructuredFilterProfiles(ctx, a.deps.DB)
		nextProfiles := make([]domain.StructuredFilterProfile, 0, len(curProfiles)+1)
		switch req.Action {
		case "replace":
			nextProfiles = append(nextProfiles, req.Profiles...)
		case "upsert":
			if req.Profile == nil {
				return nil, fmt.Errorf("%w: 缺少 profile 对象", mcp.ErrInvalidArgument)
			}
			targetName := strings.TrimSpace(req.Profile.Name)
			replaced := false
			for _, p := range curProfiles {
				if strings.EqualFold(strings.TrimSpace(p.Name), targetName) {
					nextProfiles = append(nextProfiles, *req.Profile)
					replaced = true
				} else {
					nextProfiles = append(nextProfiles, p)
				}
			}
			if !replaced {
				nextProfiles = append(nextProfiles, *req.Profile)
			}
		case "delete":
			targetName := strings.TrimSpace(req.Name)
			removed := false
			for _, p := range curProfiles {
				if strings.EqualFold(strings.TrimSpace(p.Name), targetName) {
					removed = true
					continue
				}
				nextProfiles = append(nextProfiles, p)
			}
			if !removed {
				return nil, fmt.Errorf("未找到名为 %q 的过滤规则组", targetName)
			}
			// 删除规则组前校验是否仍被搜索/订阅/洗版场景绑定引用
			for _, sceneKey := range []string{"SearchFilterRuleGroups", "SubscribeFilterRuleGroups", "BestVersionFilterRuleGroups"} {
				names := LoadSceneFilterRuleGroups(ctx, a.deps.DB, sceneKey)
				for _, bound := range names {
					if strings.EqualFold(strings.TrimSpace(bound), targetName) {
						return nil, fmt.Errorf("过滤规则组 %q 仍被场景配置 %s 引用，请先通过 scene_bindings 解绑后再删除", targetName, sceneKey)
					}
				}
			}
		}

		knownCustom := LoadCustomFilterRules(ctx, a.deps.DB)
		if err := filter.ValidateStructuredFilterProfilesWithCustomRules(nextProfiles, knownCustom); err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, err)
		}
		res.Diagnostics = filter.DiagnoseStructuredFilterProfiles(nextProfiles, knownCustom)
		res.Count = len(nextProfiles)
		res.UpdatedKeys = []string{"StructuredFilterProfiles"}
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：共 %d 个过滤规则组", len(nextProfiles))
			res.Snapshot = map[string]any{"profiles": nextProfiles}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, "StructuredFilterProfiles", nextProfiles); err != nil {
			return nil, fmt.Errorf("写入 StructuredFilterProfiles 失败: %w", err)
		}
		srv.reloadPhase2OnConfigChange(ctx, "StructuredFilterProfiles")
		a.publishConfigUpdated(ctx, actor, "StructuredFilterProfiles")
		res.Message = fmt.Sprintf("已保存并热重载 %d 个过滤规则组", len(nextProfiles))
		return res, nil

	case "custom_rules":
		curRules := LoadCustomFilterRules(ctx, a.deps.DB)
		nextRules := make([]domain.CustomFilterRule, 0, len(curRules)+1)
		switch req.Action {
		case "replace":
			nextRules = append(nextRules, req.CustomRules...)
		case "upsert":
			if req.CustomRule == nil {
				return nil, fmt.Errorf("%w: 缺少 custom_rule 对象", mcp.ErrInvalidArgument)
			}
			targetID := strings.TrimSpace(req.CustomRule.ID)
			replaced := false
			for _, r := range curRules {
				if strings.TrimSpace(r.ID) == targetID {
					nextRules = append(nextRules, *req.CustomRule)
					replaced = true
				} else {
					nextRules = append(nextRules, r)
				}
			}
			if !replaced {
				nextRules = append(nextRules, *req.CustomRule)
			}
		case "delete":
			targetID := strings.TrimSpace(req.ID)
			removed := false
			for _, r := range curRules {
				if strings.TrimSpace(r.ID) == targetID {
					removed = true
					continue
				}
				nextRules = append(nextRules, r)
			}
			if !removed {
				return nil, fmt.Errorf("未找到 ID 为 %q 的自定义过滤规则", targetID)
			}
		}

		if err := filter.ValidateCustomFilterRules(nextRules); err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, err)
		}
		if conflictMsg := srv.checkCustomFilterRuleReferences(ctx, nextRules); conflictMsg != "" {
			return nil, errors.New(conflictMsg)
		}
		res.Diagnostics = filter.DiagnoseStructuredFilterProfiles(LoadStructuredFilterProfiles(ctx, a.deps.DB), nextRules)
		res.Count = len(nextRules)
		res.UpdatedKeys = []string{"CustomFilterRules"}
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：共 %d 条自定义过滤规则", len(nextRules))
			res.Snapshot = map[string]any{"custom_rules": nextRules}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, "CustomFilterRules", nextRules); err != nil {
			return nil, fmt.Errorf("写入 CustomFilterRules 失败: %w", err)
		}
		srv.reloadPhase2OnConfigChange(ctx, "CustomFilterRules")
		a.publishConfigUpdated(ctx, actor, "CustomFilterRules")
		res.Message = fmt.Sprintf("已保存并热重载 %d 条自定义过滤规则", len(nextRules))
		return res, nil

	case "scene_bindings":
		profiles := LoadStructuredFilterProfiles(ctx, a.deps.DB)
		sceneKeyMap := map[string]string{
			"search":       "SearchFilterRuleGroups",
			"subscribe":    "SubscribeFilterRuleGroups",
			"best_version": "BestVersionFilterRuleGroups",
		}
		orderedScenes := []string{"search", "subscribe", "best_version"}
		// 先全量校验，避免部分写入
		for _, scene := range orderedScenes {
			names, exists := req.SceneBindings[scene]
			if !exists {
				continue
			}
			cfgKey := sceneKeyMap[scene]
			if err := filter.ValidateScenarioFilterRuleGroups(cfgKey, names, profiles); err != nil {
				return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, err)
			}
		}
		updatedKeys := make([]string, 0, len(req.SceneBindings))
		for _, scene := range orderedScenes {
			names, exists := req.SceneBindings[scene]
			if !exists {
				continue
			}
			cfgKey := sceneKeyMap[scene]
			updatedKeys = append(updatedKeys, cfgKey)
			if !req.DryRun {
				if err := a.deps.DB.SetConfig(ctx, cfgKey, names); err != nil {
					return nil, fmt.Errorf("写入 %s 失败: %w", cfgKey, err)
				}
			}
		}
		res.UpdatedKeys = updatedKeys
		res.Count = len(updatedKeys)
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：将更新 %d 个场景规则绑定", len(updatedKeys))
			res.Snapshot = map[string]any{"scene_bindings": req.SceneBindings}
			return res, nil
		}
		for _, k := range updatedKeys {
			srv.reloadPhase2OnConfigChange(ctx, k)
		}
		a.publishConfigUpdated(ctx, actor, updatedKeys...)
		res.Message = fmt.Sprintf("已保存并热重载 %d 个场景规则绑定", len(updatedKeys))
		return res, nil

	case "subscribe_category_rules":
		anySlice := make([]any, len(req.SubscribeCategoryRules))
		for i, m := range req.SubscribeCategoryRules {
			anySlice[i] = m
		}
		if errMsg := validateSubscribeAutofillSetting("SubscribeCategoryRules", anySlice); errMsg != "" {
			return nil, fmt.Errorf("%w: %s", mcp.ErrInvalidArgument, errMsg)
		}
		res.UpdatedKeys = []string{"SubscribeCategoryRules"}
		res.Count = len(req.SubscribeCategoryRules)
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：共 %d 条分类订阅规则", len(req.SubscribeCategoryRules))
			res.Snapshot = map[string]any{"subscribe_category_rules": req.SubscribeCategoryRules}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, "SubscribeCategoryRules", req.SubscribeCategoryRules); err != nil {
			return nil, fmt.Errorf("写入 SubscribeCategoryRules 失败: %w", err)
		}
		a.publishConfigUpdated(ctx, actor, "SubscribeCategoryRules")
		res.Message = fmt.Sprintf("已保存 %d 条分类订阅规则", len(req.SubscribeCategoryRules))
		return res, nil

	case "defaults":
		fieldToKey := map[string]string{
			"default_movie_subscribe":   "DefaultMovieSubscribeConfig",
			"default_tv_subscribe":      "DefaultTvSubscribeConfig",
			"filter_subscribe_strategy": "FilterSubscribeStrategy",
			"torrents_priority":         "TorrentsPriority",
			"search_strategy":           "SearchStrategy",
		}
		orderedFields := []string{
			"default_movie_subscribe",
			"default_tv_subscribe",
			"filter_subscribe_strategy",
			"torrents_priority",
			"search_strategy",
		}
		updatedKeys := make([]string, 0, len(req.Defaults))
		for _, field := range orderedFields {
			val, exists := req.Defaults[field]
			if !exists {
				continue
			}
			cfgKey := fieldToKey[field]
			rawBody, err := json.Marshal(val)
			if err != nil {
				return nil, fmt.Errorf("%w: %s JSON 编码失败: %v", mcp.ErrInvalidArgument, field, err)
			}
			if status, msg := srv.validateSystemSettingValue(ctx, cfgKey, rawBody, true, val); status != 0 {
				return nil, fmt.Errorf("%w: %s", mcp.ErrInvalidArgument, msg)
			}
			updatedKeys = append(updatedKeys, cfgKey)
		}
		res.UpdatedKeys = updatedKeys
		res.Count = len(updatedKeys)
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：将更新 %d 项默认过滤/订阅策略", len(updatedKeys))
			res.Snapshot = map[string]any{"defaults": req.Defaults}
			return res, nil
		}
		for _, field := range orderedFields {
			val, exists := req.Defaults[field]
			if !exists {
				continue
			}
			cfgKey := fieldToKey[field]
			if err := a.deps.DB.SetConfig(ctx, cfgKey, val); err != nil {
				return nil, fmt.Errorf("写入 %s 失败: %w", cfgKey, err)
			}
		}
		a.publishConfigUpdated(ctx, actor, updatedKeys...)
		res.Message = fmt.Sprintf("已保存 %d 项默认过滤/订阅策略", len(updatedKeys))
		return res, nil
	}

	return nil, fmt.Errorf("%w: 未知 target %q", mcp.ErrInvalidArgument, req.Target)
}

func (a *mcpRuleAdapter) TestFilterRules(ctx context.Context, req mcp.FilterRuleTestRequest) (map[string]any, error) {
	switch req.Mode {
	case "diagnose":
		profiles := req.Profiles
		if !req.HasProfiles {
			if a.deps.DB != nil {
				profiles = LoadStructuredFilterProfiles(ctx, a.deps.DB)
			} else if a.deps.FilterEngine != nil {
				profiles = a.deps.FilterEngine.ListProfiles()
			}
		}
		customRules := req.CustomRules
		if !req.HasCustom {
			if a.deps.DB != nil {
				customRules = LoadCustomFilterRules(ctx, a.deps.DB)
			} else if a.deps.FilterEngine != nil {
				customRules = a.deps.FilterEngine.ListCustomRules()
			}
		}
		report := filter.DiagnoseStructuredFilterProfiles(profiles, customRules)
		return map[string]any{
			"mode":   "diagnose",
			"report": report,
		}, nil

	case "single":
		var dlFactor float64
		var freeleechLabel string
		if req.HasFree {
			dlFactor, freeleechLabel = resolveRuleTestPromo(req.FreePercent)
		}
		var parsed *domain.ParsedMedia
		if a.deps.Recognizer != nil {
			parsed, _ = a.deps.Recognizer.Parse(ctx, req.Title, req.Subtitle, nil, false)
		}
		if parsed == nil {
			parsed = &domain.ParsedMedia{OrgString: req.Title, Subtitle: req.Subtitle, Title: req.Title, Type: domain.MediaTypeUnknown}
		}
		ti := &domain.TorrentInfo{
			Title:                req.Title,
			Description:          req.Subtitle,
			Seeders:              req.Seeders,
			DownloadVolumeFactor: dlFactor,
			Freeleech:            freeleechLabel,
		}
		if a.deps.FilterEngine != nil && req.ProfileName != "" {
			if p, ok := a.deps.FilterEngine.GetProfile(req.ProfileName); ok {
				if verr := filter.ValidateStructuredFilterProfile(p); verr != nil {
					return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, verr)
				}
			}
		}
		var (
			decision *domain.FilterDecision
			evalErr  error
		)
		if a.deps.Filter != nil {
			if ma, ok := a.deps.Filter.(domain.MediaAwareTorrentFilter); ok {
				var mtype domain.MediaType
				if req.MediaType != "" {
					mtype = domain.NormalizeMediaType(req.MediaType)
					if mtype == domain.MediaTypeUnknown {
						return nil, fmt.Errorf("%w: 无效的 media_type %q", mcp.ErrInvalidArgument, req.MediaType)
					}
				} else if parsed.Type != domain.MediaTypeUnknown {
					mtype = parsed.Type
				}
				scene := req.Scene
				if scene == "" {
					scene = "subscribe"
				}
				decision, evalErr = ma.EvaluateForMedia(ctx, req.ProfileName, domain.FilterMediaContext{
					MediaType: mtype,
					Category:  req.Category,
					Scene:     scene,
				}, parsed, ti)
			} else {
				decision, evalErr = a.deps.Filter.Evaluate(ctx, req.ProfileName, parsed, ti)
			}
		}
		if evalErr != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, evalErr)
		}
		if decision == nil {
			decision = &domain.FilterDecision{Passed: true, TierIndex: 0, TierCount: 1, EncodedPriority: domain.EncodePriority(1, 0, 0)}
		}
		return map[string]any{
			"mode":         "single",
			"matched":      decision.Passed,
			"priority":     decision.EncodedPriority,
			"parsed":       parsed,
			"decision":     decision,
			"filter_trace": decision,
		}, nil

	case "pk":
		var prof domain.StructuredFilterProfile
		if req.InlineProfile != nil {
			prof = *req.InlineProfile
		} else {
			trimmedName := strings.TrimSpace(req.ProfileName)
			isDefaultAlias := trimmedName == "" || strings.EqualFold(trimmedName, "default") || trimmedName == "默认"
			isBuiltin4KAlias := trimmedName == "默认 4K 洗版" || trimmedName == "默认4K洗版"
			if isDefaultAlias || isBuiltin4KAlias {
				if a.deps.FilterEngine != nil && trimmedName != "" {
					if p, ok := a.deps.FilterEngine.GetProfile(trimmedName); ok {
						if !p.Enabled {
							if isBuiltin4KAlias {
								return nil, fmt.Errorf("%w: 过滤规则组 %q 未启用或不可用", mcp.ErrInvalidArgument, trimmedName)
							}
							prof = filter.DefaultStructuredProfile()
						} else {
							prof = p
						}
					} else {
						prof = filter.DefaultStructuredProfile()
					}
				} else {
					prof = filter.DefaultStructuredProfile()
				}
			} else if a.deps.FilterEngine != nil {
				p, ok := a.deps.FilterEngine.GetProfile(trimmedName)
				if !ok {
					return nil, fmt.Errorf("%w: 未找到过滤规则组: %s", mcp.ErrInvalidArgument, trimmedName)
				}
				if !p.Enabled {
					return nil, fmt.Errorf("%w: 过滤规则组 %q 未启用或不可用", mcp.ErrInvalidArgument, trimmedName)
				}
				prof = p
			} else {
				return nil, fmt.Errorf("%w: 未找到过滤规则组: %s", mcp.ErrInvalidArgument, trimmedName)
			}
		}

		cands := make([]filter.RankedCandidate, 0, len(req.Candidates))
		for i, c := range req.Candidates {
			var pm *domain.ParsedMedia
			if a.deps.Recognizer != nil {
				pm, _ = a.deps.Recognizer.Parse(ctx, c.Title, c.Subtitle, nil, false)
			}
			dlFactor, freeleechLabel := resolveRuleTestPromo(c.FreePercent)
			cands = append(cands, filter.RankedCandidate{
				Index:  i,
				Parsed: pm,
				Torrent: &domain.TorrentInfo{
					Title:                c.Title,
					Description:          c.Subtitle,
					Size:                 c.SizeBytes,
					Seeders:              c.Seeders,
					SiteName:             c.SiteName,
					DownloadVolumeFactor: dlFactor,
					Freeleech:            freeleechLabel,
				},
			})
		}

		var (
			ranked []filter.RankedCandidate
			pkErr  error
		)
		if a.deps.FilterEngine != nil {
			ranked, pkErr = a.deps.FilterEngine.EvaluatePKForScene(prof, req.Scene, cands)
		} else {
			ranked, pkErr = filter.EvaluatePK(prof, cands)
		}
		if pkErr != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, pkErr)
		}
		return map[string]any{
			"mode":    "pk",
			"profile": prof.Name,
			"results": ranked,
		}, nil
	}

	return nil, fmt.Errorf("%w: 不支持的 mode %q", mcp.ErrInvalidArgument, req.Mode)
}

func (a *mcpRuleAdapter) GetRecognitionWords(ctx context.Context, section string) (*mcp.RecognitionWordsSnapshot, error) {
	if section == "" {
		section = "all"
	}
	snap := &mcp.RecognitionWordsSnapshot{Section: section}
	includeAll := section == "all"

	if includeAll || section == "custom_identifiers" {
		snap.CustomIdentifiers = a.readStringListConfig(ctx, "CustomIdentifiers", true)
	}
	if includeAll || section == "custom_release_groups" {
		snap.CustomReleaseGroups = a.readStringListConfig(ctx, "CustomReleaseGroups", false)
	}
	if includeAll || section == "content_variant_rules" {
		snap.ContentVariantRules = a.readStringListConfig(ctx, "ContentVariantRules", false)
	}
	if includeAll || section == "episode_format_rules" {
		rules := a.helperServer().loadConfigMapSlice(ctx, "EpisodeFormatRules")
		if rules == nil {
			rules = []map[string]any{}
		}
		snap.EpisodeFormatRules = rules
	}
	if includeAll || section == "transfer_exclude_words" {
		snap.TransferExcludeWords = a.readStringListConfig(ctx, "TransferExcludeWords", false)
	}
	if includeAll || section == "transfer_exclude_tags" {
		snap.TransferExcludeTags = a.readStringListConfig(ctx, "TransferExcludeTags", false)
	}
	if includeAll || section == "customization" {
		snap.Customization = a.readStringListConfig(ctx, "Customization", false)
		snap.CustomizationMarkers = a.readStringListConfig(ctx, "CustomizationMarkers", false)
	}
	if includeAll || section == "rename_formats" {
		snap.MovieRenameFormat = a.readEnvOrConfigString(ctx, "MOVIE_RENAME_FORMAT")
		snap.TVRenameFormat = a.readEnvOrConfigString(ctx, "TV_RENAME_FORMAT")
	}

	return snap, nil
}

func mergeWordList(existing, incoming []string, mode string, preserveReplaceTrailingSpace bool) []string {
	normalize := func(s string) (string, bool) {
		noCR := strings.TrimRight(s, "\r\n")
		trimmed := strings.TrimSpace(noCR)
		if trimmed == "" {
			return "", false
		}
		if preserveReplaceTrailingSpace && strings.Contains(noCR, "=>") {
			return strings.TrimLeft(noCR, " \t"), true
		}
		return trimmed, true
	}

	switch mode {
	case "append":
		seen := make(map[string]struct{}, len(existing)+len(incoming))
		out := make([]string, 0, len(existing)+len(incoming))
		for _, item := range existing {
			if s, ok := normalize(item); ok {
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					out = append(out, s)
				}
			}
		}
		for _, item := range incoming {
			if s, ok := normalize(item); ok {
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					out = append(out, s)
				}
			}
		}
		return out
	case "remove":
		drop := make(map[string]struct{}, len(incoming))
		for _, item := range incoming {
			if s, ok := normalize(item); ok {
				drop[s] = struct{}{}
			}
		}
		out := make([]string, 0, len(existing))
		for _, item := range existing {
			if s, ok := normalize(item); ok {
				if _, rm := drop[s]; !rm {
					out = append(out, s)
				}
			}
		}
		return out
	default: // replace
		seen := make(map[string]struct{}, len(incoming))
		out := make([]string, 0, len(incoming))
		for _, item := range incoming {
			if s, ok := normalize(item); ok {
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					out = append(out, s)
				}
			}
		}
		return out
	}
}

func (a *mcpRuleAdapter) UpdateRecognitionWords(ctx context.Context, actor string, req mcp.RecognitionWordsUpdateRequest) (*mcp.RecognitionWordsUpdateResult, error) {
	if a.deps.DB == nil {
		return nil, errors.New("数据库未装配，无法编辑识别词与整理规则")
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()

	srv := a.helperServer()
	res := &mcp.RecognitionWordsUpdateResult{
		Success: true,
		DryRun:  req.DryRun,
		Target:  req.Target,
		Mode:    req.Mode,
	}

	switch req.Target {
	case "rename_formats":
		updatedKeys := make([]string, 0, 2)
		snapshot := map[string]any{}
		if req.MovieRenameFormat != nil {
			if errMsg := validateRenameFormatTemplate(*req.MovieRenameFormat, false); errMsg != "" {
				return nil, fmt.Errorf("%w: %s", mcp.ErrInvalidArgument, errMsg)
			}
			updatedKeys = append(updatedKeys, "MOVIE_RENAME_FORMAT")
			snapshot["movie_rename_format"] = *req.MovieRenameFormat
		}
		if req.TVRenameFormat != nil {
			if errMsg := validateRenameFormatTemplate(*req.TVRenameFormat, true); errMsg != "" {
				return nil, fmt.Errorf("%w: %s", mcp.ErrInvalidArgument, errMsg)
			}
			updatedKeys = append(updatedKeys, "TV_RENAME_FORMAT")
			snapshot["tv_rename_format"] = *req.TVRenameFormat
		}
		res.UpdatedKeys = updatedKeys
		res.Count = len(updatedKeys)
		if req.DryRun {
			res.Message = "重命名模板渲染校验通过（dry_run 未落盘）"
			res.Snapshot = snapshot
			return res, nil
		}
		saveEnvKey := func(envKey, val string) error {
			dbKey := config.EnvConfigKeyPrefix + envKey
			if err := a.deps.DB.SetConfig(ctx, dbKey, val); err != nil {
				return err
			}
			if _, bareExists, _ := a.deps.DB.GetConfig(ctx, envKey); bareExists {
				_ = a.deps.DB.SetConfig(ctx, envKey, val)
			}
			return nil
		}
		if req.MovieRenameFormat != nil {
			if err := saveEnvKey("MOVIE_RENAME_FORMAT", *req.MovieRenameFormat); err != nil {
				return nil, fmt.Errorf("写入 MOVIE_RENAME_FORMAT 失败: %w", err)
			}
		}
		if req.TVRenameFormat != nil {
			if err := saveEnvKey("TV_RENAME_FORMAT", *req.TVRenameFormat); err != nil {
				return nil, fmt.Errorf("写入 TV_RENAME_FORMAT 失败: %w", err)
			}
		}
		a.publishConfigUpdated(ctx, actor, updatedKeys...)
		res.Message = fmt.Sprintf("已保存 %d 项重命名模板配置", len(updatedKeys))
		return res, nil

	case "episode_format_rules":
		raw, err := json.Marshal(req.EpisodeRules)
		if err != nil {
			return nil, fmt.Errorf("%w: episode_format_rules 序列化失败: %v", mcp.ErrInvalidArgument, err)
		}
		var parsedRules []metainfo.EpisodeFormatRule
		if err := json.Unmarshal(raw, &parsedRules); err != nil {
			return nil, fmt.Errorf("%w: episode_format_rules 字段格式无效: %v", mcp.ErrInvalidArgument, err)
		}
		for idx, r := range parsedRules {
			pat := strings.TrimSpace(r.Pattern)
			if pat == "" {
				return nil, fmt.Errorf("%w: episode_format_rules 第 %d 条 pattern 不能为空", mcp.ErrInvalidArgument, idx+1)
			}
			if _, rerr := regexp.Compile(pat); rerr != nil {
				return nil, fmt.Errorf("%w: episode_format_rules 第 %d 条正则语法无效: %v", mcp.ErrInvalidArgument, idx+1, rerr)
			}
		}
		res.UpdatedKeys = []string{"EpisodeFormatRules"}
		res.Count = len(parsedRules)
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：共 %d 条集数格式规则", len(parsedRules))
			res.Snapshot = map[string]any{"episode_format_rules": parsedRules}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, "EpisodeFormatRules", parsedRules); err != nil {
			return nil, fmt.Errorf("写入 EpisodeFormatRules 失败: %w", err)
		}
		srv.reloadPhase2OnConfigChange(ctx, "EpisodeFormatRules")
		a.publishConfigUpdated(ctx, actor, "EpisodeFormatRules")
		res.Message = fmt.Sprintf("已保存并热重载 %d 条集数格式规则", len(parsedRules))
		return res, nil

	default:
		keyMap := map[string]struct {
			cfgKey            string
			preserveTrailSpc  bool
			reloadLexOnChange bool
		}{
			"custom_identifiers":     {"CustomIdentifiers", true, true},
			"custom_release_groups":  {"CustomReleaseGroups", false, true},
			"content_variant_rules":  {"ContentVariantRules", false, true},
			"transfer_exclude_words": {"TransferExcludeWords", false, false},
			"transfer_exclude_tags":  {"TransferExcludeTags", false, false},
			"customization":          {"Customization", false, true},
			"customization_markers":  {"CustomizationMarkers", false, true},
		}
		meta, ok := keyMap[req.Target]
		if !ok {
			return nil, fmt.Errorf("%w: 不支持的 target %q", mcp.ErrInvalidArgument, req.Target)
		}
		existing := a.readStringListConfig(ctx, meta.cfgKey, meta.preserveTrailSpc)
		merged := mergeWordList(existing, req.Items, req.Mode, meta.preserveTrailSpc)
		res.UpdatedKeys = []string{meta.cfgKey}
		res.Count = len(merged)
		if req.DryRun {
			res.Message = fmt.Sprintf("校验通过（dry_run 未落盘）：%s 共 %d 条", meta.cfgKey, len(merged))
			res.Snapshot = map[string]any{req.Target: merged}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, meta.cfgKey, merged); err != nil {
			return nil, fmt.Errorf("写入 %s 失败: %w", meta.cfgKey, err)
		}
		if meta.reloadLexOnChange {
			srv.reloadPhase2OnConfigChange(ctx, meta.cfgKey)
		}
		a.publishConfigUpdated(ctx, actor, meta.cfgKey)
		res.Message = fmt.Sprintf("已保存 %s（共 %d 条）", meta.cfgKey, len(merged))
		return res, nil
	}
}

func (a *mcpRuleAdapter) GetCategoryRules(ctx context.Context, includeDirectories bool) (*mcp.CategoryRulesSnapshot, error) {
	srv := a.helperServer()
	rawYAML, cfg, source := srv.readCategoryState(ctx)
	cfgMap := map[string]any{
		"movie": cfg.Movie,
		"tv":    cfg.TV,
	}
	snap := &mcp.CategoryRulesSnapshot{
		Source: source,
		YAML:   rawYAML,
		Config: cfgMap,
	}
	if includeDirectories {
		dirs := srv.loadConfigMapSlice(ctx, "Directories")
		if dirs == nil {
			dirs = []map[string]any{}
		}
		snap.Directories = dirs
	}
	return snap, nil
}

func decodeCategorySectionRules(raw any) ([]metainfo.CategoryRule, error) {
	if raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	// 优先按有序数组 []CategoryRule 解码
	var list []metainfo.CategoryRule
	if err := json.Unmarshal(b, &list); err == nil {
		return list, nil
	}
	// 兼容对象映射 {"华语电影": {"original_language": "zh,cn"}}（无条件的兜底分类自动排到末尾）
	var obj map[string]map[string]any
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(obj))
	for k := range obj {
		names = append(names, k)
	}
	sort.Strings(names)
	var withCond, fallback []metainfo.CategoryRule
	for _, name := range names {
		condMap := obj[name]
		var conds map[string]string
		if len(condMap) > 0 {
			conds = make(map[string]string, len(condMap))
			for ck, cv := range condMap {
				if cv == nil {
					continue
				}
				conds[ck] = fmt.Sprint(cv)
			}
		}
		rule := metainfo.CategoryRule{Name: name, Conditions: conds}
		if len(conds) == 0 {
			fallback = append(fallback, rule)
		} else {
			withCond = append(withCond, rule)
		}
	}
	return append(withCond, fallback...), nil
}

func (a *mcpRuleAdapter) UpdateCategoryRules(ctx context.Context, actor string, req mcp.CategoryRulesUpdateRequest) (*mcp.CategoryRulesUpdateResult, error) {
	if a.deps.DB == nil {
		return nil, errors.New("数据库未装配，无法编辑二级分类或目录规则")
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()

	srv := a.helperServer()
	res := &mcp.CategoryRulesUpdateResult{
		Success: true,
		DryRun:  req.DryRun,
		Target:  req.Target,
		Action:  req.Action,
	}

	switch req.Target {
	case "category":
		var (
			cfg         metainfo.CategoryConfig
			rawOverride string
		)
		if strings.TrimSpace(req.YAML) != "" {
			parsed, err := metainfo.ParseCategoryYAML(req.YAML)
			if err != nil {
				return nil, fmt.Errorf("%w: 二级分类 YAML 解析失败: %v", mcp.ErrInvalidArgument, err)
			}
			cfg = parsed
			rawOverride = req.YAML
		} else {
			_, curCfg, _ := srv.readCategoryState(ctx)
			cfg = curCfg
			if req.Movie != nil {
				mv, err := decodeCategorySectionRules(req.Movie)
				if err != nil {
					return nil, fmt.Errorf("%w: movie 二级分类结构无效: %v", mcp.ErrInvalidArgument, err)
				}
				cfg.Movie = mv
			}
			if req.TV != nil {
				tv, err := decodeCategorySectionRules(req.TV)
				if err != nil {
					return nil, fmt.Errorf("%w: tv 二级分类结构无效: %v", mcp.ErrInvalidArgument, err)
				}
				cfg.TV = tv
			}
		}
		clean, err := metainfo.ValidateAndNormalizeCategoryConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", mcp.ErrInvalidArgument, err)
		}
		res.UpdatedKeys = []string{CategoryConfigKey}
		res.Count = len(clean.Movie) + len(clean.TV)
		if req.DryRun {
			res.Message = fmt.Sprintf("二级分类策略校验通过（dry_run 未落盘）：电影 %d 类 / 剧集 %d 类", len(clean.Movie), len(clean.TV))
			res.Snapshot = map[string]any{
				"yaml":   metainfo.RenderCategoryYAML(clean),
				"config": map[string]any{"movie": clean.Movie, "tv": clean.TV},
			}
			return res, nil
		}
		if err := srv.saveCategoryConfig(ctx, clean, rawOverride); err != nil {
			return nil, err
		}
		if a.deps.Logs != nil {
			a.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已通过 MCP 更新二级分类策略",
				"movie_categories", len(clean.Movie),
				"tv_categories", len(clean.TV),
				"actor", actor,
			)
		}
		res.Message = fmt.Sprintf("已保存并热重载二级分类策略（电影 %d 类 / 剧集 %d 类）", len(clean.Movie), len(clean.TV))
		return res, nil

	case "directories":
		curDirs := srv.loadConfigMapSlice(ctx, "Directories")
		nextDirs := make([]map[string]any, 0, len(curDirs)+1)
		switch req.Action {
		case "replace":
			nextDirs = append(nextDirs, req.Directories...)
		case "upsert":
			if req.Directory == nil {
				return nil, fmt.Errorf("%w: 缺少 directory 对象", mcp.ErrInvalidArgument)
			}
			targetName := strings.TrimSpace(firstNonEmptyMapStr(req.Directory, "name"))
			if targetName == "" {
				return nil, fmt.Errorf("%w: directory.name 不能为空", mcp.ErrInvalidArgument)
			}
			replaced := false
			for _, d := range curDirs {
				if strings.EqualFold(strings.TrimSpace(firstNonEmptyMapStr(d, "name")), targetName) {
					nextDirs = append(nextDirs, req.Directory)
					replaced = true
				} else {
					nextDirs = append(nextDirs, d)
				}
			}
			if !replaced {
				nextDirs = append(nextDirs, req.Directory)
			}
		case "delete":
			targetName := strings.TrimSpace(req.Name)
			removed := false
			for _, d := range curDirs {
				if strings.EqualFold(strings.TrimSpace(firstNonEmptyMapStr(d, "name")), targetName) {
					removed = true
					continue
				}
				nextDirs = append(nextDirs, d)
			}
			if !removed {
				return nil, fmt.Errorf("未找到名为 %q 的目录规则", targetName)
			}
		}

		anySlice := make([]any, len(nextDirs))
		for i, d := range nextDirs {
			anySlice[i] = d
		}
		if status, msg := srv.validateDirectoriesSetting(anySlice); status != 0 {
			return nil, fmt.Errorf("%w: %s", mcp.ErrInvalidArgument, msg)
		}
		res.UpdatedKeys = []string{"Directories"}
		res.Count = len(nextDirs)
		if req.DryRun {
			res.Message = fmt.Sprintf("目录规则校验通过（dry_run 未落盘）：共 %d 条", len(nextDirs))
			res.Snapshot = map[string]any{"directories": nextDirs}
			return res, nil
		}
		if err := a.deps.DB.SetConfig(ctx, "Directories", nextDirs); err != nil {
			return nil, fmt.Errorf("写入 Directories 失败: %w", err)
		}
		if a.deps.StrmWriter != nil {
			a.deps.StrmWriter.SetProtectedBoundaryDirs(srv.collectProtectedLibraryAndStrmRoots(ctx, true))
		}
		a.publishConfigUpdated(ctx, actor, "Directories")
		res.Message = fmt.Sprintf("已保存 %d 条目录整理规则", len(nextDirs))
		return res, nil
	}

	return nil, fmt.Errorf("%w: 不支持的 target %q", mcp.ErrInvalidArgument, req.Target)
}
