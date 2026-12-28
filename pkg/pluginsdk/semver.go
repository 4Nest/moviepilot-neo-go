package pluginsdk

import (
	"fmt"
	"strconv"
	"strings"
)

// Semver 表示解析后的语义化版本号（遵循 v1.0.x 正式版与 -dev.<sha>/-beta.<sha> 预发布号，并向下兼容历史 -go 发行形态后缀）。
type Semver struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease string
	Build      string
	Raw        string
}

// ParseSemver 解析语义化版本号字符串（支持可选 v 前缀、major.minor 简写及 -prerelease/+build 后缀）。
func ParseSemver(raw string) (Semver, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Semver{}, fmt.Errorf("版本号不能为空")
	}
	orig := s
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")

	var build string
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		build = s[idx+1:]
		s = s[:idx]
	}

	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}

	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return Semver{}, fmt.Errorf("无效的语义化版本号: %q", orig)
	}
	parseCoreNum := func(seg, label string) (int, error) {
		if !isASCIIAllDigits(seg) {
			return 0, fmt.Errorf("版本号%s段无效: %q", label, orig)
		}
		if len(seg) > 1 && seg[0] == '0' {
			return 0, fmt.Errorf("版本号%s段不允许前导零: %q", label, orig)
		}
		v, err := strconv.Atoi(seg)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("版本号%s段无效: %q", label, orig)
		}
		return v, nil
	}
	major, err := parseCoreNum(parts[0], "主")
	if err != nil {
		return Semver{}, err
	}
	minor, err := parseCoreNum(parts[1], "次")
	if err != nil {
		return Semver{}, err
	}
	patch := 0
	if len(parts) == 3 {
		patch, err = parseCoreNum(parts[2], "修订")
		if err != nil {
			return Semver{}, err
		}
	}
	if strings.Contains(orig, "-") && pre == "" {
		return Semver{}, fmt.Errorf("版本号预发布段不能为空: %q", orig)
	}
	if pre != "" {
		if err := validatePrerelease(pre, orig); err != nil {
			return Semver{}, err
		}
	}
	if build != "" {
		if err := validateBuildMeta(build, orig); err != nil {
			return Semver{}, err
		}
	}

	return Semver{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: pre,
		Build:      build,
		Raw:        orig,
	}, nil
}

func isASCIIAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidSemverIdentChar(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-'
}

func validatePrerelease(pre, orig string) error {
	segs := strings.Split(pre, ".")
	for _, seg := range segs {
		if seg == "" {
			return fmt.Errorf("版本号预发布标识包含空段: %q", orig)
		}
		for i := 0; i < len(seg); i++ {
			if !isValidSemverIdentChar(seg[i]) {
				return fmt.Errorf("版本号预发布标识包含非法字符: %q", orig)
			}
		}
		if isASCIIAllDigits(seg) && len(seg) > 1 && seg[0] == '0' {
			return fmt.Errorf("版本号数字预发布标识不允许前导零: %q", orig)
		}
	}
	return nil
}

func validateBuildMeta(build, orig string) error {
	segs := strings.Split(build, ".")
	for _, seg := range segs {
		if seg == "" {
			return fmt.Errorf("版本号构建元数据包含空段: %q", orig)
		}
		for i := 0; i < len(seg); i++ {
			if !isValidSemverIdentChar(seg[i]) {
				return fmt.Errorf("版本号构建元数据包含非法字符: %q", orig)
			}
		}
	}
	return nil
}

// isReleaseFlavorSuffix 判断 -go 等仅标识发行形态而非 alpha/beta/rc/dev 预发布的后缀。
func isReleaseFlavorSuffix(pre string) bool {
	if pre == "" {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(pre))
	switch low {
	case "go", "stable", "release":
		return true
	}
	return false
}

// CompareSemver 比较两个语义化版本号：a < b 返回 -1，a == b 返回 0，a > b 返回 1。
// 对历史 -go 等发行形态后缀视为等价正式版（如 v1.0.15-go == 1.0.15），而 -dev/-beta/-alpha/-rc 按标准 SemVer 严格小于同号正式版。
func CompareSemver(aStr, bStr string) (int, error) {
	a, err := ParseSemver(aStr)
	if err != nil {
		return 0, err
	}
	b, err := ParseSemver(bStr)
	if err != nil {
		return 0, err
	}
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1, nil
		}
		return 1, nil
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1, nil
		}
		return 1, nil
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1, nil
		}
		return 1, nil
	}

	aRel := isReleaseFlavorSuffix(a.Prerelease)
	bRel := isReleaseFlavorSuffix(b.Prerelease)
	if aRel && bRel {
		return 0, nil
	}
	if aRel != bRel {
		// 正式版 > 预发布版
		if aRel {
			return 1, nil
		}
		return -1, nil
	}

	return comparePrerelease(a.Prerelease, b.Prerelease), nil
}

func compareUnsignedDecimalStrings(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	limit := len(pa)
	if len(pb) < limit {
		limit = len(pb)
	}
	for i := 0; i < limit; i++ {
		if pa[i] == pb[i] {
			continue
		}
		aNum := isASCIIAllDigits(pa[i])
		bNum := isASCIIAllDigits(pb[i])
		switch {
		case aNum && bNum:
			if cmp := compareUnsignedDecimalStrings(pa[i], pb[i]); cmp != 0 {
				return cmp
			}
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}

// IsCoreVersionCompatible 检查宿主 coreVersion 是否满足 [minVersion, maxVersion] 闭区间约束。
func IsCoreVersionCompatible(coreVersion, minVersion, maxVersion string) (bool, string) {
	core := strings.TrimSpace(coreVersion)
	minV := strings.TrimSpace(minVersion)
	maxV := strings.TrimSpace(maxVersion)
	if minV == "" && maxV == "" {
		return true, ""
	}
	if core == "" {
		return true, ""
	}
	if _, err := ParseSemver(core); err != nil {
		// dev/unknown 等非标准版本在无强制错误时默认放行，避免开发环境无法调试
		return true, ""
	}
	if minV != "" {
		cmp, err := CompareSemver(core, minV)
		if err != nil {
			return false, fmt.Sprintf("插件声明的 min_core_version 无效 (%s): %v", minV, err)
		}
		if cmp < 0 {
			return false, fmt.Sprintf("需要宿主核心版本 >= %s（当前为 %s）", minV, core)
		}
	}
	if maxV != "" {
		cmp, err := CompareSemver(core, maxV)
		if err != nil {
			return false, fmt.Sprintf("插件声明的 max_core_version 无效 (%s): %v", maxV, err)
		}
		if cmp > 0 {
			return false, fmt.Sprintf("插件最高仅支持宿主核心版本 %s（当前为 %s）", maxV, core)
		}
	}
	return true, ""
}
