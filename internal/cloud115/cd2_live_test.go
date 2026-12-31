package cloud115

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestLiveCD2Channel 仅在设置 CD2_LIVE_TOKEN 时运行：用真实 CD2 走一遍
// 115 客户端的 CD2 分支（列出根目录、建测试目录、CD2 HTTP static 直链、删除清理）。
// 注意：上传/秒传与账号容量走 115 Cookie，不在本测试覆盖范围。
func TestLiveCD2Channel(t *testing.T) {
	token := strings.TrimSpace(os.Getenv("CD2_LIVE_TOKEN"))
	if token == "" {
		t.Skip("未设置 CD2_LIVE_TOKEN，跳过真实 CD2 通道测试")
	}
	addr := strings.TrimSpace(os.Getenv("CD2_LIVE_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:19798"
	}
	root := strings.TrimSpace(os.Getenv("CD2_LIVE_ROOT"))
	if root == "" {
		root = "/115open"
	}
	cli := NewClient(Config{
		StorageSlug:     "u115",
		APIQPS:          100,
		DownURLQPS:      100,
		ChannelPriority: PriorityCookieOnly,
		CD2:             &CD2Config{Enabled: true, Addr: addr, Token: token, Root: root},
	})
	defer cli.Close()
	if !cli.CD2Enabled() {
		t.Fatal("CD2 未启用")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	rootItems, err := cli.ListDir(ctx, domain.QoSP2Backfill, "0", "/")
	if err != nil {
		t.Fatalf("ListDir(/) via CD2: %v", err)
	}
	if len(rootItems) == 0 {
		t.Fatal("CD2 根目录为空（可能挂载根路径不对）")
	}
	t.Logf("root entries=%d sample=%q", len(rootItems), rootItems[0].Name)

	dirName := "cd2go-e2e-" + time.Now().Format("20060102-150405")
	folder, err := cli.EnsureFolder(ctx, "/TempStream/"+dirName)
	if err != nil || folder == nil || folder.FileID == "" {
		t.Fatalf("EnsureFolder via CD2: %+v err=%v", folder, err)
	}
	defer func() {
		if folder != nil && folder.FileID != "" {
			if _, derr := cli.DeleteIDsWithResult(context.Background(), []string{folder.FileID}); derr != nil {
				t.Logf("清理测试目录失败: %v", derr)
			}
		}
	}()
	if got, gerr := cli.GetItem(ctx, "/TempStream/"+dirName); gerr != nil || got == nil || got.FileID != folder.FileID {
		t.Fatalf("GetItem via CD2 回查目录失败: %+v err=%v", got, gerr)
	}

	// CD2 HTTP static 直链：找一个非空文件（不进日志打印 URL 本身，URL 含 CD2 token 签名）
	var target string
	for _, it := range rootItems {
		if it.IsDir {
			continue
		}
		if it.Size > 0 || it.Name != "" {
			target = "/" + it.Name
			break
		}
	}
	if target == "" {
		t.Skip("根目录下没有可用于直链验证的文件")
	}
	link, err := cli.ResolveDirectLink(ctx, domain.CloudLinkRequest{
		StorageSlug:  "u115",
		CloudPath:    target,
		Priority:     domain.QoSP0Realtime,
		ForceRefresh: true,
	})
	if err != nil {
		t.Fatalf("ResolveDirectLink via CD2: %v", err)
	}
	if link.Channel != "cd2" || !strings.Contains(link.URL, addr) || !strings.Contains(link.URL, "/static/") {
		t.Fatalf("直链未走 CD2 HTTP static: channel=%q urlHasAddr=%v urlHasStatic=%v", link.Channel, strings.Contains(link.URL, addr), strings.Contains(link.URL, "/static/"))
	}
	t.Logf("cd2 direct link ok channel=%s path=%s expires=%v headers=%d", link.Channel, target, link.ExpiresAt.Format(time.RFC3339), len(link.Headers))
}
