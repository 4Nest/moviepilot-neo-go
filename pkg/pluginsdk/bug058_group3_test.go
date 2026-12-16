package pluginsdk

import (
	"strings"
	"testing"
)

func TestGroup3_BUG192_ManifestRejectsInvalidSemver(t *testing.T) {
	raw := []byte(`
api_version: 1
runtime: binary
id: BadVerPlugin
name: BadVerPlugin
version: not-a-semver
binary: bin/plugin
`)
	if _, err := ParseManifest(raw); err == nil || !strings.Contains(err.Error(), "SemVer") {
		t.Fatalf("BUG-192: 非法 SemVer manifest.version 必须被 ParseManifest 拒绝，实际 err=%v", err)
	}
}

func TestGroup3_BUG193_CompareSemverHugeNumericPrereleaseAndLeadingZeros(t *testing.T) {
	cmp, err := CompareSemver("1.0.0-100000000000000000000", "1.0.0-99999999999999999999")
	if err != nil {
		t.Fatalf("超长数字预发布版本应可正常比较: %v", err)
	}
	if cmp != 1 {
		t.Fatalf("BUG-193: 1.0.0-100000000000000000000 应大于 1.0.0-99999999999999999999，实际=%d", cmp)
	}
	cmpRev, err := CompareSemver("1.0.0-99999999999999999999", "1.0.0-100000000000000000000")
	if err != nil || cmpRev != -1 {
		t.Fatalf("BUG-193: 反向比较应为 -1，实际 cmp=%d err=%v", cmpRev, err)
	}
	if _, err := ParseSemver("1.0.0-01"); err == nil {
		t.Fatalf("BUG-193: 数字预发布前导零 1.0.0-01 必须被拒绝")
	}
	// 验证发行通道后缀仍向后兼容
	if c, err := CompareSemver("v2.0.0-go", "2.0.0"); err != nil || c != 0 {
		t.Fatalf("v2.0.0-go 应与 2.0.0 等价，实际 c=%d err=%v", c, err)
	}
}
