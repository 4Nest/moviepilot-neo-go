package strm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug233FaultStore struct {
	*MemoryStore
	upsertErr error
	deleteErr error
}

func (s *bug233FaultStore) UpsertStrmRecord(ctx context.Context, rec *domain.StrmRecord) error {
	if s.upsertErr != nil {
		return s.upsertErr
	}
	return s.MemoryStore.UpsertStrmRecord(ctx, rec)
}

func (s *bug233FaultStore) DeleteStrmByPath(ctx context.Context, strmPath string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.MemoryStore.DeleteStrmByPath(ctx, strmPath)
}

type bug233EventCapturer struct {
	events []domain.EventType
}

func (c *bug233EventCapturer) Publish(_ context.Context, evType domain.EventType, _ any) {
	c.events = append(c.events, evType)
}

func (c *bug233EventCapturer) DispatchChain(_ context.Context, _ domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Payload: payload}, nil
}

// TestBug233_WriteRollbackAndDeleteFailureContract 验证 BUG-233：
// 1. WriteAtomic 覆盖已有 .strm 时若 UpsertStrmRecord 失败，自动回滚恢复旧 .strm 内容；
// 2. WriteAtomic 新建 .strm 时若 UpsertStrmRecord 失败，自动删除新建的 .strm 文件；
// 3. SafeDeleteStrm 时若 DeleteStrmByPath 失败，返回明确错误、恢复原文件且绝不发布 strm.deleted。
func TestBug233_WriteRollbackAndDeleteFailureContract(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	store := &bug233FaultStore{MemoryStore: NewMemoryStore()}
	evCap := &bug233EventCapturer{}

	w := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://media.example/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            store,
		Publisher:        evCap,
	})

	relExisting, _ := domain.NewMediaRelPath("Movies/Existing/Existing.mkv")
	res1, err := w.WriteAtomic(ctx, WriteInput{
		MediaRelPath: relExisting,
		PickCode:     "old-pc",
		CloudPath:    "/media/Movies/Existing/Existing.mkv",
	})
	if err != nil {
		t.Fatalf("初始 WriteAtomic 失败: %v", err)
	}
	origBytes, err := os.ReadFile(res1.StrmPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 覆盖写入时索引失败 -> 自动回滚恢复旧内容
	store.upsertErr = errors.New("injected upsert failure")
	_, err = w.WriteAtomic(ctx, WriteInput{
		MediaRelPath: relExisting,
		PickCode:     "new-pc",
		CloudPath:    "/media/Movies/Existing/Existing.mkv",
	})
	if err == nil {
		t.Fatalf("UpsertStrmRecord 失败时 WriteAtomic 必须返回错误")
	}
	afterFailBytes, err := os.ReadFile(res1.StrmPath)
	if err != nil {
		t.Fatalf("回滚后旧 .strm 应仍存在: %v", err)
	}
	if string(afterFailBytes) != string(origBytes) {
		t.Fatalf("BUG-233 回归：索引失败后磁盘内容应回滚为旧内容 %q，实际=%q", string(origBytes), string(afterFailBytes))
	}

	// 2. 新建写入时索引失败 -> 自动删除新建文件
	relBrandNew, _ := domain.NewMediaRelPath("Movies/BrandNew/BrandNew.mkv")
	_, err = w.WriteAtomic(ctx, WriteInput{
		MediaRelPath: relBrandNew,
		PickCode:     "brand-new-pc",
		CloudPath:    "/media/Movies/BrandNew/BrandNew.mkv",
	})
	if err == nil {
		t.Fatalf("新建写入索引失败必须返回错误")
	}
	brandNewPath := proj.StrmPath(relBrandNew)
	if _, statErr := os.Stat(brandNewPath); !os.IsNotExist(statErr) {
		t.Fatalf("BUG-233 回归：新建写入索引失败应回滚删除新建 .strm，实际 statErr=%v", statErr)
	}

	// 3. SafeDeleteStrm 索引删除失败 -> 返回错误、恢复文件且不发 strm.deleted
	store.upsertErr = nil
	store.deleteErr = errors.New("injected delete failure")
	evCap.events = nil
	if err := w.SafeDeleteStrm(ctx, res1.StrmPath); err == nil {
		t.Fatalf("BUG-233 回归：DeleteStrmByPath 失败时 SafeDeleteStrm 必须返回错误")
	}
	for _, ev := range evCap.events {
		if ev == domain.EventStrmDeleted {
			t.Fatalf("BUG-233 回归：索引删除失败时严禁发布 strm.deleted 事件")
		}
	}
	restoredBytes, err := os.ReadFile(res1.StrmPath)
	if err != nil || string(restoredBytes) != string(origBytes) {
		t.Fatalf("索引删除失败后应恢复原 .strm 文件保持双向一致: err=%v got=%q", err, string(restoredBytes))
	}
}

// TestBug234_MoveOrRenameStrmRejectsCompanionOverwrite 验证 BUG-234：
// MoveOrRenameStrm 目标已存在同名伴生文件时必须拒绝覆盖、保留源/目标双方内容并返回冲突错误。
func TestBug234_MoveOrRenameStrmRejectsCompanionOverwrite(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	w := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://media.example/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            NewMemoryStore(),
	})

	oldRel, _ := domain.NewMediaRelPath("Movies/Old/Old.mkv")
	oldRes, err := w.WriteAtomic(ctx, WriteInput{
		MediaRelPath: oldRel,
		PickCode:     "pc-old",
		CloudPath:    "/media/Movies/Old/Old.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	oldComp := filepath.Join(filepath.Dir(oldRes.StrmPath), "Old.zh.ass")
	if err := os.WriteFile(oldComp, []byte("incoming subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}

	newRel, _ := domain.NewMediaRelPath("Movies/New/New.mkv")
	newStrmPath := proj.StrmPath(newRel)
	if err := os.MkdirAll(filepath.Dir(newStrmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	dstComp := filepath.Join(filepath.Dir(newStrmPath), "New.zh.ass")
	if err := os.WriteFile(dstComp, []byte("existing target subtitle"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = w.MoveOrRenameStrm(ctx, oldRes.StrmPath, WriteInput{
		MediaRelPath: newRel,
		PickCode:     "pc-old",
		CloudPath:    "/media/Movies/New/New.mkv",
	}, true)
	if err == nil || !errors.Is(err, ErrCompanionConflict) {
		t.Fatalf("BUG-234 回归：目标伴生文件已存在时必须返回 ErrCompanionConflict，实际 err=%v", err)
	}
	gotDst, err := os.ReadFile(dstComp)
	if err != nil || string(gotDst) != "existing target subtitle" {
		t.Fatalf("目标伴生文件不应被覆盖，实际 err=%v content=%q", err, string(gotDst))
	}
	gotSrc, err := os.ReadFile(oldComp)
	if err != nil || string(gotSrc) != "incoming subtitle" {
		t.Fatalf("源伴生文件不应丢失，实际 err=%v content=%q", err, string(gotSrc))
	}
}

// TestBug235_ValidateURLTemplateRejectsFragmentAndFragmentSig 验证 BUG-235：
// 模板包含未转义 # 或把 {{sig}} 放入 URL fragment 时 ValidateURLTemplate 必须拒绝。
func TestBug235_ValidateURLTemplateRejectsFragmentAndFragmentSig(t *testing.T) {
	badTemplates := []struct {
		tpl        string
		requireSig bool
	}{
		{"{{redirect_base}}/p/{{pick_code}}#sig={{sig}}", true},
		{"{{redirect_base}}/p/{{pick_code}}#fragment", false},
		{"http://media.example/redirect#frag", false},
	}
	for _, tc := range badTemplates {
		if err := ValidateURLTemplate(tc.tpl, tc.requireSig); err == nil {
			t.Fatalf("BUG-235 回归：含 # fragment 的模板 %q (requireSig=%v) 必须被拒绝", tc.tpl, tc.requireSig)
		}
	}
	goodTemplates := []string{
		"{{redirect_base}}/p/{{pick_code}}/{{sig}}/{{filename}}",
		"{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}",
	}
	for _, tpl := range goodTemplates {
		if err := ValidateURLTemplate(tpl, true); err != nil {
			t.Fatalf("合法模板 %q 不应被拒绝: %v", tpl, err)
		}
	}
}

// TestBug236_GeneratorRunSyncPropagatesWriteErrors 验证 BUG-236 (strm 层)：
// writeEntryStrmBatched 写入失败时 RunSync 必须返回明确错误，同时尽量完成其余正常文件并保留统计计数。
func TestBug236_GeneratorRunSyncPropagatesWriteErrors(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	store := NewMemoryStore()
	w := NewWriter(WriterConfig{
		Projector:        proj,
		RedirectBaseURL:  "http://media.example/redirect",
		AllowedStrmRoots: []string{strmRoot},
		Store:            store,
	})

	// 在目标 Bad.strm 处预先创建同名目录以稳定触发原子写入失败
	blockerDir := filepath.Join(strmRoot, "Movies", "Bad.strm")
	if err := os.MkdirAll(blockerDir, 0o755); err != nil {
		t.Fatal(err)
	}

	gen := NewGenerator(w, store, func(_ context.Context, _ string, cid, _ string) ([]CloudEntry, error) {
		if cid == "0" {
			return []CloudEntry{
				{FileID: "f1", Name: "Bad.mkv", Path: "/media/Movies/Bad.mkv", PickCode: "pc-bad"},
				{FileID: "f2", Name: "Good.mkv", Path: "/media/Movies/Good.mkv", PickCode: "pc-good"},
			}, nil
		}
		return nil, nil
	}, nil, nil, nil)

	st, err := gen.RunSync(ctx, GenerateRequest{
		Mode: GenerateModeIncremental,
		Mappings: []SyncMapping{
			{StorageSlug: "u115", CloudDir: "/media/Movies", StrmDir: filepath.Join(strmRoot, "Movies"), Enabled: true},
		},
	})
	if err == nil {
		t.Fatalf("BUG-236 回归：STRM 写入存在错误时 RunSync 不得返回 nil")
	}
	if st.Errors < 1 || st.LastError == "" {
		t.Fatalf("状态应记录错误计数与 LastError，实际=%+v", st)
	}
	if st.Created != 1 {
		t.Fatalf("其余正常文件 Good.mkv 应继续生成成功，实际 Created=%d (status=%+v)", st.Created, st)
	}
	goodPath := filepath.Join(strmRoot, "Movies", "Good.strm")
	if _, statErr := os.Stat(goodPath); statErr != nil {
		t.Fatalf("正常生成的 Good.strm 应存在: %v", statErr)
	}
	if !strings.Contains(err.Error(), "Bad.strm") && !strings.Contains(st.LastError, "Bad.strm") {
		t.Fatalf("错误信息应包含失败文件上下文: err=%v lastErr=%q", err, st.LastError)
	}
}
