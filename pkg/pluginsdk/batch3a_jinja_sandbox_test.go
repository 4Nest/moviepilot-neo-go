package pluginsdk

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func batch3aLoopBombTemplate(nestedDepth, listLen int) string {
	items := make([]string, listLen)
	for i := range items {
		items[i] = "1"
	}
	lit := "[" + strings.Join(items, ",") + "]"
	return "{% set l = " + lit + " %}" +
		strings.Repeat("{% for a in l %}", nestedDepth) +
		strings.Repeat("{% endfor %}", nestedDepth)
}

func TestBatch3A_H20R0412_JinjaSandboxBudgetsAndDepthGuards(t *testing.T) {
	if os.Getenv("BATCH3A_JINJA_SUBPROC") == "1" {
		mode := os.Getenv("BATCH3A_JINJA_MODE")
		var tpl string
		switch mode {
		case "loop_bomb":
			tpl = batch3aLoopBombTemplate(6, 100)
		case "deep_parens":
			tpl = "{{ " + strings.Repeat("(", 2000) + "1" + strings.Repeat(")", 2000) + " }}"
		case "deep_not":
			tpl = "{{ " + strings.Repeat("not ", 2000) + "true }}"
		case "deep_if":
			tpl = strings.Repeat("{% if true %}", 500) + "x" + strings.Repeat("{% endif %}", 500)
		default:
			os.Exit(2)
		}
		if _, err := RenderJinjaTemplate(tpl, nil); err == nil {
			os.Exit(3)
		}
		return
	}

	// 1. 合法浅层循环正常快速完成
	ctrlStart := time.Now()
	ctrlOut, err := RenderJinjaTemplate(batch3aLoopBombTemplate(3, 10), nil)
	if err != nil || ctrlOut != "" || time.Since(ctrlStart) > 2*time.Second {
		t.Fatalf("合法浅层循环应正常快速完成: out=%q err=%v dur=%v", ctrlOut, err, time.Since(ctrlStart))
	}

	// 2. 6x100 嵌套循环炸弹、2000 层括号/not 与 500 层嵌套 if 均必须在预算内返回 error 且绝不挂死或栈溢出崩溃
	for _, mode := range []string{"loop_bomb", "deep_parens", "deep_not", "deep_if"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestBatch3A_H20R0412_JinjaSandboxBudgetsAndDepthGuards$")
			cmd.Env = append(os.Environ(), "BATCH3A_JINJA_SUBPROC=1", "BATCH3A_JINJA_MODE="+mode)
			done := make(chan error, 1)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("模式 %s 应安全返回错误并正常退出，实际退出异常: %v", mode, err)
				}
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Fatalf("模式 %s 超时挂死，沙盒预算未生效", mode)
			}
		})
	}

	// 3. 指数字符串拼接放大与 replace 放大应被字符串上限拦截
	t.Run("string_amplification_blocked", func(t *testing.T) {
		concatBomb := `{% set s = "0123456789abcdef" %}{% for i in [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15] %}{% set s = s ~ s %}{% endfor %}{{ s }}`
		if _, err := RenderJinjaTemplate(concatBomb, nil); err == nil {
			t.Fatal("指数级字符串拼接放大应被安全上限拒绝")
		}

		replaceBomb := `{% set s = "aaaaaaaaaaaaaaaa" %}{% for i in [1,2,3,4,5,6,7,8] %}{% set s = s|replace("a","aaaaaaaaaa") %}{% endfor %}{{ s }}`
		if _, err := RenderJinjaTemplate(replaceBomb, nil); err == nil {
			t.Fatal("replace 字符串放大应被安全上限拒绝")
		}
	})

	// 4. 累计输出字节超限应被拦截
	t.Run("output_bytes_blocked", func(t *testing.T) {
		chunk := strings.Repeat("x", 1024)
		items := make([]string, 80)
		for i := range items {
			items[i] = "1"
		}
		outBomb := "{% for i in [" + strings.Join(items, ",") + "] %}" + chunk + "{% endfor %}"
		if _, err := RenderJinjaTemplate(outBomb, nil); err == nil {
			t.Fatal("累计输出字节超过上限时应被拒绝")
		}
	})
}
