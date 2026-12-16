package strm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug086_U139BuiltinPresetsVerifyAndRedirectEndToEnd 验证 BUG-086：
// u139 无 pick_code 仅有 RemoteFileID 时，使用前端 explicit_minimal 与 full_compat 预设生成的 STRM URL
// 经 RedirectHandler 验签 100% 通过并 302 到直链。
func TestBug086_U139BuiltinPresetsVerifyAndRedirectEndToEnd(t *testing.T) {
	const secret = "u139_preset_sig_secret"
	presets := map[string]string{
		"explicit_minimal": "{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}",
		"full_compat":      "{{redirect_base}}/{{filename}}?storage={{storage}}&pick_code={{pick_code}}&path={{path}}&sig={{sig}}",
	}
	rel, err := domain.NewMediaRelPath("电影/外语电影/沙丘2 (2024)/沙丘2 (2024).mkv")
	if err != nil {
		t.Fatal(err)
	}

	var gotReq domain.CloudLinkRequest
	resolver := &mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			gotReq = req
			return &domain.CloudDirectLink{URL: "https://cdn.139.com/play/dune2.mkv"}, nil
		},
	}
	handler := NewRedirectHandler(resolver, NewMemoryStore(), nil, secret)

	for name, tpl := range presets {
		t.Run(name, func(t *testing.T) {
			w := NewWriter(WriterConfig{
				RedirectBaseURL: "http://127.0.0.1:3801/redirect",
				URLTemplate:     tpl,
				SigningSecret:   secret,
			})
			u := w.BuildRedirectURL(WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u139",
				RemoteFileID: "Y3B2f139fileid9988",
				CloudPath:    "/media/电影/外语电影/沙丘2 (2024)/沙丘2 (2024).mkv",
			})
			req := httptest.NewRequest(http.MethodGet, strings.ReplaceAll(u, " ", "%20"), nil)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusFound {
				t.Fatalf("BUG-086 预设 %s 应返回 302，实际=%d body=%q url=%s", name, rr.Code, rr.Body.String(), u)
			}
			if gotReq.StorageSlug != "u139" || gotReq.RemoteFileID != "Y3B2f139fileid9988" {
				t.Fatalf("BUG-086 预设 %s 解析参数异常: storage=%q fileID=%q", name, gotReq.StorageSlug, gotReq.RemoteFileID)
			}
		})
	}
}

// TestBug144_LegacyPickcodeAliasWorks 验证 BUG-144：
// 旧 STRM URL 使用 ?pickcode=... 别名不再固定 400。
func TestBug144_LegacyPickcodeAliasWorks(t *testing.T) {
	var gotPick string
	resolver := &mockCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			gotPick = req.PickCode
			return &domain.CloudDirectLink{URL: "https://cdn.115.com/legacy.mkv"}, nil
		},
	}
	handler := NewRedirectHandler(resolver, NewMemoryStore(), nil, "")
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3801/redirect?pickcode=legacy-pick-code", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusFound || gotPick != "legacy-pick-code" {
		t.Fatalf("BUG-144：pickcode 别名应成功 302 并透传 pick_code，实际 status=%d pick=%q", rr.Code, gotPick)
	}
}

// TestBug180And181_CustomTemplatesContractAndControlCharRejection 验证 BUG-180 与 BUG-181：
// 1. 含 {{cloud_path}}、仅 {{path}}、URL 路径段 {{path}} 的自定义模板经 RedirectHandler 全部 302 验签通过；
// 2. 开启签名时省略 {{sig}} 被 ValidateURLTemplate 拒绝；
// 3. 含 \r/\n 控制字符的模板被 ValidateURLTemplate 拒绝且 BuildRedirectURL 绝不输出多行内容。
func TestBug180And181_CustomTemplatesContractAndControlCharRejection(t *testing.T) {
	const secret = "custom_tpl_secret"
	rel, _ := domain.NewMediaRelPath("电影/动作/Fight Club (1999)/Fight Club (1999).mkv")
	in := WriteInput{
		MediaRelPath: rel,
		StorageSlug:  "u115",
		PickCode:     "pc_fight_club",
		CloudPath:    "/media/电影/动作/Fight Club (1999)/Fight Club (1999).mkv",
	}

	resolver := &mockCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{URL: "https://cdn.115.com/ok.mkv"}, nil
		},
	}
	handler := NewRedirectHandler(resolver, NewMemoryStore(), nil, secret)

	validTemplates := []string{
		"{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&cloud_path={{cloud_path}}&sig={{sig}}",
		"{{redirect_base}}/{{filename}}?path={{path}}&sig={{sig}}",
		"{{redirect_base}}/{{path}}?pick_code={{pick_code}}&sig={{sig}}",
		"{{redirect_base}}/p/{{pick_code}}/{{sig}}/{{path}}",
	}
	for _, tpl := range validTemplates {
		if err := ValidateURLTemplate(tpl, true); err != nil {
			t.Fatalf("合法模板 %q 不应被拒绝: %v", tpl, err)
		}
		w := NewWriter(WriterConfig{
			RedirectBaseURL: "http://127.0.0.1:3801/redirect",
			URLTemplate:     tpl,
			SigningSecret:   secret,
		})
		u := w.BuildRedirectURL(in)
		if strings.ContainsAny(u, "\r\n") {
			t.Fatalf("生成 URL 含非法换行: %q", u)
		}
		req := httptest.NewRequest(http.MethodGet, strings.ReplaceAll(u, " ", "%20"), nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusFound {
			t.Fatalf("BUG-180：模板 %q 生成的 URL (%s) 验签失败 status=%d body=%q", tpl, u, rr.Code, rr.Body.String())
		}
	}

	// 开启签名时省略 {{sig}} 必须拒绝
	if err := ValidateURLTemplate("{{redirect_base}}/{{filename}}?pick_code={{pick_code}}", true); err == nil {
		t.Fatalf("BUG-180：开启签名时缺少 {{sig}} 的自定义模板必须被拒绝")
	}
	// BUG-181：包含 \n 或 \r 必须拒绝
	if err := ValidateURLTemplate("{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}\nSECOND_LINE", true); err == nil {
		t.Fatalf("BUG-181：含换行符的自定义模板必须被拒绝")
	}
	if err := ValidateURLTemplate("{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}\rX", true); err == nil {
		t.Fatalf("BUG-181：含回车符的自定义模板必须被拒绝")
	}
}

// TestBug098_SharedStrmDirSingleMappingSyncCleanPreservesOtherMappings 验证 BUG-098：
// 共享 strm_dir 预置 A/a.strm 与 B/b.strm；仅对空云目录 /A 执行 sync_clean 时，
// 仅清理 A/a.strm（cleaned_orphans=1），绝不误删 B/b.strm。
func TestBug098_SharedStrmDirSingleMappingSyncCleanPreservesOtherMappings(t *testing.T) {
	sharedRoot := filepath.Join(t.TempDir(), "shared_strm")
	fileA := filepath.Join(sharedRoot, "A", "a.strm")
	fileB := filepath.Join(sharedRoot, "B", "b.strm")
	for _, p := range []string{fileA, fileB} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("http://127.0.0.1:3801/redirect/p/old/x.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	store := NewMemoryStore()
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: sharedRoot},
		RedirectBaseURL: "http://127.0.0.1:3801/redirect",
		Store:           store,
	})
	gen := NewGenerator(writer, store, func(_ context.Context, _, _, _ string) ([]CloudEntry, error) {
		return nil, nil // 空云目录 /A
	}, func(_ context.Context, _, _ string) (string, error) { return "cid_A", nil }, nil, nil)

	st, err := gen.RunSync(context.Background(), GenerateRequest{
		Mode: GenerateModeSyncClean,
		Mappings: []SyncMapping{
			{ID: "mA", StorageSlug: "u115", CloudDir: "/A", StrmDir: sharedRoot, Enabled: true},
		},
		AllMappings: []SyncMapping{
			{ID: "mA", StorageSlug: "u115", CloudDir: "/A", StrmDir: sharedRoot, Enabled: true},
			{ID: "mB", StorageSlug: "u115", CloudDir: "/B", StrmDir: sharedRoot, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("RunSync 失败: %v", err)
	}
	if st.CleanedOrphans != 1 {
		t.Fatalf("BUG-098：仅应清理 A/a.strm（cleaned_orphans=1），实际=%d", st.CleanedOrphans)
	}
	if _, err := os.Stat(fileA); !os.IsNotExist(err) {
		t.Fatalf("A/a.strm 应被清理，实际 stat err=%v", err)
	}
	if _, err := os.Stat(fileB); err != nil {
		t.Fatalf("BUG-098：共享目录下其他映射的 B/b.strm 不得被误删: %v", err)
	}
}

// TestBug142_MediaInfoAndFFprobeStreamIndexConsistency 验证 BUG-142：
// 当容器在 video 与 audio 之间包含 Other/Data 流时，ParseMediaInfoJSON 与 ParseFFprobeJSON 产出的音频流 Index 完全一致（均为 2）。
func TestBug142_MediaInfoAndFFprobeStreamIndexConsistency(t *testing.T) {
	miJSON := []byte(`{
		"media": {
			"track": [
				{"@type": "General", "Format": "Matroska", "Duration": "120.0", "FileSize": "1048576"},
				{"@type": "Video", "Format": "HEVC", "Width": "1920", "Height": "1080"},
				{"@type": "Other", "Format": "TimeCode"},
				{"@type": "Audio", "Format": "AAC", "Channels": "2", "Language": "en"}
			]
		}
	}`)
	ffJSON := []byte(`{
		"format": {"format_name": "matroska", "duration": "120.0", "size": "1048576"},
		"streams": [
			{"index": 0, "codec_type": "video", "codec_name": "hevc", "width": 1920, "height": 1080},
			{"index": 1, "codec_type": "data", "codec_name": "bin_data"},
			{"index": 2, "codec_type": "audio", "codec_name": "aac", "channels": 2, "tags": {"language": "en"}}
		]
	}`)

	miInfo, err := ParseMediaInfoJSON(miJSON, "demo.mkv", 1048576)
	if err != nil {
		t.Fatalf("ParseMediaInfoJSON 失败: %v", err)
	}
	ffInfo, err := ParseFFprobeJSON(ffJSON, "demo.mkv", 1048576)
	if err != nil {
		t.Fatalf("ParseFFprobeJSON 失败: %v", err)
	}
	if len(miInfo.Streams) != 2 || len(ffInfo.Streams) != 2 {
		t.Fatalf("期望均输出 2 条音视频流，实际 mi=%d ff=%d", len(miInfo.Streams), len(ffInfo.Streams))
	}
	if miInfo.Streams[0].Index != 0 || ffInfo.Streams[0].Index != 0 {
		t.Fatalf("Video 流 Index 应为 0: mi=%d ff=%d", miInfo.Streams[0].Index, ffInfo.Streams[0].Index)
	}
	if miInfo.Streams[1].Index != 2 || ffInfo.Streams[1].Index != 2 {
		t.Fatalf("BUG-142：Audio 流 Index 应与 FFprobe 一致为 2，实际 mi=%d ff=%d", miInfo.Streams[1].Index, ffInfo.Streams[1].Index)
	}
}
