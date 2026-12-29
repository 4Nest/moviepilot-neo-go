package pluginhost

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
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

// cronSchedule 表示标准 5 段（分 时 日 月 周）Vixie Cron 表达式解析结果。
type cronSchedule struct {
	minutes map[int]bool
	hours   map[int]bool
	dom     map[int]bool
	months  map[int]bool
	dow     map[int]bool
	domWild bool
	dowWild bool
}

// cronJobValidationError 携带具体的任务 ID、原始表达式与解析错误，便于注册返回与日志告警复用。
type cronJobValidationError struct {
	JobID string
	Expr  string
	Err   error
}

func (e *cronJobValidationError) Error() string {
	if e.Expr == "" {
		return fmt.Sprintf("定时任务 %q 校验失败: %v", e.JobID, e.Err)
	}
	return fmt.Sprintf("定时任务 %q 的 Cron 表达式 %q 无效: %v", e.JobID, e.Expr, e.Err)
}

func (e *cronJobValidationError) Unwrap() error {
	return e.Err
}

// validateCronJobs 按标准 5 段 Vixie Cron 语义校验一组定时任务。
// 当 allowEmptyExpr 为 false（静态清单、启动/配置热更新 Init 动态注册）时，空表达式亦立即报错；
// 当 allowEmptyExpr 为 true（仅限周期/即时 /_internal/health 心跳向后兼容旧插件占位暂停任务）时，空表达式允许通过但非空非法表达式仍严格拒绝。
func validateCronJobs(jobs []pluginsdk.CronJobSpec, allowEmptyExpr bool) error {
	seen := make(map[string]struct{}, len(jobs))
	for i, job := range jobs {
		jobID := strings.TrimSpace(job.ID)
		if jobID == "" {
			return &cronJobValidationError{
				JobID: fmt.Sprintf("#%d", i),
				Expr:  job.Expr,
				Err:   fmt.Errorf("缺少定时任务 id"),
			}
		}
		if _, dup := seen[jobID]; dup {
			return &cronJobValidationError{
				JobID: jobID,
				Expr:  job.Expr,
				Err:   fmt.Errorf("定时任务 id 重复"),
			}
		}
		seen[jobID] = struct{}{}

		trimmedExpr := strings.TrimSpace(job.Expr)
		if trimmedExpr == "" {
			if allowEmptyExpr {
				continue
			}
			return &cronJobValidationError{
				JobID: jobID,
				Expr:  job.Expr,
				Err:   fmt.Errorf("Cron 表达式不能为空"),
			}
		}
		if _, err := parseCronExpr(trimmedExpr); err != nil {
			return &cronJobValidationError{
				JobID: jobID,
				Expr:  job.Expr,
				Err:   err,
			}
		}
	}
	return nil
}

// parseCronExpr 按单一标准 5 段 Vixie Cron 语义（min hour dom mon dow）解析表达式。
// 支持月份英文 3 字母缩写 jan..dec 与星期英文 3 字母缩写 sun..sat（均大小写不敏感），
// 星期 0/7 均代表周日，dom 与 dow 同时非通配时采用 Vixie 逻辑或（OR）语义。
// 不支持 APScheduler 3.x 特有语义（0=周一、DOM/DOW AND、last）。
func parseCronExpr(expr string) (*cronSchedule, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("Cron 表达式不能为空")
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return nil, fmt.Errorf("无效的 5 段 Cron 表达式（期望 5 段，实际 %d 段）: %q", len(fields), expr)
	}
	minSet, err := parseCronField(fields[0], 0, 59, 59, nil, false)
	if err != nil {
		return nil, fmt.Errorf("分钟段错误: %w", err)
	}
	hourSet, err := parseCronField(fields[1], 0, 23, 23, nil, false)
	if err != nil {
		return nil, fmt.Errorf("小时段错误: %w", err)
	}
	domSet, err := parseCronField(fields[2], 1, 31, 30, nil, false)
	if err != nil {
		return nil, fmt.Errorf("日段错误: %w", err)
	}
	monSet, err := parseCronField(fields[3], 1, 12, 11, cronMonthAliases, false)
	if err != nil {
		return nil, fmt.Errorf("月段错误: %w", err)
	}
	dowSet, err := parseCronField(fields[4], 0, 7, 6, cronDowAliases, true)
	if err != nil {
		return nil, fmt.Errorf("周段错误: %w", err)
	}
	return &cronSchedule{
		minutes: minSet,
		hours:   hourSet,
		dom:     domSet,
		months:  monSet,
		dow:     dowSet,
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}, nil
}

func (s *cronSchedule) Matches(t time.Time) bool {
	if !s.minutes[t.Minute()] || !s.hours[t.Hour()] || !s.months[int(t.Month())] {
		return false
	}
	domMatch := s.dom[t.Day()]
	dowMatch := s.dow[int(t.Weekday())]
	switch {
	case s.domWild && s.dowWild:
		return true
	case s.domWild:
		return dowMatch
	case s.dowWild:
		return domMatch
	default:
		// 标准 Vixie Cron：dom 与 dow 均为非通配时采用逻辑或（||）语义
		return domMatch || dowMatch
	}
}

func parseCronField(raw string, minVal, maxVal, maxStep int, aliases map[string]int, isDow bool) (map[int]bool, error) {
	effectiveMax := maxVal
	if isDow && effectiveMax == 7 {
		effectiveMax = 6
	}
	out := make(map[int]bool)
	for _, part := range strings.Split(raw, ",") {
		if part == "" {
			return nil, fmt.Errorf("空子段")
		}
		hasStep := false
		step := 1
		rangePart := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			hasStep = true
			rangePart = part[:idx]
			stepRaw := part[idx+1:]
			if rangePart == "" || stepRaw == "" || strings.ContainsRune(stepRaw, '/') {
				return nil, fmt.Errorf("非法步长语法 %q", part)
			}
			st, ok := parseCronPositiveInt(stepRaw)
			if !ok || st <= 0 || st > maxStep {
				return nil, fmt.Errorf("非法步长 %q（有效范围 1..%d）", part, maxStep)
			}
			step = st
		}

		start, end := minVal, effectiveMax
		switch {
		case rangePart == "*":
			// 通配符直接覆盖 minVal..effectiveMax
		case strings.ContainsRune(rangePart, '-'):
			bounds := strings.Split(rangePart, "-")
			if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
				return nil, fmt.Errorf("非法范围 %q", part)
			}
			a, aIsName, err1 := parseCronAtom(bounds[0], minVal, maxVal, aliases)
			b, bIsName, err2 := parseCronAtom(bounds[1], minVal, maxVal, aliases)
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("非法范围 %q", part)
			}
			if aIsName != bIsName {
				return nil, fmt.Errorf("非法范围 %q（禁止混用英文名称与数字）", part)
			}
			// 标准 Vixie 星期段 0/7 均代表周日：英文范围以 sun 结尾（如 sat-sun、fri-sun、mon-sun）时将右端视为 7。
			if isDow && aIsName && bIsName && b == 0 && a > 0 {
				b = 7
			}
			if a > b {
				return nil, fmt.Errorf("非法范围 %q（起点大于终点）", part)
			}
			if hasStep && step > (b-a) {
				return nil, fmt.Errorf("非法步长 %q（步长超过区间跨度）", part)
			}
			start, end = a, b
		default:
			v, _, err := parseCronAtom(rangePart, minVal, maxVal, aliases)
			if err != nil {
				return nil, fmt.Errorf("非法数值 %q", part)
			}
			start = v
			if hasStep {
				if isDow && v > effectiveMax {
					return nil, fmt.Errorf("非法步长起点 %q（星期步长请使用 0..6 或 *）", part)
				}
				end = effectiveMax
			} else {
				end = v
			}
		}

		for v := start; v <= end; v += step {
			val := v
			if isDow && val == 7 {
				val = 0
			}
			out[val] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("字段未匹配任何有效值 %q", raw)
	}
	return out, nil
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
