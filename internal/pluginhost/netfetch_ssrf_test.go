package pluginhost

import (
	"context"
	"testing"
)

func TestValidateExternalFetchURL_BlocksPrivateAndBypassVectors(t *testing.T) {
	ctx := context.Background()
	blocked := []string{
		"http://127.0.0.1:8080/",
		"http://localhost:3000/api",
		"http://service.internal/secret",
		"http://10.0.0.1/admin",
		"http://172.16.0.1/admin",
		"http://192.168.1.1/admin",
		"http://100.64.0.1/cgnat",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://[::ffff:169.254.169.254]/",
		"http://user:pass@1.1.1.1/",
		"file:///etc/passwd",
		"http://nonexistent.invalid.domain.test/",
	}
	for _, raw := range blocked {
		if err := validateExternalFetchURL(ctx, raw); err == nil {
			t.Fatalf("validateExternalFetchURL 应拦截 %q", raw)
		}
	}
	if err := validateExternalFetchURL(ctx, "https://1.1.1.1/dns-query"); err != nil {
		t.Fatalf("公网 IP 应被放行: %v", err)
	}
}
