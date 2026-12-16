package logging_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

// BUG-058 (defense-in-depth) & BUG-201: 负数 TTL 拒绝；WriteDiagnosticZip / ResolveDiagnosticScope 对非法 scope 返回错误且不写任何字节。
func TestBug058And201_LoggingTTLAndExportScopeValidation(t *testing.T) {
	mgr, err := logging.NewManager(logging.Config{
		LogDir:       filepath.Join(t.TempDir(), "logs"),
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close(context.Background()) }()

	// BUG-058: 负数 TTL 必须拒绝
	if _, err := mgr.SetScopeLevel(domain.ScopeSystem, "DEBUG", -1*time.Second); err == nil {
		t.Fatal("负数 TTL 必须在 Manager.SetScopeLevel 中拒绝")
	}

	// BUG-201: 非法 scope 禁止回退 ScopeAll 且不得向 writer 写入 ZIP 数据
	if _, err := mgr.ResolveDiagnosticScope("BT4H_INVALID_SCOPE"); err == nil {
		t.Fatal("非法 scope 必须被 ResolveDiagnosticScope 拒绝")
	}
	var buf bytes.Buffer
	if err := mgr.WriteDiagnosticZip(&buf, "BT4H_INVALID_SCOPE"); err == nil {
		t.Fatal("WriteDiagnosticZip 对非法 scope 必须返回错误")
	}
	if buf.Len() != 0 {
		t.Fatalf("WriteDiagnosticZip 失败时不得写入任何响应字节，实际写入 %d 字节", buf.Len())
	}

	// 合法别名（all / diagnostic-bundle / system）仍正常导出
	if sc, err := mgr.ResolveDiagnosticScope("diagnostic-bundle"); err != nil || sc != domain.ScopeAll {
		t.Fatalf("diagnostic-bundle 应解析为 all: sc=%q err=%v", sc, err)
	}
	if err := mgr.WriteDiagnosticZip(&buf, "system"); err != nil || buf.Len() == 0 {
		t.Fatalf("合法 scope system 应正常导出 ZIP: len=%d err=%v", buf.Len(), err)
	}
}
