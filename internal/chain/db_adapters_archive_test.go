package chain

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestClassifyPGFlagColumnType(t *testing.T) {
	cases := []struct {
		dataType string
		wantText bool
		wantBool bool
	}{
		{"text", true, false},
		{"TEXT", true, false},
		{"character varying", true, false},
		{"character varying(32)", true, false},
		{"character(1)", true, false},
		{"varchar(16)", true, false},
		{"boolean", false, true},
		{"BOOL", false, true},
		{"smallint", false, false},
		{"integer", false, false},
		{"bigint", false, false},
		{"", false, false},
	}
	for _, tc := range cases {
		gotText, gotBool := classifyPGFlagColumnType(tc.dataType)
		if gotText != tc.wantText || gotBool != tc.wantBool {
			t.Fatalf("classifyPGFlagColumnType(%q) = (%v, %v), want (%v, %v)",
				tc.dataType, gotText, gotBool, tc.wantText, tc.wantBool)
		}
	}
}

func TestArchiveSubscribe_BestVersionFullColumnTypeCompat(t *testing.T) {
	ctx := context.Background()

	// 1. 验证 nil 接收者、未初始化 ReadPool 及 PostgreSQL 不同存量列类型（text / boolean / integer）下的编码适配
	var nilRepo *DBSubscribeRepository
	if got := nilRepo.subscribeHistoryBestVersionFullArg(ctx, true); got != 1 {
		t.Fatalf("nil repo 应回落为 1，实际=%#v", got)
	}
	if err := nilRepo.ArchiveSubscribe(ctx, nil); err != nil {
		t.Fatalf("nil repo ArchiveSubscribe 不应报错: %v", err)
	}

	repoUnopenedPG := &DBSubscribeRepository{
		db: &db.DB{Dialect: db.DialectPostgres},
	}
	if got := repoUnopenedPG.subscribeHistoryBestVersionFullArg(ctx, true); got != 1 {
		t.Fatalf("未打开 ReadPool 的 PG repo 应安全回落为 1，实际=%#v", got)
	}

	repoText := &DBSubscribeRepository{
		db:                        &db.DB{Dialect: db.DialectPostgres},
		pgHistBestVerFullResolved: true,
		pgHistBestVerFullIsText:   true,
	}
	if got := repoText.subscribeHistoryBestVersionFullArg(ctx, true); got != "1" {
		t.Fatalf("PG text 列 true 应编码为 \"1\"，实际=%#v", got)
	}
	if got := repoText.subscribeHistoryBestVersionFullArg(ctx, false); got != "0" {
		t.Fatalf("PG text 列 false 应编码为 \"0\"，实际=%#v", got)
	}

	repoBool := &DBSubscribeRepository{
		db:                        &db.DB{Dialect: db.DialectPostgres},
		pgHistBestVerFullResolved: true,
		pgHistBestVerFullIsBool:   true,
	}
	if got := repoBool.subscribeHistoryBestVersionFullArg(ctx, true); got != true {
		t.Fatalf("PG boolean 列 true 应编码为 true，实际=%#v", got)
	}
	if got := repoBool.subscribeHistoryBestVersionFullArg(ctx, false); got != false {
		t.Fatalf("PG boolean 列 false 应编码为 false，实际=%#v", got)
	}

	repoInt := &DBSubscribeRepository{
		db:                        &db.DB{Dialect: db.DialectPostgres},
		pgHistBestVerFullResolved: true,
	}
	if got := repoInt.subscribeHistoryBestVersionFullArg(ctx, true); got != 1 {
		t.Fatalf("PG integer 列 true 应编码为 1，实际=%#v", got)
	}
	if got := repoInt.subscribeHistoryBestVersionFullArg(ctx, false); got != 0 {
		t.Fatalf("PG integer 列 false 应编码为 0，实际=%#v", got)
	}

	// 2. 验证 SQLite 正常归档闭环（含原记录删除与 best_version_full 落库值校验）
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "archive.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	sub := &SubscribeRecord{
		Name:            "归档测试",
		Year:            "2026",
		Type:            domain.MediaTypeMovie,
		TMDBID:          12345,
		State:           SubscribeStateRunning,
		BestVersion:     true,
		BestVersionFull: true,
	}
	id, err := repo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}
	sub.ID = id
	if err := repo.ArchiveSubscribe(ctx, sub); err != nil {
		t.Fatalf("ArchiveSubscribe 失败: %v", err)
	}
	var subCnt, histCnt, storedBVF int
	if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM subscribe WHERE id = ?`, id).Scan(&subCnt); err != nil || subCnt != 0 {
		t.Fatalf("归档后 subscribe 原记录应已删除，实际 cnt=%d err=%v", subCnt, err)
	}
	if err := database.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(best_version_full), -1) FROM subscribehistory WHERE name = '归档测试'`).Scan(&histCnt, &storedBVF); err != nil || histCnt != 1 || storedBVF != 1 {
		t.Fatalf("归档后 subscribehistory 应有 1 条记录且 best_version_full=1，实际 cnt=%d bvf=%d err=%v", histCnt, storedBVF, err)
	}
}
