package logging

import (
	"strings"
	"testing"
)

func TestRedactString_TelegramBotAndWeComSecrets(t *testing.T) {
	raw := "POST https://api.telegram.org/bot123456789:AAH_FakeBotSecretToken_9981/sendMessage failed; " +
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-hook-secret-12345&corpsecret=my-corp-secret-67890"
	got := RedactString(raw)
	for _, secret := range []string{
		"123456789:AAH_FakeBotSecretToken_9981",
		"wecom-hook-secret-12345",
		"my-corp-secret-67890",
	} {
		if strings.Contains(got, secret) {
			t.Fatalf("RedactString 未脱敏敏感凭据 %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "/bot***REDACTED***/sendMessage") {
		t.Fatalf("Telegram Bot Token 脱敏格式不符: %s", got)
	}
}
