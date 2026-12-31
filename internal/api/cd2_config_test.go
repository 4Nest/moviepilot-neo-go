package api_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestLoadCloud115CD2FromDB(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "cd2cfg.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	cli := cloud115.NewClient(cloud115.Config{StorageSlug: "u115"})
	if cli.CD2Enabled() {
		t.Fatal("未配置 CD2 时不应启用")
	}

	// 仅配置 token/addr 即自动启用，root 走默认
	for k, v := range map[string]string{
		"Env:U115_CD2_ADDR":  "127.0.0.1:19798",
		"Env:U115_CD2_TOKEN": "test-token-not-real",
	} {
		if err := database.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
	}
	api.LoadCloud115CD2FromDB(ctx, database, cli)
	if !cli.CD2Enabled() {
		t.Fatal("配置 ADDR/TOKEN 后 LoadCloud115CD2FromDB 应启用 CD2")
	}

	// 显式关闭
	if err := database.SetConfig(ctx, "Env:U115_CD2_ENABLED", "false"); err != nil {
		t.Fatal(err)
	}
	api.LoadCloud115CD2FromDB(ctx, database, cli)
	if cli.CD2Enabled() {
		t.Fatal("U115_CD2_ENABLED=false 应关闭 CD2")
	}

	// 显式开启但缺 token：UpdateCD2 记录错误，不启用
	if err := database.SetConfig(ctx, "Env:U115_CD2_ENABLED", "true"); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Env:U115_CD2_TOKEN", ""); err != nil {
		t.Fatal(err)
	}
	api.LoadCloud115CD2FromDB(ctx, database, cli)
	if cli.CD2Enabled() {
		t.Fatal("缺少 token 时不应启用 CD2")
	}
}
