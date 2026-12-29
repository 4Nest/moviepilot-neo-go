package pluginsdk

import (
	"fmt"
	"strconv"
	"strings"
)

var (
	cronMonthAliases = map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}
	cronDowAliases = map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}
)

// ValidateCronExpr 按宿主统一的标准 5 段 Vixie Cron 语义（分 时 日 月 周）校验表达式合法性。
//
// 语义约束：
//   - 仅接受标准 5 段：min(0..59) hour(0..23) dom(1..31) mon(1..12|jan..dec) dow(0..7|sun..sat)；
//   - 星期段 0 与 7 均代表周日、1=周一…6=周六，支持 mon-fri、sat-sun、fri-sun 等英文范围（大小写不敏感），禁止名称与数字混用（如 mon-5）；
//   - 步长必须为正整数且不超过对应字段/区间的有效跨度（如拒绝 */0、*/60 分钟、*/24 小时、*/31 日、*/12 月、*/7 星期）；
//   - 不支持 APScheduler 3.x 特有语义（0=周一、DOM/DOW AND、last）或非标准符号（如 ?、L、W）。
func ValidateCronExpr(expr string) error {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return fmt.Errorf("Cron 表达式不能为空")
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return fmt.Errorf("无效的 5 段 Cron 表达式（期望 5 段，实际 %d 段）: %q", len(fields), expr)
	}
	if err := validateCronField(fields[0], 0, 59, 59, nil, false); err != nil {
		return fmt.Errorf("分钟段错误: %w", err)
	}
	if err := validateCronField(fields[1], 0, 23, 23, nil, false); err != nil {
		return fmt.Errorf("小时段错误: %w", err)
	}
	if err := validateCronField(fields[2], 1, 31, 30, nil, false); err != nil {
		return fmt.Errorf("日段错误: %w", err)
	}
	if err := validateCronField(fields[3], 1, 12, 11, cronMonthAliases, false); err != nil {
		return fmt.Errorf("月段错误: %w", err)
	}
	if err := validateCronField(fields[4], 0, 7, 6, cronDowAliases, true); err != nil {
		return fmt.Errorf("周段错误: %w", err)
	}
	return nil
}

func validateCronField(raw string, minVal, maxVal, maxStep int, aliases map[string]int, isDow bool) error {
	effectiveMax := maxVal
	if isDow && effectiveMax == 7 {
		effectiveMax = 6
	}
	parts := strings.Split(raw, ",")
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("空子段")
		}
		hasStep := false
		step := 1
		rangePart := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			hasStep = true
			rangePart = part[:idx]
			stepRaw := part[idx+1:]
			if rangePart == "" || stepRaw == "" || strings.ContainsRune(stepRaw, '/') {
				return fmt.Errorf("非法步长语法 %q", part)
			}
			st, ok := parseCronPositiveInt(stepRaw)
			if !ok || st <= 0 || st > maxStep {
				return fmt.Errorf("非法步长 %q（有效范围 1..%d）", part, maxStep)
			}
			step = st
		}

		switch {
		case rangePart == "*":
			// 通配符步长已在上方校验 1..maxStep
		case strings.ContainsRune(rangePart, '-'):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
				return fmt.Errorf("非法范围 %q", part)
			}
			a, aIsName, err1 := parseCronAtom(bounds[0], minVal, maxVal, aliases)
			b, bIsName, err2 := parseCronAtom(bounds[1], minVal, maxVal, aliases)
			if err1 != nil || err2 != nil {
				return fmt.Errorf("非法范围 %q", part)
			}
			if aIsName != bIsName {
				return fmt.Errorf("非法范围 %q（禁止混用英文名称与数字）", part)
			}
			// 标准 Vixie 星期段中 0 与 7 均代表周日：英文范围以 sun 结尾（如 sat-sun、fri-sun、mon-sun）时将右端视为 7。
			if isDow && aIsName && bIsName && b == 0 && a > 0 {
				b = 7
			}
			if a > b {
				return fmt.Errorf("非法范围 %q（起点大于终点）", part)
			}
			if hasStep && step > (b-a) {
				return fmt.Errorf("非法步长 %q（步长超过区间跨度）", part)
			}
		default:
			v, _, err := parseCronAtom(rangePart, minVal, maxVal, aliases)
			if err != nil {
				return fmt.Errorf("非法数值 %q", part)
			}
			if hasStep && isDow && v > effectiveMax {
				return fmt.Errorf("非法步长起点 %q（星期步长请使用 0..6 或 *）", part)
			}
		}
	}
	return nil
}

func parseCronAtom(raw string, minVal, maxVal int, aliases map[string]int) (int, bool, error) {
	if raw == "" {
		return 0, false, fmt.Errorf("空数值")
	}
	if aliases != nil {
		if v, ok := aliases[strings.ToLower(raw)]; ok {
			return v, true, nil
		}
	}
	v, ok := parseCronNonNegativeInt(raw)
	if !ok || v < minVal || v > maxVal {
		return 0, false, fmt.Errorf("非法数值 %q", raw)
	}
	return v, false, nil
}

func parseCronPositiveInt(raw string) (int, bool) {
	v, ok := parseCronNonNegativeInt(raw)
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

func parseCronNonNegativeInt(raw string) (int, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}
