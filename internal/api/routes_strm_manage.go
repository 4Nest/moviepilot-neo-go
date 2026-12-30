package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func (s *Server) currentStrmRuntimeConfig(r *http.Request) StrmRuntimeConfig {
	return LoadStrmRuntimeConfig(r.Context(), s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
}

func (s *Server) strmOutputDirGuardOptions() domain.PathGuardOptions {
	opts := s.localPathGuardOptions(false, false)
	if defRoot := strings.TrimSpace(s.deps.DefaultStrmRoot); defRoot != "" && !domain.HasDotDotSegment(defRoot) {
		cleanDef := filepath.Clean(defRoot)
		if filepath.IsAbs(cleanDef) && cleanDef != "/" && cleanDef != "." {
			isExactProtected := strings.EqualFold(filepath.ToSlash(cleanDef), "/config")
			for _, pd := range opts.ProtectedDirs {
				if strings.EqualFold(filepath.Clean(pd), cleanDef) {
					isExactProtected = true
					break
				}
			}
			if !isExactProtected {
				opts.AllowedSubtrees = []string{cleanDef}
			}
		}
	}
	return opts
}

func (s *Server) validateSafeStrmOutputDir(rawDir string) (string, int, string) {
	opts := s.strmOutputDirGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(rawDir, opts)
	if status != domain.PathStatusOK {
		return "", status, msg
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", http.StatusForbidden, "禁止将受保护的系统或配置目录及其上级目录设为 STRM 输出目录"
	}
	return clean, 0, ""
}

func (s *Server) handleCloudStrmGetConfig(w http.ResponseWriter, r *http.Request) {
	rtCfg := s.currentStrmRuntimeConfig(r)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    rtCfg,
	})
}

func (s *Server) handleCloudStrmSaveConfig(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var rawBody json.RawMessage
	if err := decodeJSONBody(r, &rawBody); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 配置参数无效")
		return
	}
	trimmedRaw := bytes.TrimSpace(rawBody)
	if len(trimmedRaw) == 0 || bytes.Equal(trimmedRaw, []byte("null")) || trimmedRaw[0] != '{' {
		writeDetailError(w, http.StatusBadRequest, "STRM 配置参数必须为非空 JSON 对象")
		return
	}
	var req struct {
		StrmOutputDir        *string                    `json:"strm_output_dir"`
		StrmURLTemplate      *string                    `json:"strm_url_template"`
		PublicURL            *string                    `json:"public_url"`
		StrmFollowSubtitles  *bool                      `json:"strm_follow_subtitles"`
		StrmSyncMode         *string                    `json:"strm_sync_mode"`
		StrmNumThreads       *int                       `json:"strm_num_threads"`
		StrmMetadataCopyer   *string                    `json:"strm_metadata_copyer_mode"`
		StrmMetadataExt      *string                    `json:"strm_metadata_ext"`
		StrmMetadataCovered  *bool                      `json:"strm_metadata_covered"`
		LifeEventIntervalSec *int                       `json:"lifeevent_interval_sec"`
		Audit12LibsCron      *string                    `json:"audit_12libs_cron"`
		StrmFilter           *strm.StrmFilterConfig     `json:"strm_filter"`
		StrmDeleteFuse       *strm.StrmDeleteFuseConfig `json:"strm_delete_fuse"`
	}
	if err := json.Unmarshal(trimmedRaw, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("STRM 配置参数无效: %v", err))
		return
	}

	var cleanOutDir string
	if req.StrmOutputDir != nil {
		dirVal := strings.TrimSpace(*req.StrmOutputDir)
		if dirVal != "" {
			cleanDir, status, msg := s.validateSafeStrmOutputDir(dirVal)
			if status != 0 {
				writeDetailError(w, status, fmt.Sprintf("非法的本地 STRM 输出目录(%s): %s", dirVal, msg))
				return
			}
			cleanOutDir = cleanDir
		}
	}
	if req.StrmURLTemplate != nil {
		requireSig := s.deps.StrmWriter != nil && s.deps.StrmWriter.HasSigningSecret()
		if err := strm.ValidateURLTemplate(*req.StrmURLTemplate, requireSig); err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var cleanPublicURL string
	if req.PublicURL != nil {
		var err error
		cleanPublicURL, err = ValidateOptionalPublicBaseURL(*req.PublicURL)
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var cleanStrmFilter *strm.StrmFilterConfig
	if req.StrmFilter != nil {
		norm, ferr := strm.NormalizeStrmFilterConfig(*req.StrmFilter)
		if ferr != nil {
			writeDetailError(w, http.StatusBadRequest, ferr.Error())
			return
		}
		cleanStrmFilter = &norm
	}
	var cleanStrmDeleteFuse *strm.StrmDeleteFuseConfig
	if req.StrmDeleteFuse != nil {
		norm, ferr := strm.NormalizeStrmDeleteFuseConfig(*req.StrmDeleteFuse)
		if ferr != nil {
			writeDetailError(w, http.StatusBadRequest, ferr.Error())
			return
		}
		cleanStrmDeleteFuse = &norm
	}

	ctx := r.Context()
	if req.StrmSyncMode != nil {
		sm := strings.ToLower(strings.TrimSpace(*req.StrmSyncMode))
		switch strm.GenerateMode(sm) {
		case "", strm.GenerateModeIncremental, strm.GenerateModeOverwrite, strm.GenerateModeSyncClean, strm.GenerateModeDirectoryTree:
			*req.StrmSyncMode = sm
		default:
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的 strm_sync_mode: %s", *req.StrmSyncMode))
			return
		}
	}
	if req.StrmNumThreads != nil {
		if *req.StrmNumThreads < 1 || *req.StrmNumThreads > 64 {
			writeDetailError(w, http.StatusBadRequest, "strm_num_threads 必须在 1~64 之间")
			return
		}
	}
	strmCfgDirty := req.StrmOutputDir != nil || req.StrmURLTemplate != nil ||
		req.StrmFollowSubtitles != nil || req.StrmSyncMode != nil || req.StrmNumThreads != nil ||
		req.StrmMetadataCopyer != nil || req.StrmMetadataExt != nil || req.StrmMetadataCovered != nil ||
		req.LifeEventIntervalSec != nil || req.Audit12LibsCron != nil || req.StrmFilter != nil || req.StrmDeleteFuse != nil
	if strmCfgDirty {
		merged := make(map[string]any)
		if raw, ok, err := s.deps.DB.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
			if m, isM := raw.(map[string]any); isM {
				for k, v := range m {
					merged[k] = v
				}
			} else if b, merr := json.Marshal(raw); merr == nil {
				_ = json.Unmarshal(b, &merged)
			}
		}
		if req.StrmOutputDir != nil && cleanOutDir != "" {
			merged["strm_output_dir"] = cleanOutDir
		}
		if req.StrmURLTemplate != nil {
			merged["strm_url_template"] = strings.TrimSpace(*req.StrmURLTemplate)
		}
		if req.StrmFollowSubtitles != nil {
			merged["strm_follow_subtitles"] = *req.StrmFollowSubtitles
		}
		if req.StrmSyncMode != nil {
			merged["strm_sync_mode"] = *req.StrmSyncMode
		}
		if req.StrmNumThreads != nil {
			merged["strm_num_threads"] = *req.StrmNumThreads
		}
		if req.StrmMetadataCopyer != nil {
			merged["strm_metadata_copyer_mode"] = strings.TrimSpace(*req.StrmMetadataCopyer)
		}
		if req.StrmMetadataExt != nil {
			merged["strm_metadata_ext"] = strings.TrimSpace(*req.StrmMetadataExt)
		}
		if req.StrmMetadataCovered != nil {
			merged["strm_metadata_covered"] = *req.StrmMetadataCovered
		}
		if req.LifeEventIntervalSec != nil {
			interval := *req.LifeEventIntervalSec
			if interval < 30 {
				interval = 30
			}
			merged["lifeevent_interval_sec"] = interval
		}
		if req.Audit12LibsCron != nil {
			if cron := strings.TrimSpace(*req.Audit12LibsCron); cron != "" {
				merged["audit_12libs_cron"] = cron
			}
		}
		if cleanStrmFilter != nil {
			merged["strm_filter"] = *cleanStrmFilter
		}
		if cleanStrmDeleteFuse != nil {
			merged["strm_delete_fuse"] = *cleanStrmDeleteFuse
		}
		delete(merged, "public_url")
		merged = sanitizeU115StrmConfigMap(merged)
		if err := s.deps.DB.SetConfig(ctx, U115StrmConfigKey, merged); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "保存 STRM 配置失败")
			return
		}
	}

	if req.PublicURL != nil {
		if _, err := SaveConfiguredPublicURL(ctx, s.deps.DB, cleanPublicURL); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "保存对外访问地址失败")
			return
		}
	}

	updated := s.currentStrmRuntimeConfig(r)
	if s.deps.StrmWriter != nil {
		proj := s.deps.StrmWriter.Projector()
		if strings.TrimSpace(updated.StrmOutputDir) != "" {
			proj.StrmRoot = updated.StrmOutputDir
		}
		s.deps.StrmWriter.UpdateConfig(proj, updated.EffectiveRedirectURL, updated.StrmURLTemplate)
	}
	if s.deps.Bus != nil {
		var updatedKeys []string
		if strmCfgDirty {
			updatedKeys = append(updatedKeys, U115StrmConfigKey)
		}
		if req.PublicURL != nil {
			updatedKeys = append(updatedKeys, MPPublicURLConfigKey)
		}
		if len(updatedKeys) == 1 {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": updatedKeys[0]})
		} else if len(updatedKeys) > 1 {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{
				"key":  U115StrmConfigKey,
				"keys": updatedKeys,
			})
		}
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "STRM 配置已保存并热生效",
		Data:    updated,
	})
}

func (s *Server) handleCloudStrmOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rtCfg := s.currentStrmRuntimeConfig(r)
	scope := resolveStrmServerScope(rtCfg, r.URL.Query().Get("server"))
	scoped := !scope.All

	var totalStrm, miReady, miPending, miFailed int64
	if s.deps.DB != nil {
		if scoped {
			if len(scope.Roots) > 0 {
				totalStrm, _ = s.deps.DB.CountStrmRecordsScoped(ctx, scope.Roots)
				miReady, miPending, miFailed, _ = s.deps.DB.CountStrmRecordMediaInfoStatsScoped(ctx, scope.Roots)
			}
		} else {
			totalStrm, _ = s.deps.DB.CountStrmRecords(ctx)
			miReady, miPending, miFailed, _ = s.deps.DB.CountStrmRecordMediaInfoStats(ctx)
		}
	}

	var genStatus strm.GenerateStatus
	if s.deps.StrmGenerator != nil {
		genStatus = s.deps.StrmGenerator.Status()
	}

	previewTpl := rtCfg.StrmURLTemplate
	hasTplParam := false
	if qTpl, hasParam := r.URL.Query()["template"]; hasParam {
		hasTplParam = true
		rawTpl := qTpl[0]
		requireSig := s.deps.StrmWriter != nil && s.deps.StrmWriter.HasSigningSecret()
		if err := strm.ValidateURLTemplate(rawTpl, requireSig); err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		previewTpl = strings.TrimSpace(rawTpl)
	}
	var publicURLOverride *string
	if qPub, hasParam := r.URL.Query()["public_url"]; hasParam {
		cleanPub, err := ValidateOptionalPublicBaseURL(qPub[0])
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		publicURLOverride = &cleanPub
	}

	previewResolved := RedirectBaseResolution{
		BaseURL:    rtCfg.EffectiveRedirectBase,
		Source:     rtCfg.RedirectBaseSource,
		IsFallback: rtCfg.RedirectBaseSource == RedirectBaseSourceFallback,
	}
	if hasTplParam || publicURLOverride != nil {
		previewResolved = ResolveEffectiveRedirectBaseURLWithOverride(ctx, s.deps.DB, previewTpl, publicURLOverride, s.deps.DefaultRedirectBaseURL)
	}

	sampleURL := ""
	if s.deps.StrmWriter != nil {
		sampleRel, _ := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv")
		sampleStorage := NormalizeCloudStorageSlug(r.URL.Query().Get("storage"))
		if sampleStorage == "" {
			sampleStorage = "u115"
		}
		sampleInput := strm.WriteInput{
			MediaRelPath: sampleRel,
			StorageSlug:  sampleStorage,
			CloudPath:    "/media/电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv",
		}
		if sampleStorage == "u139" {
			sampleInput.RemoteFileID = "Y3B2f139demofileid8899"
		} else if sampleStorage == "guangya" {
			sampleInput.RemoteFileID = "GY9f2a88demofileid7766"
		} else {
			sampleInput.PickCode = "ea1b2c3d4e5f"
		}
		sampleURL = s.deps.StrmWriter.PreviewRedirectURL(previewResolved.BaseURL, previewTpl, sampleInput)
	}

	respCfg := rtCfg
	if scoped {
		respCfg.EffectiveMappings = scope.Mappings
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"config":                  respCfg,
			"public_url":              rtCfg.PublicURL,
			"effective_redirect_base": previewResolved.BaseURL,
			"redirect_base_source":    previewResolved.Source,
			"mappings":                respCfg.EffectiveMappings,
			"custom_mappings":         rtCfg.CustomMappings,
			"total_strm":              totalStrm,
			"mediainfo_ready":         miReady,
			"mediainfo_pending":       miPending,
			"mediainfo_failed":        miFailed,
			"sample_strm_url":         sampleURL,
			"generate_status":         genStatus,
			"server":                  scope.Server,
			"scoped_roots":            scope.Roots,
			"scoped_partitions":       scope.Partitions,
		},
	})
}

// validateStagingCloudPrefixes 校验并规范化 STRM 中转目录前缀，严格拒绝根目录 "/"、路径穿越及 NUL。
func validateStagingCloudPrefixes(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, sp := range raw {
		trimmed := strings.TrimSpace(sp)
		if trimmed == "" {
			continue
		}
		if strings.ContainsRune(trimmed, '\x00') || domain.HasDotDotSegment(trimmed) {
			return nil, fmt.Errorf("非法的 STRM 中转目录前缀(%s)：包含路径穿越或非法字符", trimmed)
		}
		norm := normalizeCloudDir(trimmed)
		if norm == "" || norm == "/" {
			return nil, fmt.Errorf("非法的 STRM 中转目录前缀(%s)：禁止将根目录 \"/\" 设为中转前缀", trimmed)
		}
		key := strings.ToLower(norm)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

func (s *Server) handleCloudStrmSaveMappings(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var rawBody json.RawMessage
	if err := decodeJSONBody(r, &rawBody); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	trimmedRaw := bytes.TrimSpace(rawBody)
	if len(trimmedRaw) == 0 || bytes.Equal(trimmedRaw, []byte("null")) || trimmedRaw[0] != '{' {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数必须为非空 JSON 对象")
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmedRaw, &rawFields); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	if rawCM, hasCM := rawFields["custom_mappings"]; hasCM && bytes.Equal(bytes.TrimSpace(rawCM), []byte("null")) {
		writeDetailError(w, http.StatusBadRequest, "custom_mappings 不能为 null（清空请显式传入 []）")
		return
	}
	if rawSP, hasSP := rawFields["staging_prefixes"]; hasSP && bytes.Equal(bytes.TrimSpace(rawSP), []byte("null")) {
		writeDetailError(w, http.StatusBadRequest, "staging_prefixes 不能为 null（清空请显式传入 []）")
		return
	}
	var req struct {
		CustomMappings  *[]strm.SyncMapping `json:"custom_mappings"`
		StagingPrefixes *[]string           `json:"staging_prefixes"`
	}
	if err := json.Unmarshal(trimmedRaw, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "STRM 映射参数无效")
		return
	}
	ctx := r.Context()
	// 合并写回 U115StrmConfig，保留原有其他字段
	merged := make(map[string]any)
	if raw, ok, err := s.deps.DB.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
		if m, isM := raw.(map[string]any); isM {
			for k, v := range m {
				merged[k] = v
			}
		} else if b, merr := json.Marshal(raw); merr == nil {
			_ = json.Unmarshal(b, &merged)
		}
	}
	rtCfg := s.currentStrmRuntimeConfig(r)
	effectiveStaging := rtCfg.StagingPrefixes
	var cleanStaging []string
	if req.StagingPrefixes != nil {
		validated, verr := validateStagingCloudPrefixes(*req.StagingPrefixes)
		if verr != nil {
			writeDetailError(w, http.StatusBadRequest, verr.Error())
			return
		}
		cleanStaging = validated
		effectiveStaging = cleanStaging
	}
	if req.CustomMappings != nil {
		cleanCustom := make([]strm.SyncMapping, 0, len(*req.CustomMappings))
		for i, m := range *req.CustomMappings {
			cDir := normalizeCloudDir(m.CloudDir)
			if cDir == "" {
				continue
			}
			if strm.IsStagingCloudPath(cDir, effectiveStaging) {
				writeJSON(w, http.StatusOK, APIResponse{
					Success: false,
					Message: fmt.Sprintf("禁止将中转目录 %s 添加为 STRM 同步目录", cDir),
				})
				return
			}
			strmDir := strings.TrimSpace(m.StrmDir)
			if strmDir == "" {
				strmDir = DeriveMirrorStrmDir(rtCfg.StrmOutputDir, "/media", cDir)
			}
			cleanStrmDir, status, msg := s.validateSafeStrmOutputDir(strmDir)
			if status != 0 {
				writeDetailError(w, status, fmt.Sprintf("非法的本地 STRM 输出目录(%s): %s", strmDir, msg))
				return
			}
			strmDir = cleanStrmDir
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = cDir
			}
			rawSlug := strings.TrimSpace(m.StorageSlug)
			slug := "u115"
			if rawSlug != "" {
				slug = NormalizeCloudStorageSlug(rawSlug)
				if !IsSupportedCloudStorage(slug) {
					writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的云盘存储标识: %s（仅支持 u115 / u139 / guangya）", rawSlug))
					return
				}
			}
			id := strings.TrimSpace(m.ID)
			if id == "" {
				id = fmt.Sprintf("custom-%d", i+1)
			}
			cleanCustom = append(cleanCustom, strm.SyncMapping{
				ID:          id,
				Name:        name,
				Source:      "custom",
				StorageSlug: slug,
				CloudDir:    cDir,
				StrmDir:     strmDir,
				Enabled:     m.Enabled,
				AutoSync:    m.AutoSync,
				EmbyServer:  strings.TrimSpace(m.EmbyServer),
			})
		}
		merged["custom_mappings"] = cleanCustom
	}
	if req.StagingPrefixes != nil {
		merged["staging_prefixes"] = cleanStaging
	}
	merged = sanitizeU115StrmConfigMap(merged)
	if err := s.deps.DB.SetConfig(ctx, U115StrmConfigKey, merged); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "保存 STRM 映射失败")
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": U115StrmConfigKey})
	}
	updated := s.currentStrmRuntimeConfig(r)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "STRM 同步映射已保存并热生效",
		Data:    updated,
	})
}

func (s *Server) handleCloudStrmGenerate(w http.ResponseWriter, r *http.Request) {
	if s.deps.StrmGenerator == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 生成器未初始化"})
		return
	}
	var req struct {
		CloudDir    string `json:"cloud_dir"`
		StrmDir     string `json:"strm_dir"`
		StorageSlug string `json:"storage_slug"`
		Storage     string `json:"storage"`
		Mode        string `json:"mode"` // incremental | overwrite | sync_clean
		Sync        bool   `json:"sync"` // 可选同步执行（单测/小目录）
		Server      string `json:"server"`
	}
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("STRM 生成请求参数无效: %v", err))
		return
	}

	rtCfg := s.currentStrmRuntimeConfig(r)
	scope := resolveStrmServerScope(rtCfg, req.Server)
	scoped := !scope.All
	rawMode := strings.ToLower(strings.TrimSpace(req.Mode))
	if rawMode == "" && strings.EqualFold(strings.TrimSpace(rtCfg.StrmSyncMode), string(strm.GenerateModeDirectoryTree)) {
		rawMode = string(strm.GenerateModeDirectoryTree)
	}
	mode := strm.GenerateModeIncremental
	switch strm.GenerateMode(rawMode) {
	case "", strm.GenerateModeIncremental:
		mode = strm.GenerateModeIncremental
	case strm.GenerateModeOverwrite:
		mode = strm.GenerateModeOverwrite
	case strm.GenerateModeSyncClean:
		mode = strm.GenerateModeSyncClean
	case strm.GenerateModeDirectoryTree:
		mode = strm.GenerateModeDirectoryTree
	default:
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的 STRM 生成模式: %s（仅支持 incremental / overwrite / sync_clean / directory_tree）", req.Mode))
		return
	}

	var targets []strm.SyncMapping
	scopeMappings := rtCfg.EffectiveMappings
	if scoped {
		scopeMappings = scope.Mappings
	}
	if cDir := normalizeCloudDir(req.CloudDir); cDir != "" {
		if strm.IsStagingCloudPath(cDir, rtCfg.StagingPrefixes) {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "拒绝为中转目录生成 STRM：" + cDir})
			return
		}
		rawSlug := strings.TrimSpace(req.StorageSlug)
		if rawSlug == "" {
			rawSlug = strings.TrimSpace(req.Storage)
		}
		slug := "u115"
		if rawSlug != "" {
			slug = NormalizeCloudStorageSlug(rawSlug)
			if !IsSupportedCloudStorage(slug) {
				writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("不支持的云盘存储标识: %s（仅支持 u115 / u139 / guangya）", rawSlug))
				return
			}
		}
		strmDir := strings.TrimSpace(req.StrmDir)
		embyServer := strings.TrimSpace(req.Server)
		for _, m := range strm.FilterSyncMappingsByStorage(scopeMappings, slug) {
			if strings.EqualFold(normalizeCloudDir(m.CloudDir), cDir) {
				if strmDir == "" && strings.TrimSpace(m.StrmDir) != "" {
					strmDir = m.StrmDir
				}
				if embyServer == "" {
					embyServer = strings.TrimSpace(m.EmbyServer)
				}
				break
			}
		}
		if strmDir == "" {
			strmDir = DeriveMirrorStrmDir(rtCfg.StrmOutputDir, "/media", cDir)
		}
		targets = []strm.SyncMapping{{
			ID:          "adhoc",
			Name:        cDir,
			Source:      "custom",
			StorageSlug: slug,
			CloudDir:    cDir,
			StrmDir:     strmDir,
			Enabled:     true,
			AutoSync:    true,
			EmbyServer:  embyServer,
		}}
	} else {
		for _, m := range scopeMappings {
			if m.Enabled && strings.TrimSpace(m.CloudDir) != "" {
				targets = append(targets, m)
			}
		}
	}
	if len(targets) == 0 {
		msg := "没有可用的云盘目录映射，请先配置整理目录或自定义监控目录"
		if scoped {
			msg = fmt.Sprintf("媒体服务器 %s 没有可用的 STRM 映射", scope.Server)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: msg})
		return
	}
	var allowedForWriter []string
	if defRoot := strings.TrimSpace(s.deps.DefaultStrmRoot); defRoot != "" {
		allowedForWriter = append(allowedForWriter, filepath.Clean(defRoot))
	}
	if rtOut := strings.TrimSpace(rtCfg.StrmOutputDir); rtOut != "" {
		if cleanOut, st, _ := s.validateSafeStrmOutputDir(rtOut); st == 0 {
			allowedForWriter = append(allowedForWriter, cleanOut)
		}
	}
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled && strings.TrimSpace(m.StrmDir) != "" {
			if cleanDir, st, _ := s.validateSafeStrmOutputDir(m.StrmDir); st == 0 {
				allowedForWriter = append(allowedForWriter, cleanDir)
			}
		}
	}
	for i := range targets {
		cleanStrmDir, status, msg := s.validateSafeStrmOutputDir(targets[i].StrmDir)
		if status != 0 {
			writeDetailError(w, status, fmt.Sprintf("非法的本地 STRM 输出目录(%s): %s", targets[i].StrmDir, msg))
			return
		}
		targets[i].StrmDir = cleanStrmDir
		allowedForWriter = append(allowedForWriter, cleanStrmDir)
	}
	if s.deps.StrmWriter != nil {
		cfgDirs, dbFiles := s.protectedConfigAndDBPaths()
		// B-09：以并集方式确保本次目标目录与全部生效映射目录在白名单中，严禁单目录生成覆写缩小全局白名单
		s.deps.StrmWriter.EnsureAllowedStrmRoots(allowedForWriter, cfgDirs, dbFiles)
	}

	genReq := strm.GenerateRequest{
		Mappings:        targets,
		AllMappings:     rtCfg.EffectiveMappings,
		Mode:            mode,
		StagingPrefixes: rtCfg.StagingPrefixes,
		Filter:          rtCfg.StrmFilter,
		DeleteFuse:      rtCfg.StrmDeleteFuse,
		NumThreads:      rtCfg.StrmNumThreads,
	}
	var (
		status strm.GenerateStatus
		err    error
	)
	if req.Sync {
		status, err = s.deps.StrmGenerator.RunSync(r.Context(), genReq)
	} else {
		status, err = s.deps.StrmGenerator.StartAsync(r.Context(), genReq)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error(), Data: status})
		return
	}
	// BUG-236: 同步模式下即使 RunSync 未返回顶层 err，只要存在写入/索引错误（尤其全部失败），
	// 严禁返回误导性的 success=true，必须返回 success=false 并附带失败统计与错误详情。
	if req.Sync && status.Errors > 0 {
		var errMsg string
		if status.Created == 0 && status.Updated == 0 && status.Unchanged == 0 {
			errMsg = fmt.Sprintf("STRM 扫描生成失败：写入全部失败（失败 %d）", status.Errors)
		} else {
			errMsg = fmt.Sprintf("STRM 扫描生成存在失败：新建 %d / 更新 %d / 未变 %d / 失败 %d", status.Created, status.Updated, status.Unchanged, status.Errors)
		}
		if lastErr := strings.TrimSpace(status.LastError); lastErr != "" {
			errMsg += "：" + lastErr
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: errMsg,
			Data:    status,
		})
		return
	}
	msg := fmt.Sprintf("已启动 STRM 扫描生成（共 %d 个目录映射）", len(targets))
	if req.Sync {
		msg = fmt.Sprintf("STRM 扫描生成完成：新建 %d / 更新 %d / 未变 %d", status.Created, status.Updated, status.Unchanged)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data:    status,
	})
}

func (s *Server) handleCloudStrmGenerateStatus(w http.ResponseWriter, _ *http.Request) {
	var status strm.GenerateStatus
	if s.deps.StrmGenerator != nil {
		status = s.deps.StrmGenerator.Status()
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: status})
}

func (s *Server) handleCloudStrmGenerateCancel(w http.ResponseWriter, _ *http.Request) {
	if s.deps.StrmGenerator == nil || !s.deps.StrmGenerator.Cancel() {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "当前没有运行中的 STRM 生成任务"})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已发送取消指令"})
}

func (s *Server) handleCloudStrmRewrite(w http.ResponseWriter, r *http.Request) {
	if s.deps.StrmWriter == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 写入器未初始化"})
		return
	}
	var req struct {
		StrmURLTemplate *string `json:"strm_url_template"`
		PublicURL       *string `json:"public_url"`
		SaveTemplate    bool    `json:"save_template"`
	}
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("STRM 模板转换参数无效: %v", err))
		return
	}
	if req.StrmURLTemplate != nil {
		if err := strm.ValidateURLTemplate(*req.StrmURLTemplate, s.deps.StrmWriter.HasSigningSecret()); err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var cleanPublicURL string
	if req.PublicURL != nil {
		var err error
		cleanPublicURL, err = ValidateOptionalPublicBaseURL(*req.PublicURL)
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	ctx := r.Context()

	if req.SaveTemplate && s.deps.DB != nil {
		var savedKeys []string
		if req.StrmURLTemplate != nil {
			merged := make(map[string]any)
			if raw, ok, err := s.deps.DB.GetConfig(ctx, U115StrmConfigKey); err == nil && ok && raw != nil {
				if m, isM := raw.(map[string]any); isM {
					for k, v := range m {
						merged[k] = v
					}
				} else if b, merr := json.Marshal(raw); merr == nil {
					_ = json.Unmarshal(b, &merged)
				}
			}
			merged["strm_url_template"] = strings.TrimSpace(*req.StrmURLTemplate)
			merged = sanitizeU115StrmConfigMap(merged)
			if err := s.deps.DB.SetConfig(ctx, U115StrmConfigKey, merged); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "保存 STRM 格式配置失败")
				return
			}
			savedKeys = append(savedKeys, U115StrmConfigKey)
		}
		if req.PublicURL != nil {
			if _, err := SaveConfiguredPublicURL(ctx, s.deps.DB, cleanPublicURL); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "保存对外访问地址失败")
				return
			}
			savedKeys = append(savedKeys, MPPublicURLConfigKey)
		}
		if s.deps.Bus != nil && len(savedKeys) > 0 {
			if len(savedKeys) == 1 {
				s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": savedKeys[0]})
			} else {
				s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{
					"key":  U115StrmConfigKey,
					"keys": savedKeys,
				})
			}
		}
	}

	rtCfg := s.currentStrmRuntimeConfig(r)
	effectiveTpl := rtCfg.StrmURLTemplate
	effectiveBase := rtCfg.EffectiveRedirectURL
	if req.SaveTemplate && (req.StrmURLTemplate != nil || req.PublicURL != nil) {
		s.deps.StrmWriter.UpdateConfig(s.deps.StrmWriter.Projector(), effectiveBase, effectiveTpl)
	} else if !req.SaveTemplate && (req.StrmURLTemplate != nil || req.PublicURL != nil) {
		// B-09：save_template=false 仅在本次请求局部副本生效，严禁调用 UpdateConfig 污染全局共享模板
		if req.StrmURLTemplate != nil {
			effectiveTpl = strings.TrimSpace(*req.StrmURLTemplate)
		}
		var pubOverride *string
		if req.PublicURL != nil {
			pubOverride = &cleanPublicURL
		}
		effectiveBase = ResolveEffectiveRedirectBaseURLWithOverride(ctx, s.deps.DB, effectiveTpl, pubOverride, s.deps.DefaultRedirectBaseURL).BaseURL
	}

	stats, err := s.deps.StrmWriter.RewriteExistingKeepMtimeWithTemplate(ctx, effectiveBase, effectiveTpl)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: fmt.Sprintf("批量转换 STRM 失败: %v", err)})
		return
	}

	sampleRel, _ := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv")
	sampleURL := s.deps.StrmWriter.PreviewRedirectURL(effectiveBase, effectiveTpl, strm.WriteInput{
		MediaRelPath: sampleRel,
		StorageSlug:  "u115",
		PickCode:     "ea1b2c3d4e5f",
		CloudPath:    "/media/电影/外语电影/沙丘2 (2024) {tmdb-693134}/沙丘2 (2024) - [2160p] WEB-DL.H265.mkv",
	})

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("存量 STRM 转换完成（保留修改时间）：更新 %d / 未变 %d / 缺失 %d / 失败 %d",
			stats.Updated, stats.Unchanged, stats.SkippedMissing, stats.Failed),
		Data: map[string]any{
			"stats":           stats,
			"sample_strm_url": sampleURL,
		},
	})
}

// availableMediaInfoBackfillStorages 返回当前已登录且未触发风控熔断的可用云盘存储标识列表。
// 当 Cloud115、Cloud139 与 CloudGuangya 均未装配（如纯单测仅注入 mock StrmProber）时返回 filtered=false。
func (s *Server) availableMediaInfoBackfillStorages(ctx context.Context) (slugs []string, filtered bool) {
	if s.deps.Cloud115 == nil && s.deps.Cloud139 == nil && s.deps.CloudGuangya == nil {
		return nil, false
	}
	has115 := s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel())
	has139 := s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth()
	hasGuangya := s.deps.CloudGuangya != nil && s.deps.CloudGuangya.HasAuth()

	available := make([]string, 0, 12)
	if has115 && !s.deps.Cloud115.GuardState(ctx, "u115").Tripped {
		available = append(available, "u115", "115", "cloud115")
	}
	if has139 && !s.deps.Cloud139.GuardState(ctx, "u139").Tripped {
		available = append(available, "u139", "139", "139yun", "cloud139", "mobile139")
	}
	if hasGuangya && !s.deps.CloudGuangya.GuardState(ctx, "guangya").Tripped {
		available = append(available, "guangya", "guangyapan", "uguangya", "gyp", "gy")
	}
	return available, true
}

func (s *Server) handleCloudStrmMediaInfoBackfill(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil || s.deps.StrmProber == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "MediaInfo 探测器未初始化"})
		return
	}
	var req struct {
		Limit         int  `json:"limit"`
		IncludeFailed bool `json:"include_failed"`
	}
	_ = decodeJSONBody(r, &req)
	limit := req.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	ctx := r.Context()
	availableSlugs, filtered := s.availableMediaInfoBackfillStorages(ctx)
	if filtered && len(availableSlugs) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "当前无可用云盘存储（未登录或处于风控冷却），已跳过 MediaInfo 补全",
			Data: map[string]any{
				"total_checked":  0,
				"probed":         0,
				"failed":         0,
				"include_failed": req.IncludeFailed,
			},
		})
		return
	}
	var (
		pending []domain.StrmRecord
		err     error
	)
	if filtered {
		pending, err = s.deps.DB.ListMediaInfoBackfillStrmsForStorages(ctx, availableSlugs, req.IncludeFailed, limit)
	} else {
		pending, err = s.deps.DB.ListMediaInfoBackfillStrms(ctx, req.IncludeFailed, limit)
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询待补全 STRM 列表失败")
		return
	}
	probed, failed, skipped := 0, 0, 0
	for i := range pending {
		rec := pending[i]
		if filtered {
			slug := NormalizeCloudStorageSlug(rec.StorageSlug)
			if slug == "u139" {
				if s.deps.Cloud139 == nil || !s.deps.Cloud139.HasAuth() || s.deps.Cloud139.GuardState(ctx, "u139").Tripped {
					skipped++
					continue
				}
			} else if slug == "guangya" {
				if s.deps.CloudGuangya == nil || !s.deps.CloudGuangya.HasAuth() || s.deps.CloudGuangya.GuardState(ctx, "guangya").Tripped {
					skipped++
					continue
				}
			} else {
				if s.deps.Cloud115 == nil || (!s.deps.Cloud115.HasOpenAPIChannel() && !s.deps.Cloud115.HasCookieChannel()) || s.deps.Cloud115.GuardState(ctx, "u115").Tripped {
					skipped++
					continue
				}
			}
		}
		if s.deps.StrmProber.IsInProbeBackoff(&rec) {
			skipped++
			continue
		}
		if _, perr := s.deps.StrmProber.BackfillCloudMediaInfo(ctx, &rec); perr != nil {
			if errors.Is(perr, strm.ErrMediaInfoProbeBackoff) {
				skipped++
				continue
			}
			failed++
			continue
		}
		probed++
	}
	msg := fmt.Sprintf("P2 MediaInfo 补全完成：成功 %d 条，失败 %d 条", probed, failed)
	if req.IncludeFailed {
		msg = fmt.Sprintf("P2 MediaInfo 补全（含重试失败）完成：成功 %d 条，失败 %d 条", probed, failed)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"total_checked":  len(pending),
			"probed":         probed,
			"failed":         failed,
			"skipped":        skipped,
			"include_failed": req.IncludeFailed,
		},
	})
}

func (s *Server) handleCloudStrmRecordAction(w http.ResponseWriter, r *http.Request) {
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var req struct {
		ID       int64  `json:"id"`
		StrmPath string `json:"strm_path"`
		Action   string `json:"action"` // preview | heal | probe | delete
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "操作参数无效")
		return
	}
	ctx := r.Context()
	var (
		rec *domain.StrmRecord
		err error
	)
	if req.ID > 0 {
		rec, err = s.deps.DB.GetStrmByID(ctx, req.ID)
	} else if strings.TrimSpace(req.StrmPath) != "" {
		rec, err = s.deps.DB.GetStrmByPath(ctx, strings.TrimSpace(req.StrmPath))
	}
	if err != nil || rec == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到对应的 STRM 记录"})
		return
	}

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "preview":
		content := ""
		exists := false
		if raw, rerr := os.ReadFile(rec.StrmPath); rerr == nil {
			content = strings.TrimSpace(string(raw))
			exists = true
		}
		companions := listSiblingLocalCompanions(rec.StrmPath)
		mi := s.lookupStrmMediaInfoForPreview(ctx, rec)
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Data: map[string]any{
				"record":     rec,
				"exists":     exists,
				"content":    content,
				"companions": companions,
				"mediainfo":  mi,
			},
		})
	case "heal":
		if s.deps.PlayHealth == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "自愈引擎未初始化"})
			return
		}
		res, herr := s.deps.PlayHealth.Heal(ctx, rec.StrmPath)
		if herr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: herr.Error()})
			return
		}
		msg := "云端文件健康"
		switch res.Action {
		case "refreshed_pickcode":
			msg = "已刷新 pick_code 并原子重建 STRM"
		case "dead_link":
			msg = "云端源文件已不存在（判定为死链）"
		case "healthy":
			if miStatus, miErr := s.lookupStrmMediaInfoStatus(ctx, rec); miStatus == "failed" {
				res.MediaInfoStatus = miStatus
				res.MediaInfoError = miErr
				msg = fmt.Sprintf("云端文件入口存在，但 MediaInfo 内容头部校验失败（%s），请核查源文件是否损坏或重新探测", conciseMediaInfoError(miErr))
			}
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: res})
	case "probe":
		if s.deps.StrmProber == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "MediaInfo 探测器未初始化"})
			return
		}
		s.deps.StrmProber.ClearProbeBackoff(rec)
		mi, perr := s.deps.StrmProber.BackfillCloudMediaInfo(ctx, rec)
		if perr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: perr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "MediaInfo 探测已更新", Data: mi})
	case "delete":
		if s.deps.StrmWriter == nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "STRM 写入器未初始化"})
			return
		}
		if derr := s.deps.StrmWriter.SafeDeleteStrm(ctx, rec.StrmPath); derr != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: derr.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已安全删除 STRM（伴生字幕与 NFO 已保护保留）"})
	default:
		writeDetailError(w, http.StatusBadRequest, "不支持的操作类型")
	}
}

func listSiblingLocalCompanions(strmPath string) []string {
	dir := filepath.Dir(strmPath)
	stem := strings.TrimSuffix(filepath.Base(strmPath), filepath.Ext(strmPath))
	if stem == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strm.IsProtectedCompanionPath(name) {
			continue
		}
		if len(name) > len(stem) && strings.EqualFold(name[:len(stem)], stem) {
			out = append(out, name)
		}
	}
	return out
}

// lookupStrmMediaInfoForPreview 按 (storage_slug, media_key) 精确检索单条 STRM 关联的 MediaInfo 缓存，
// 仅在同云且版本标识（pick_code / remote_file_id / share_code）不冲突时才按 (storage_slug, media_rel_path) 回退，
// 杜绝多云同相对路径或洗版场景下 preview 展示异云/旧版媒体信息。
func (s *Server) lookupStrmMediaInfoForPreview(ctx context.Context, rec *domain.StrmRecord) *domain.StrmMediaInfo {
	if s.deps.DB == nil || rec == nil {
		return nil
	}
	slug := NormalizeCloudStorageSlug(rec.StorageSlug)
	if slug == "" {
		slug = strings.ToLower(strings.TrimSpace(rec.StorageSlug))
	}
	if mk := strm.MediaKeyForRecord(rec); mk != "" {
		if mi, err := s.deps.DB.GetStrmMediaInfo(ctx, slug, mk); err == nil && mi != nil {
			return mi
		}
	}
	if rec.ShareCode != "" && rec.RemoteFileID != "" {
		if mi, err := s.deps.DB.GetStrmMediaInfo(ctx, slug, "share:"+rec.ShareCode+":"+rec.RemoteFileID); err == nil && mi != nil {
			return mi
		}
	}
	if rec.RemoteFileID != "" {
		if mi, err := s.deps.DB.GetStrmMediaInfo(ctx, slug, "file:"+rec.RemoteFileID); err == nil && mi != nil {
			return mi
		}
	}
	if rec.MediaRelPath == "" {
		return nil
	}
	cand, err := s.deps.DB.GetStrmMediaInfoByStorageAndRelPath(ctx, slug, rec.MediaRelPath)
	if err != nil || cand == nil {
		return nil
	}
	if slug != "" && NormalizeCloudStorageSlug(cand.StorageSlug) != slug {
		return nil
	}
	recPC := strings.TrimSpace(rec.PickCode)
	candPC := strings.TrimSpace(cand.PickCode)
	if recPC != "" {
		if candPC != "" && !strings.EqualFold(candPC, recPC) {
			return nil
		}
	} else if candPC != "" {
		return nil
	}
	if rec.RemoteFileID != "" && strings.HasPrefix(cand.MediaKey, "file:") && cand.MediaKey != "file:"+rec.RemoteFileID {
		return nil
	}
	if rec.ShareCode != "" && rec.RemoteFileID != "" && strings.HasPrefix(cand.MediaKey, "share:") && cand.MediaKey != "share:"+rec.ShareCode+":"+rec.RemoteFileID {
		return nil
	}
	return cand
}

func (s *Server) lookupStrmMediaInfoStatus(ctx context.Context, rec *domain.StrmRecord) (status, lastErr string) {
	if s.deps.DB == nil || rec == nil {
		return "", ""
	}
	if mk := strm.MediaKeyForRecord(rec); mk != "" {
		if mi, err := s.deps.DB.GetStrmMediaInfo(ctx, rec.StorageSlug, mk); err == nil && mi != nil {
			return strings.TrimSpace(mi.ProbeStatus), strings.TrimSpace(mi.LastError)
		}
	}
	if rec.MediaRelPath != "" {
		detailMap, err := s.deps.DB.ListStrmMediaInfoStatusDetailMap(ctx, []string{rec.MediaRelPath})
		if err == nil && len(detailMap) > 0 {
			slug := NormalizeCloudStorageSlug(rec.StorageSlug)
			if slug == "" {
				slug = strings.ToLower(strings.TrimSpace(rec.StorageSlug))
			}
			pc := strings.TrimSpace(rec.PickCode)
			if pc != "" {
				if d, ok := detailMap[slug+"\x00"+rec.MediaRelPath+"\x00"+pc]; ok {
					return strings.TrimSpace(d.Status), strings.TrimSpace(d.LastError)
				}
				if d, ok := detailMap[slug+"\x00"+rec.MediaRelPath+"\x00"]; ok {
					return strings.TrimSpace(d.Status), strings.TrimSpace(d.LastError)
				}
			} else {
				if d, ok := detailMap[slug+"\x00"+rec.MediaRelPath+"\x00"]; ok {
					return strings.TrimSpace(d.Status), strings.TrimSpace(d.LastError)
				}
				if d, ok := detailMap[slug+"\x00"+rec.MediaRelPath]; ok {
					return strings.TrimSpace(d.Status), strings.TrimSpace(d.LastError)
				}
			}
		}
	}
	return "", ""
}

func conciseMediaInfoError(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " "))
	if s == "" {
		return "内容头部探测失败"
	}
	runes := []rune(s)
	const maxRunes = 200
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "..."
	}
	return s
}
