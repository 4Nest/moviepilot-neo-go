package config_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestBatch6A_H10R2203_AbsorbNumericSecretsAndTypedEnv 验证 H10-R22-03：
// 1. AbsorbLegacyEnv 对纯数字敏感凭据（COOKIECLOUD_PASSWORD / COOKIECLOUD_KEY / TMDB_API_KEY）与
//    字符串语义 ID（如 TELEGRAM_CHAT_ID）保持 string 落库，GetString 准确返回原始数字串；
// 2. EnvProjection(ctx, true) 对纯数字敏感键严格执行脱敏掩码，绝不以明文数字回显；
// 3. 合法数值型 env（如 SUBSCRIBE_SEARCH_INTERVAL / TRANSFER_THREADS / FLARESOLVERR_TIMEOUT）保持数值语义不受破坏。
func TestBatch6A_H10R2203_AbsorbNumericSecretsAndTypedEnv(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "batch6a_absorb.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName: "MoviePilot",
		RawLegacyEnv: map[string]string{
			"COOKIECLOUD_PASSWORD":      "12345678",
			"COOKIECLOUD_KEY":           "987654",
			"TMDB_API_KEY":              "42424242",
			"TELEGRAM_CHAT_ID":          "123456789",
			"SUBSCRIBE_SEARCH_INTERVAL": "12",
			"TRANSFER_THREADS":          "4",
			"FLARESOLVERR_TIMEOUT":      "60",
		},
	}
	mgr := config.NewManager(boot, database)

	report, err := mgr.AbsorbLegacyEnv(ctx)
	if err != nil {
		t.Fatalf("AbsorbLegacyEnv: %v", err)
	}
	if len(report.AbsorbedKeys) != 7 {
		t.Fatalf("expected 7 absorbed keys, got %v", report.AbsorbedKeys)
	}

	// 1. 纯数字敏感键与字符串语义键均以 string 持久化，GetString 完整读出
	stringCases := map[string]string{
		"COOKIECLOUD_PASSWORD": "12345678",
		"COOKIECLOUD_KEY":      "987654",
		"TMDB_API_KEY":         "42424242",
		"TELEGRAM_CHAT_ID":     "123456789",
	}
	for k, want := range stringCases {
		raw, ok, err := database.GetConfig(ctx, config.EnvConfigKeyPrefix+k)
		if err != nil || !ok {
			t.Fatalf("key %s not persisted: ok=%v err=%v", k, ok, err)
		}
		if s, isStr := raw.(string); !isStr || s != want {
			t.Fatalf("key %s 应保持 string(%q) 落库，实际=%T(%v)", k, want, raw, raw)
		}
		if got := mgr.GetString(ctx, k, ""); got != want {
			t.Fatalf("GetString(%s) = %q, want %q", k, got, want)
		}
	}

	// 2. 合法数值型 env 仍保持数值语义
	for k, wantNum := range map[string]float64{
		"SUBSCRIBE_SEARCH_INTERVAL": 12,
		"TRANSFER_THREADS":          4,
		"FLARESOLVERR_TIMEOUT":      60,
	} {
		raw, ok, err := database.GetConfig(ctx, config.EnvConfigKeyPrefix+k)
		if err != nil || !ok {
			t.Fatalf("numeric key %s not persisted: ok=%v err=%v", k, ok, err)
		}
		if f, isNum := raw.(float64); !isNum || f != wantNum {
			t.Fatalf("合法数值键 %s 应保持数值 %v，实际=%T(%v)", k, wantNum, raw, raw)
		}
	}

	// 3. EnvProjection(ctx, true) 严禁泄露纯数字密钥明文
	masked, err := mgr.EnvProjection(ctx, true)
	if err != nil {
		t.Fatalf("EnvProjection(true): %v", err)
	}
	for _, secretKey := range []string{"COOKIECLOUD_PASSWORD", "COOKIECLOUD_KEY", "TMDB_API_KEY"} {
		v, ok := masked[secretKey]
		if !ok {
			t.Fatalf("EnvProjection 缺失 %s", secretKey)
		}
		s, isStr := v.(string)
		if !isStr || !strings.Contains(s, "******") || strings.Contains(s, stringCases[secretKey]) {
			t.Fatalf("%s 应被严格脱敏为掩码字符串，实际=%T(%v)", secretKey, v, v)
		}
	}

	// 4. EnvProjection(ctx, false) 完整回显原值
	unmasked, err := mgr.EnvProjection(ctx, false)
	if err != nil {
		t.Fatalf("EnvProjection(false): %v", err)
	}
	for k, want := range stringCases {
		if unmasked[k] != want {
			t.Fatalf("EnvProjection(false)[%s] = %T(%v), want %q", k, unmasked[k], unmasked[k], want)
		}
	}
}

// TestBatch6A_H10R2203_LegacyNumericSecretMaskingAndGetStringFallback 验证历史存量 DB 中
// 已被旧版本写成 JSON float64 的纯数字敏感键在消费侧与脱敏侧均可安全兼容。
func TestBatch6A_H10R2203_LegacyNumericSecretMaskingAndGetStringFallback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "batch6a_legacy_num.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	// 模拟历史旧版 AbsorbLegacyEnv 落盘的纯数字敏感键
	if err := database.SetConfig(ctx, "Env:COOKIECLOUD_PASSWORD", int64(12345678)); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:COOKIECLOUD_KEY", int64(9876543210)); err != nil {
		t.Fatal(err)
	}

	mgr := config.NewManager(&config.BootstrapConfig{ProjectName: "MoviePilot"}, database)

	// GetString 应自愈读出十进制字符串而非返回空串或科学计数法
	if got := mgr.GetString(ctx, "COOKIECLOUD_PASSWORD", ""); got != "12345678" {
		t.Fatalf("历史数值型 COOKIECLOUD_PASSWORD 的 GetString=%q, want 12345678", got)
	}
	if got := mgr.GetString(ctx, "COOKIECLOUD_KEY", ""); got != "9876543210" {
		t.Fatalf("历史数值型 COOKIECLOUD_KEY 的 GetString=%q, want 9876543210", got)
	}

	// EnvProjection(true) 与 MaskStructuredValue 均必须脱敏数值敏感键
	masked, err := mgr.EnvProjection(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := masked["COOKIECLOUD_PASSWORD"].(string); !ok || s != "******" {
		t.Fatalf("8 位历史数字密码应脱敏为 \"******\"，实际=%T(%v)", masked["COOKIECLOUD_PASSWORD"], masked["COOKIECLOUD_PASSWORD"])
	}
	if s, ok := masked["COOKIECLOUD_KEY"].(string); !ok || s != "98******10" {
		t.Fatalf("10 位历史数字密钥应脱敏为 \"98******10\"，实际=%T(%v)", masked["COOKIECLOUD_KEY"], masked["COOKIECLOUD_KEY"])
	}

	nested := map[string]any{
		"password": float64(12345678),
		"port":     float64(8080),
	}
	maskedNested := config.MaskStructuredValue("Downloaders", nested).(map[string]any)
	if maskedNested["password"] != "******" {
		t.Fatalf("嵌套数值 password 应脱敏，实际=%T(%v)", maskedNested["password"], maskedNested["password"])
	}
	if maskedNested["port"] != float64(8080) {
		t.Fatalf("非敏感数值字段 port 不应被误脱敏，实际=%T(%v)", maskedNested["port"], maskedNested["port"])
	}

	// PreserveMaskedSecrets 回写占位符时保留历史数值型原值
	preserved := config.PreserveMaskedSecrets(nested, map[string]any{
		"password": "******",
		"port":     float64(9090),
	}).(map[string]any)
	if preserved["password"] != float64(12345678) || preserved["port"] != float64(9090) {
		t.Fatalf("PreserveMaskedSecrets 应保留历史数值凭据并更新 port，实际=%+v", preserved)
	}
}

// TestBatch6A_H10R2203_AbsorbNumericBoolAndGetBoolCompat 验证 H10-R22-03 数值布尔兼容：
// 1. app.env 中 1/0 布尔开关被 AbsorbLegacyEnv 正确吸收为 bool 落库且 GetBool 返回正确值；
// 2. DB 中存量数值型布尔（float64(1) / int64(0)）及字符串 yes/no/on/off 均被 GetBool 正确解析。
func TestBatch6A_H10R2203_AbsorbNumericBoolAndGetBoolCompat(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	envBody := "ADVANCED_MODE=1\nCOOKIECLOUD_ENABLE_LOCAL=1\nDATA_CLEANUP_ENABLE=1\nSUBSCRIBE_SEARCH=0\n"
	if err := os.WriteFile(filepath.Join(dir, "app.env"), []byte(envBody), 0o600); err != nil {
		t.Fatal(err)
	}

	boot, err := config.LoadBootstrap(dir)
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(dir, "user.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mgr := config.NewManager(boot, database)
	rep, err := mgr.AbsorbLegacyEnv(ctx)
	if err != nil {
		t.Fatalf("AbsorbLegacyEnv failed: %v", err)
	}
	if rep.AlreadyAbsorbed {
		t.Fatal("expected first-time absorption")
	}

	// 1. 已知布尔开关吸收后以 bool 持久化，且 GetBool 返回真实开关态
	if stored, ok, err := database.GetConfig(ctx, "Env:ADVANCED_MODE"); err != nil || !ok || stored != true {
		t.Fatalf("Env:ADVANCED_MODE 应以 bool(true) 持久化，实际 ok=%v val=%T(%v) err=%v", ok, stored, stored, err)
	}
	if !mgr.GetBool(ctx, "ADVANCED_MODE", false) {
		t.Fatal("ADVANCED_MODE=1 经吸收后 GetBool 应返回 true")
	}
	if !mgr.GetBool(ctx, "COOKIECLOUD_ENABLE_LOCAL", false) {
		t.Fatal("COOKIECLOUD_ENABLE_LOCAL=1 经吸收后 GetBool 应返回 true")
	}
	if !mgr.GetBool(ctx, "DATA_CLEANUP_ENABLE", false) {
		t.Fatal("DATA_CLEANUP_ENABLE=1 经吸收后 GetBool 应返回 true")
	}
	if mgr.GetBool(ctx, "SUBSCRIBE_SEARCH", true) {
		t.Fatal("SUBSCRIBE_SEARCH=0 经吸收后 GetBool(def=true) 应返回 false")
	}

	// 2. 兼容存量 DB 中直接落库的数值型布尔 1 / 0 与字符串 yes / off
	if err := database.SetConfig(ctx, "Env:ADVANCED_MODE", float64(1)); err != nil {
		t.Fatal(err)
	}
	if !mgr.GetBool(ctx, "ADVANCED_MODE", false) {
		t.Fatal("DB 数值 float64(1) 的 GetBool(def=false) 应返回 true")
	}
	if err := database.SetConfig(ctx, "Env:ADVANCED_MODE", int64(0)); err != nil {
		t.Fatal(err)
	}
	if mgr.GetBool(ctx, "ADVANCED_MODE", true) {
		t.Fatal("DB 数值 int64(0) 的 GetBool(def=true) 应返回 false")
	}
	if err := database.SetConfig(ctx, "Env:ADVANCED_MODE", "yes"); err != nil {
		t.Fatal(err)
	}
	if !mgr.GetBool(ctx, "ADVANCED_MODE", false) {
		t.Fatal("DB 字符串 \"yes\" 的 GetBool(def=false) 应返回 true")
	}
	if err := database.SetConfig(ctx, "Env:ADVANCED_MODE", "off"); err != nil {
		t.Fatal(err)
	}
	if mgr.GetBool(ctx, "ADVANCED_MODE", true) {
		t.Fatal("DB 字符串 \"off\" 的 GetBool(def=true) 应返回 false")
	}
}
