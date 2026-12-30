package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func decodeJSONInto(v any, dst any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func optionalMap(args map[string]any, key string) (map[string]any, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, false, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("%w: 参数 %s 必须是对象类型", ErrInvalidArgument, key)
	}
	return m, true, nil
}

func optionalMapSlice(args map[string]any, key string) ([]map[string]any, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, false, nil
	}
	switch arr := v.(type) {
	case []map[string]any:
		return arr, true, nil
	case []any:
		out := make([]map[string]any, 0, len(arr))
		for idx, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, false, fmt.Errorf("%w: 参数 %s 第 %d 项必须是对象类型", ErrInvalidArgument, key, idx+1)
			}
			out = append(out, m)
		}
		return out, true, nil
	default:
		return nil, false, fmt.Errorf("%w: 参数 %s 必须是对象数组", ErrInvalidArgument, key)
	}
}

func optionalFloat64(args map[string]any, key string) (float64, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false, fmt.Errorf("%w: 参数 %s 必须是有效数值", ErrInvalidArgument, key)
		}
		return n, true, nil
	case int:
		return float64(n), true, nil
	case int64:
		return float64(n), true, nil
	default:
		return 0, false, fmt.Errorf("%w: 参数 %s 必须是数值类型", ErrInvalidArgument, key)
	}
}

func (s *Server) toolFilterRulesGet(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	section, err := optionalString(args, "section")
	if err != nil {
		return "", err
	}
	section = strings.ToLower(strings.TrimSpace(section))
	if section == "" {
		section = "all"
	}
	switch section {
	case "all", "profiles", "custom_rules", "scene_bindings", "subscribe_category_rules", "defaults":
	default:
		return "", fmt.Errorf("%w: 不支持的 section %q（仅支持 all|profiles|custom_rules|scene_bindings|subscribe_category_rules|defaults）", ErrInvalidArgument, section)
	}
	snap, err := s.backend.Rules.GetFilterRules(ctx, section)
	if err != nil {
		return "", err
	}
	return mustJSON(snap), nil
}

func (s *Server) toolFilterRulesUpdate(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	target, err := requireNonEmptyString(args, "target")
	if err != nil {
		return "", err
	}
	target = strings.ToLower(strings.TrimSpace(target))
	switch target {
	case "profiles", "custom_rules", "scene_bindings", "subscribe_category_rules", "defaults":
	default:
		return "", fmt.Errorf("%w: 不支持的 target %q", ErrInvalidArgument, target)
	}
	action, err := optionalString(args, "action")
	if err != nil {
		return "", err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "replace"
	}
	switch action {
	case "replace", "upsert", "delete":
	default:
		return "", fmt.Errorf("%w: 不支持的 action %q（仅支持 replace|upsert|delete）", ErrInvalidArgument, action)
	}
	dryRun, err := optionalBool(args, "dry_run", false)
	if err != nil {
		return "", err
	}
	idVal, err := optionalString(args, "id")
	if err != nil {
		return "", err
	}
	nameVal, err := optionalString(args, "name")
	if err != nil {
		return "", err
	}

	req := FilterRulesUpdateRequest{
		Target: target,
		Action: action,
		DryRun: dryRun,
		ID:     strings.TrimSpace(idVal),
		Name:   strings.TrimSpace(nameVal),
	}

	switch target {
	case "profiles":
		switch action {
		case "replace":
			rawList, exists, merr := optionalMapSlice(args, "profiles")
			if merr != nil {
				return "", merr
			}
			if !exists {
				return "", fmt.Errorf("%w: target=profiles 且 action=replace 时必须提供 profiles 数组", ErrInvalidArgument)
			}
			var profiles []domain.StructuredFilterProfile
			if err := decodeJSONInto(rawList, &profiles); err != nil {
				return "", fmt.Errorf("%w: profiles 结构解析失败: %v", ErrInvalidArgument, err)
			}
			req.Profiles = profiles
		case "upsert":
			rawObj, exists, merr := optionalMap(args, "profile")
			if merr != nil {
				return "", merr
			}
			if !exists {
				return "", fmt.Errorf("%w: target=profiles 且 action=upsert 时必须提供 profile 对象", ErrInvalidArgument)
			}
			var prof domain.StructuredFilterProfile
			if err := decodeJSONInto(rawObj, &prof); err != nil {
				return "", fmt.Errorf("%w: profile 结构解析失败: %v", ErrInvalidArgument, err)
			}
			if strings.TrimSpace(prof.Name) == "" {
				return "", fmt.Errorf("%w: profile.name 不能为空", ErrInvalidArgument)
			}
			req.Profile = &prof
		case "delete":
			if req.Name == "" {
				return "", fmt.Errorf("%w: target=profiles 且 action=delete 时必须提供 name", ErrInvalidArgument)
			}
		}

	case "custom_rules":
		switch action {
		case "replace":
			rawList, exists, merr := optionalMapSlice(args, "custom_rules")
			if merr != nil {
				return "", merr
			}
			if !exists {
				return "", fmt.Errorf("%w: target=custom_rules 且 action=replace 时必须提供 custom_rules 数组", ErrInvalidArgument)
			}
			var rules []domain.CustomFilterRule
			if err := decodeJSONInto(rawList, &rules); err != nil {
				return "", fmt.Errorf("%w: custom_rules 结构解析失败: %v", ErrInvalidArgument, err)
			}
			req.CustomRules = rules
		case "upsert":
			rawObj, exists, merr := optionalMap(args, "custom_rule")
			if merr != nil {
				return "", merr
			}
			if !exists {
				return "", fmt.Errorf("%w: target=custom_rules 且 action=upsert 时必须提供 custom_rule 对象", ErrInvalidArgument)
			}
			var rule domain.CustomFilterRule
			if err := decodeJSONInto(rawObj, &rule); err != nil {
				return "", fmt.Errorf("%w: custom_rule 结构解析失败: %v", ErrInvalidArgument, err)
			}
			if strings.TrimSpace(rule.ID) == "" {
				return "", fmt.Errorf("%w: custom_rule.id 不能为空", ErrInvalidArgument)
			}
			req.CustomRule = &rule
		case "delete":
			if req.ID == "" {
				return "", fmt.Errorf("%w: target=custom_rules 且 action=delete 时必须提供 id", ErrInvalidArgument)
			}
		}

	case "scene_bindings":
		if action != "replace" {
			return "", fmt.Errorf("%w: target=scene_bindings 仅支持 action=replace", ErrInvalidArgument)
		}
		rawObj, exists, merr := optionalMap(args, "scene_bindings")
		if merr != nil {
			return "", merr
		}
		if !exists || len(rawObj) == 0 {
			return "", fmt.Errorf("%w: target=scene_bindings 必须提供非空 scene_bindings 对象", ErrInvalidArgument)
		}
		bindings := make(map[string][]string, len(rawObj))
		for k, rawVal := range rawObj {
			nk := strings.ToLower(strings.TrimSpace(k))
			switch nk {
			case "search", "subscribe", "best_version":
			default:
				return "", fmt.Errorf("%w: scene_bindings 包含不支持的场景键 %q（仅支持 search|subscribe|best_version）", ErrInvalidArgument, k)
			}
			subArgs := map[string]any{"v": rawVal}
			list, lerr := optionalStringSlice(subArgs, "v")
			if lerr != nil {
				return "", fmt.Errorf("%w: scene_bindings.%s 必须是字符串数组", ErrInvalidArgument, nk)
			}
			if list == nil {
				list = []string{}
			}
			bindings[nk] = list
		}
		req.SceneBindings = bindings

	case "subscribe_category_rules":
		if action != "replace" {
			return "", fmt.Errorf("%w: target=subscribe_category_rules 仅支持 action=replace", ErrInvalidArgument)
		}
		rawList, exists, merr := optionalMapSlice(args, "subscribe_category_rules")
		if merr != nil {
			return "", merr
		}
		if !exists {
			return "", fmt.Errorf("%w: target=subscribe_category_rules 必须提供 subscribe_category_rules 数组", ErrInvalidArgument)
		}
		req.SubscribeCategoryRules = rawList

	case "defaults":
		if action != "replace" {
			return "", fmt.Errorf("%w: target=defaults 仅支持 action=replace", ErrInvalidArgument)
		}
		rawObj, exists, merr := optionalMap(args, "defaults")
		if merr != nil {
			return "", merr
		}
		if !exists || len(rawObj) == 0 {
			return "", fmt.Errorf("%w: target=defaults 必须提供非空 defaults 对象", ErrInvalidArgument)
		}
		allowedDefaults := map[string]bool{
			"default_movie_subscribe":   true,
			"default_tv_subscribe":      true,
			"filter_subscribe_strategy": true,
			"torrents_priority":         true,
			"search_strategy":           true,
		}
		cleanDefaults := make(map[string]any, len(rawObj))
		for k, v := range rawObj {
			nk := strings.ToLower(strings.TrimSpace(k))
			if !allowedDefaults[nk] {
				return "", fmt.Errorf("%w: defaults 不支持的字段 %q", ErrInvalidArgument, k)
			}
			cleanDefaults[nk] = v
		}
		req.Defaults = cleanDefaults
	}

	actor := ""
	if principal != nil {
		actor = principal.Username
	}
	res, err := s.backend.Rules.UpdateFilterRules(ctx, actor, req)
	if err != nil {
		return "", err
	}
	return mustJSON(res), nil
}

func (s *Server) toolFilterRulesTest(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	mode, err := optionalString(args, "mode")
	if err != nil {
		return "", err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "single"
	}
	switch mode {
	case "single", "pk", "diagnose":
	default:
		return "", fmt.Errorf("%w: 不支持的 mode %q（仅支持 single|pk|diagnose）", ErrInvalidArgument, mode)
	}
	profileName, err := optionalString(args, "profile_name")
	if err != nil {
		return "", err
	}
	scene, err := optionalString(args, "scene")
	if err != nil {
		return "", err
	}
	scene = strings.ToLower(strings.TrimSpace(scene))
	if scene != "" && scene != "search" && scene != "subscribe" && scene != "best_version" {
		return "", fmt.Errorf("%w: 不支持的 scene %q（仅支持 search|subscribe|best_version）", ErrInvalidArgument, scene)
	}
	mediaTypeStr, err := optionalString(args, "media_type")
	if err != nil {
		return "", err
	}
	category, err := optionalString(args, "category")
	if err != nil {
		return "", err
	}
	title, err := optionalString(args, "title")
	if err != nil {
		return "", err
	}
	subtitle, err := optionalString(args, "subtitle")
	if err != nil {
		return "", err
	}
	seedersPtr, err := optionalNonNegIntPtr(args, "seeders")
	if err != nil {
		return "", err
	}
	freePct, hasFree, err := optionalFloat64(args, "free_percent")
	if err != nil {
		return "", err
	}
	if hasFree && (freePct < 0 || freePct > 100) {
		return "", fmt.Errorf("%w: free_percent 必须在 0 到 100 之间", ErrInvalidArgument)
	}

	req := FilterRuleTestRequest{
		Mode:        mode,
		ProfileName: strings.TrimSpace(profileName),
		Scene:       scene,
		MediaType:   strings.TrimSpace(mediaTypeStr),
		Category:    strings.TrimSpace(category),
		Title:       strings.TrimSpace(title),
		Subtitle:    strings.TrimSpace(subtitle),
		FreePercent: freePct,
		HasFree:     hasFree,
	}
	if seedersPtr != nil {
		req.Seeders = *seedersPtr
	}

	if rawProf, ok, merr := optionalMap(args, "inline_profile"); merr != nil {
		return "", merr
	} else if ok {
		var prof domain.StructuredFilterProfile
		if err := decodeJSONInto(rawProf, &prof); err != nil {
			return "", fmt.Errorf("%w: inline_profile 结构无效: %v", ErrInvalidArgument, err)
		}
		req.InlineProfile = &prof
	}

	switch mode {
	case "single":
		if req.Title == "" {
			return "", fmt.Errorf("%w: mode=single 必须提供 title", ErrInvalidArgument)
		}
	case "pk":
		rawCands, ok, merr := optionalMapSlice(args, "candidates")
		if merr != nil {
			return "", merr
		}
		if !ok || len(rawCands) == 0 {
			return "", fmt.Errorf("%w: mode=pk 必须提供非空 candidates 数组", ErrInvalidArgument)
		}
		var cands []FilterRuleTestCandidate
		if err := decodeJSONInto(rawCands, &cands); err != nil {
			return "", fmt.Errorf("%w: candidates 结构无效: %v", ErrInvalidArgument, err)
		}
		for idx, c := range cands {
			if strings.TrimSpace(c.Title) == "" {
				return "", fmt.Errorf("%w: candidates 第 %d 项缺少 title", ErrInvalidArgument, idx+1)
			}
			if c.Seeders < 0 || c.SizeBytes < 0 {
				return "", fmt.Errorf("%w: candidates 第 %d 项 seeders/size_bytes 不能为负数", ErrInvalidArgument, idx+1)
			}
			if math.IsNaN(c.FreePercent) || math.IsInf(c.FreePercent, 0) || c.FreePercent < 0 || c.FreePercent > 100 {
				return "", fmt.Errorf("%w: candidates 第 %d 项 free_percent 必须在 0~100 之间", ErrInvalidArgument, idx+1)
			}
		}
		req.Candidates = cands
	case "diagnose":
		if rawProfs, ok, merr := optionalMapSlice(args, "profiles"); merr != nil {
			return "", merr
		} else if ok {
			var profs []domain.StructuredFilterProfile
			if err := decodeJSONInto(rawProfs, &profs); err != nil {
				return "", fmt.Errorf("%w: profiles 结构无效: %v", ErrInvalidArgument, err)
			}
			req.Profiles = profs
			req.HasProfiles = true
		}
		if rawRules, ok, merr := optionalMapSlice(args, "custom_rules"); merr != nil {
			return "", merr
		} else if ok {
			var rules []domain.CustomFilterRule
			if err := decodeJSONInto(rawRules, &rules); err != nil {
				return "", fmt.Errorf("%w: custom_rules 结构无效: %v", ErrInvalidArgument, err)
			}
			req.CustomRules = rules
			req.HasCustom = true
		}
	}

	res, err := s.backend.Rules.TestFilterRules(ctx, req)
	if err != nil {
		return "", err
	}
	return mustJSON(res), nil
}

func (s *Server) toolRecognitionWordsGet(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	section, err := optionalString(args, "section")
	if err != nil {
		return "", err
	}
	section = strings.ToLower(strings.TrimSpace(section))
	if section == "" {
		section = "all"
	}
	switch section {
	case "all", "custom_identifiers", "custom_release_groups", "content_variant_rules",
		"episode_format_rules", "transfer_exclude_words", "transfer_exclude_tags",
		"customization", "rename_formats":
	default:
		return "", fmt.Errorf("%w: 不支持的 section %q", ErrInvalidArgument, section)
	}
	snap, err := s.backend.Rules.GetRecognitionWords(ctx, section)
	if err != nil {
		return "", err
	}
	return mustJSON(snap), nil
}

func (s *Server) toolRecognitionWordsUpdate(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	target, err := requireNonEmptyString(args, "target")
	if err != nil {
		return "", err
	}
	target = strings.ToLower(strings.TrimSpace(target))
	switch target {
	case "custom_identifiers", "custom_release_groups", "content_variant_rules",
		"episode_format_rules", "transfer_exclude_words", "transfer_exclude_tags",
		"customization", "customization_markers", "rename_formats":
	default:
		return "", fmt.Errorf("%w: 不支持的 target %q", ErrInvalidArgument, target)
	}
	mode, err := optionalString(args, "mode")
	if err != nil {
		return "", err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "replace"
	}
	switch mode {
	case "replace", "append", "remove":
	default:
		return "", fmt.Errorf("%w: 不支持的 mode %q（仅支持 replace|append|remove）", ErrInvalidArgument, mode)
	}
	dryRun, err := optionalBool(args, "dry_run", false)
	if err != nil {
		return "", err
	}

	req := RecognitionWordsUpdateRequest{
		Target: target,
		Mode:   mode,
		DryRun: dryRun,
	}

	switch target {
	case "rename_formats":
		if mode != "replace" {
			return "", fmt.Errorf("%w: target=rename_formats 仅支持 mode=replace", ErrInvalidArgument)
		}
		if _, hasMovie := args["movie_rename_format"]; hasMovie {
			v, merr := optionalString(args, "movie_rename_format")
			if merr != nil {
				return "", merr
			}
			req.MovieRenameFormat = &v
		}
		if _, hasTV := args["tv_rename_format"]; hasTV {
			v, merr := optionalString(args, "tv_rename_format")
			if merr != nil {
				return "", merr
			}
			req.TVRenameFormat = &v
		}
		if req.MovieRenameFormat == nil && req.TVRenameFormat == nil {
			return "", fmt.Errorf("%w: target=rename_formats 至少提供 movie_rename_format 或 tv_rename_format 之一", ErrInvalidArgument)
		}
	case "episode_format_rules":
		if mode != "replace" {
			return "", fmt.Errorf("%w: target=episode_format_rules 仅支持 mode=replace", ErrInvalidArgument)
		}
		rawList, ok, merr := optionalMapSlice(args, "episode_format_rules")
		if merr != nil {
			return "", merr
		}
		if !ok {
			return "", fmt.Errorf("%w: target=episode_format_rules 必须提供 episode_format_rules 数组", ErrInvalidArgument)
		}
		req.EpisodeRules = rawList
	default:
		if _, hasItems := args["items"]; !hasItems {
			return "", fmt.Errorf("%w: target=%s 必须提供 items 字符串数组", ErrInvalidArgument, target)
		}
		items, lerr := optionalStringSlice(args, "items")
		if lerr != nil {
			return "", lerr
		}
		if items == nil {
			items = []string{}
		}
		req.Items = items
	}

	actor := ""
	if principal != nil {
		actor = principal.Username
	}
	res, err := s.backend.Rules.UpdateRecognitionWords(ctx, actor, req)
	if err != nil {
		return "", err
	}
	return mustJSON(res), nil
}

func (s *Server) toolCategoryRulesGet(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	includeDirs, err := optionalBool(args, "include_directories", false)
	if err != nil {
		return "", err
	}
	snap, err := s.backend.Rules.GetCategoryRules(ctx, includeDirs)
	if err != nil {
		return "", err
	}
	return mustJSON(snap), nil
}

func (s *Server) toolCategoryRulesUpdate(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	if s.backend == nil || s.backend.Rules == nil {
		return "", errors.New("规则管理后端未装配")
	}
	target, err := optionalString(args, "target")
	if err != nil {
		return "", err
	}
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" {
		target = "category"
	}
	if target != "category" && target != "directories" {
		return "", fmt.Errorf("%w: 不支持的 target %q（仅支持 category|directories）", ErrInvalidArgument, target)
	}
	action, err := optionalString(args, "action")
	if err != nil {
		return "", err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "replace"
	}
	if action != "replace" && action != "upsert" && action != "delete" {
		return "", fmt.Errorf("%w: 不支持的 action %q（仅支持 replace|upsert|delete）", ErrInvalidArgument, action)
	}
	dryRun, err := optionalBool(args, "dry_run", false)
	if err != nil {
		return "", err
	}

	req := CategoryRulesUpdateRequest{
		Target: target,
		Action: action,
		DryRun: dryRun,
	}

	switch target {
	case "category":
		if action != "replace" {
			return "", fmt.Errorf("%w: target=category 仅支持 action=replace", ErrInvalidArgument)
		}
		yamlStr, yerr := optionalString(args, "yaml")
		if yerr != nil {
			return "", yerr
		}
		movieVal, hasMovie := args["movie"]
		if hasMovie && movieVal == nil {
			hasMovie = false
		}
		if hasMovie {
			switch movieVal.(type) {
			case []any, []map[string]any, map[string]any:
			default:
				return "", fmt.Errorf("%w: 参数 movie 必须是分类规则数组或映射对象", ErrInvalidArgument)
			}
		}
		tvVal, hasTV := args["tv"]
		if hasTV && tvVal == nil {
			hasTV = false
		}
		if hasTV {
			switch tvVal.(type) {
			case []any, []map[string]any, map[string]any:
			default:
				return "", fmt.Errorf("%w: 参数 tv 必须是分类规则数组或映射对象", ErrInvalidArgument)
			}
		}
		if strings.TrimSpace(yamlStr) == "" && !hasMovie && !hasTV {
			return "", fmt.Errorf("%w: target=category 至少需提供 yaml 或 movie/tv 结构化配置", ErrInvalidArgument)
		}
		req.YAML = yamlStr
		if hasMovie {
			req.Movie = movieVal
		}
		if hasTV {
			req.TV = tvVal
		}
	case "directories":
		switch action {
		case "replace":
			dirs, ok, derr := optionalMapSlice(args, "directories")
			if derr != nil {
				return "", derr
			}
			if !ok {
				return "", fmt.Errorf("%w: target=directories 且 action=replace 时必须提供 directories 数组", ErrInvalidArgument)
			}
			req.Directories = dirs
		case "upsert":
			dirObj, ok, derr := optionalMap(args, "directory")
			if derr != nil {
				return "", derr
			}
			if !ok {
				return "", fmt.Errorf("%w: target=directories 且 action=upsert 时必须提供 directory 对象", ErrInvalidArgument)
			}
			req.Directory = dirObj
		case "delete":
			nameStr, nerr := requireNonEmptyString(args, "name")
			if nerr != nil {
				return "", nerr
			}
			req.Name = strings.TrimSpace(nameStr)
		}
	}

	actor := ""
	if principal != nil {
		actor = principal.Username
	}
	res, err := s.backend.Rules.UpdateCategoryRules(ctx, actor, req)
	if err != nil {
		return "", err
	}
	return mustJSON(res), nil
}
