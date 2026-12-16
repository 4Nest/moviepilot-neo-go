package auth

import (
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestBcryptProductionCostAndTestSpeedup(t *testing.T) {
	if bcryptCost != 12 {
		t.Fatalf("生产默认 bcryptCost 必须保持 12，实际=%d", bcryptCost)
	}
	if got := effectiveBcryptCost(); got != bcrypt.MinCost {
		t.Fatalf("testing 环境下 effectiveBcryptCost 应降为 %d，实际=%d", bcrypt.MinCost, got)
	}

	h, err := HashPassword("MpNeo!2026")
	if err != nil {
		t.Fatalf("HashPassword 失败: %v", err)
	}
	if !strings.HasPrefix(h, "$2b$04$") {
		t.Fatalf("测试态应输出标准 $2b$04$ 哈希，实际=%s", h)
	}
	if !VerifyPassword("MpNeo!2026", h) {
		t.Fatalf("VerifyPassword 校验测试态哈希失败")
	}
	if VerifyPassword("WrongPass123", h) {
		t.Fatalf("VerifyPassword 不应放行错误密码")
	}

	// 验证生产 cost=12 生成的 $2b$12$ 哈希同样可被无损校验
	prodRaw, err := bcrypt.GenerateFromPassword([]byte("LegacyPass!99"), bcryptCost)
	if err != nil {
		t.Fatalf("生成 cost=12 哈希失败: %v", err)
	}
	prodHash := "$2b$" + strings.TrimPrefix(string(prodRaw), "$2a$")
	if !VerifyPassword("LegacyPass!99", prodHash) {
		t.Fatalf("VerifyPassword 必须兼容生产 cost=12 哈希")
	}
}
