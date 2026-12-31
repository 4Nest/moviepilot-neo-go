package cd2

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestLiveCD2 仅在设置 CD2_LIVE_TOKEN 时运行（可选 CD2_LIVE_ADDR / CD2_LIVE_ROOT），
// 会在 /TempStream 下创建并删除一个临时文件，用于验证真实 CD2 gRPC 链路。
func TestLiveCD2(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("CD2_LIVE_TOKEN"))
	if token == "" {
		t.Skip("未设置 CD2_LIVE_TOKEN，跳过真实 CD2 冒烟测试")
	}
	addr := strings.TrimSpace(os.Getenv("CD2_LIVE_ADDR"))
	if addr == "" {
		addr = DefaultAddr
	}
	root := strings.TrimSpace(os.Getenv("CD2_LIVE_ROOT"))
	if root == "" {
		root = DefaultRoot
	}
	cli, err := New(Config{Addr: addr, Token: token, Root: root})
	if err != nil {
		t.Fatalf("cd2.New: %v", err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	si, err := cli.SystemInfo(ctx)
	if err != nil {
		t.Fatalf("SystemInfo: %v", err)
	}
	if !si.SystemReady {
		t.Fatalf("CD2 未就绪: %+v", si)
	}
	if _, err := cli.Space(ctx); err != nil {
		t.Fatalf("Space: %v", err)
	}
	acct, err := cli.Account(ctx)
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	t.Logf("CD2 ready=%v systemUser=%q cloudUser=%q memberships=%d", si.SystemReady, si.UserName, acct.CloudUserName, len(acct.Memberships))

	if _, err := cli.List(ctx, "/TempStream"); err != nil {
		t.Fatalf("List /TempStream: %v", err)
	}

	probe := fmt.Sprintf("cd2go-%d.txt", time.Now().UnixNano())
	cloudPath := "/TempStream/" + probe
	local := t.TempDir() + "/" + probe
	payload := []byte("cd2-go-live-upload-probe")
	if err := os.WriteFile(local, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	var lastProgress int64
	if err := cli.Upload(ctx, local, cloudPath, func(uploaded, total int64) {
		lastProgress = uploaded
	}); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if lastProgress != int64(len(payload)) {
		t.Fatalf("上传进度未到达文件末尾: %d/%d", lastProgress, len(payload))
	}
	e, err := cli.Stat(ctx, cloudPath)
	if err != nil || e == nil || e.ID == "" || strings.Contains(e.ID, "/") || e.Size != int64(len(payload)) {
		t.Fatalf("上传后 Stat 未得到真实云文件 ID: %+v err=%v", e, err)
	}
	t.Logf("uploaded %s -> id=%s size=%d", cloudPath, e.ID, e.Size)
	if err := cli.Delete(ctx, []string{cloudPath}); err != nil {
		t.Fatalf("清理测试文件失败: %v", err)
	}
	if e2, err := cli.Stat(ctx, cloudPath); err == nil && e2 != nil {
		t.Fatalf("清理后文件仍存在: %+v", e2)
	}
}
