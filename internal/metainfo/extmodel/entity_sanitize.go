package extmodel

import "strings"

// stripLeadingBracketYearPrefix 剥离模型实体文本中常见的行首括号年份/日期前缀，
// 例如 "(2019)1917"、"（2022.02.25）古树旋律"、"【2019】Joker"。
// 仅在括号内确为 4 位年份或 YYYY.MM.DD 形式且其后仍有内容时剥离，其余原样返回。
func stripLeadingBracketYearPrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	var open, close string
	switch {
	case strings.HasPrefix(s, "("):
		open, close = "(", ")"
	case strings.HasPrefix(s, "["):
		open, close = "[", "]"
	case strings.HasPrefix(s, "【"):
		open, close = "【", "】"
	case strings.HasPrefix(s, "（"):
		open, close = "（", "）"
	default:
		return s
	}
	body := strings.TrimPrefix(s, open)
	idx := strings.Index(body, close)
	if idx <= 0 || idx > 16 {
		return s
	}
	if !looksLikeYearOrDateInner(body[:idx]) {
		return s
	}
	rest := strings.TrimSpace(strings.TrimLeft(body[idx+len(close):], " \t._-·"))
	if rest == "" {
		return s
	}
	return rest
}

// looksLikeYearOrDateInner 判断括号内是否为 4 位年份或 YYYY.MM.DD / YYYY-MM-DD / YYYY_MM_DD。
func looksLikeYearOrDateInner(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) == 4 && allASCIIDigits(s) {
		return true
	}
	if len(s) < 6 || len(s) > 10 {
		return false
	}
	groups := strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' || r == '_' })
	if len(groups) < 2 || len(groups) > 3 {
		return false
	}
	if len(groups[0]) != 4 || !allASCIIDigits(groups[0]) {
		return false
	}
	for _, g := range groups[1:] {
		if len(g) < 1 || len(g) > 2 || !allASCIIDigits(g) {
			return false
		}
	}
	return true
}

// sanitizeModelTitleValue 清洗外置模型给出的片名实体文本。
//
// 背景（Issue #262 残留回归）：TSLM 对 "(2019)1917.2160p" 这类"行首括号年份 + 纯数字片名"
// 会输出碎片实体，例如把 "(" 标成 TITLE_EN、把 "2019)1917" 标成 YEAR。合并阶段若无条件信任
// 这些文本，宿主正确的片名会被改写成 "("、"(2019)"，最终落盘成 "( (2019)" 脏目录。
//
// 规则：
//  1. 先剥离行首括号年份/日期前缀；
//  2. 丢弃不含任何字母数字的纯标点碎片（"("、"()"、"—"）；
//  3. 只接受含片名字母的文本，或干净的纯数字片名（1917 / 2012 / 24 / 19171）；
//  4. 数字与括号混排的碎片（"2019)1917"、"(2019)"）一律丢弃。
func sanitizeModelTitleValue(val string) (string, bool) {
	val = stripLeadingBracketYearPrefix(strings.TrimSpace(val))
	val = strings.Trim(val, " \t._-·|/")
	if val == "" {
		return "", false
	}
	if !containsAlphaNum(val) {
		return "", false
	}
	if containsTitleLetter(val) {
		return val, true
	}
	if isCleanNumericTitleValue(val) {
		return val, true
	}
	return "", false
}

// cleanModelYearValue 要求年份实体是独立的 4 位年份，杜绝 "2019)1917" 这类被污染文本。
func cleanModelYearValue(val string) (string, bool) {
	v := strings.TrimSpace(val)
	if strings.ContainsAny(v, "()[]{}【】（）") {
		// 带括号时必须整体配对，"(2019" 这类半截文本属于模型碎片，直接拒绝
		pairs := [][2]string{{"(", ")"}, {"[", "]"}, {"{", "}"}, {"【", "】"}, {"（", "）"}}
		matched := false
		for _, p := range pairs {
			if strings.HasPrefix(v, p[0]) && strings.HasSuffix(v, p[1]) && len(v) == len(p[0])+4+len(p[1]) {
				v = strings.TrimSuffix(strings.TrimPrefix(v, p[0]), p[1])
				matched = true
				break
			}
		}
		if !matched {
			return "", false
		}
	}
	v = strings.TrimSpace(v)
	if len(v) != 4 || !allASCIIDigits(v) {
		return "", false
	}
	return v, true
}

// isCleanNumericTitleValue 纯数字片名（1917、2012、24、19171），不含任何括号或分隔符。
func isCleanNumericTitleValue(s string) bool {
	if len(s) == 0 || len(s) > 5 || !allASCIIDigits(s) {
		return false
	}
	return true
}

// containsTitleLetter 文本中是否含片名字母（ASCII 或非 ASCII 均可）。
func containsTitleLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80 {
			return true
		}
	}
	return false
}

// containsAlphaNum 文本中是否含任何字母或数字。
func containsAlphaNum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c >= 0x80 {
			return true
		}
	}
	return false
}

func allASCIIDigits(s string) bool {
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
