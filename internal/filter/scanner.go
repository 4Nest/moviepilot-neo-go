package filter

import (
	"regexp"
	"strings"
)

// 单遍 ASCII 词元与 UTF-8 标志位图（用于合并扫描 L1/L2/L3 与 DV 判别的全部高频词元，
// 替代 40+ 次重复 hasBoundedTokenFold / containsFold 与绝大多数常规正则状态机）。
const (
	ft4K uint64 = 1 << iota
	ft1080P
	ft720P
	ft480P
	ftBluRay
	ftRemux
	ftPureWebDL
	ftWebRip
	ftWebWord
	ftBDRipAll
	ftHDTV
	ftDVD
	ftBDEncode
	ftBDDisc
	ftBDGuard
	ftCAMStrict
	ftTS
	ftHighSrc
	ftH265
	ftHEVCOnly
	ftH264
	ftAV1
	ftDV
	ftDolbyWord
	ftHybrid
	ftHDR10Plus
	ftHDR10
	ftHDR
	ftHDRPlus
	ftHDRVivid
	ftVivid
	ftHLG
	ftEDR
	ftSDR
	ftUHD
	ftCompFull
	ftDIY
	ft3D
	ftAtmos
	ftDDPA
	ftTrueHD
	ftFLAC
	ftDTSPrefix
	ftGB
	ftCNSubASCII
	ftP8Hint
	ftP7Hint
	ftP5Hint
	ftHQ
	ftHighAudioHint
	ftCompleteHint
	ft60FPS
	ftMa10pHint
	ftHasNegZH
	ftHasNonASCII
	ftHasCNSubZH
	ftHasCNSubExactZH
	ftHasDolbyZH
	ftSingleLayerZH
	ftDualLayerZH
	ftHasFX
	ftHasMandarin
	ftHasCantonese
	ftHasNoRepost
)

// 扩展词元位图（配合主 64 位图单遍同步提取，用于 ISO / 音轨 / 剧集季号 / 原盘完整标识精准判定）。
const (
	ftExtISO uint64 = 1 << iota
	ftExtDiscAudio        // 原盘无损/原生音轨：TrueHD / DTS-HD / DTS:X / LPCM / PCM / Atmos
	ftExtStrictLossyAudio // BD-ROM 不支持的重编码有损音轨：AAC / OPUS（无原盘无损音轨时任意分辨率一律排除原盘）
	ftExtCompatLossyAudio // 商业 1080p 原盘允许但 4K UHD 重编码常见的有损音轨：DDP / DD+ / EAC3 / E-AC-3 / DDPA
	ftExtAC3Audio         // AC3 / AC-3 / DD5.1 / DD2.0
	ftExtVC1MPEG2         // VC-1 / VC1 / MPEG-2 / MPEG2 / MVC（3D 蓝光原盘）
	ftExtSeasonTag        // 剧集季号（S01 / S02 / S01E01 / Season）
	ftExtCompleteDisc     // 明确邻接蓝光的完整原盘词组（COMPLETE.BLURAY / COMPLETE.UHD / FULL.BLURAY 等）
)

// isExplicitBDDisc 判断位图是否包含明确蓝光原盘介质标识（BDMV/BD25/BD50/BD66/BD100 或 BluRay+ISO）。
// 严格排除孤立 ISO（如 DVD.ISO 缺少 ftBluRay 时绝不误判为蓝光原盘）与 MiniBD 重编码。
func isExplicitBDDisc(bits, ext uint64) bool {
	return (bits&ftBDDisc) != 0 || ((bits&ftBluRay) != 0 && (ext&ftExtISO) != 0)
}

func scanCodecPairBits(tok, tok2 string) uint64 {
	if len(tok) != 1 {
		return 0
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'h':
		if equalsLowerASCII(tok2, "265") {
			return ftH265 | ftHEVCOnly
		}
		if equalsLowerASCII(tok2, "264") {
			return ftH264
		}
	case 'x':
		if equalsLowerASCII(tok2, "265") {
			return ftH265 | ftBDEncode
		}
		if equalsLowerASCII(tok2, "264") {
			return ftH264 | ftBDEncode
		}
	}
	return 0
}

func isSeasonCodeToken(tok string) bool {
	tLen := len(tok)
	if tLen < 2 || tLen > 8 {
		return false
	}
	if tok[0] != 's' && tok[0] != 'S' {
		return false
	}
	// 匹配 S1 / S01 / S12 / S01E01 / S01E10 等剧集季号词元
	idx := 1
	digits := 0
	for idx < tLen && tok[idx] >= '0' && tok[idx] <= '9' {
		idx++
		digits++
	}
	if digits < 1 || digits > 2 {
		return false
	}
	if idx == tLen {
		return true
	}
	if tok[idx] != 'e' && tok[idx] != 'E' {
		return false
	}
	idx++
	eDigits := 0
	for idx < tLen && tok[idx] >= '0' && tok[idx] <= '9' {
		idx++
		eDigits++
	}
	return eDigits >= 1 && idx == tLen
}

func isCompleteDiscNeighborToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'b':
		return equalsLowerASCII(tok, "bluray") || equalsLowerASCII(tok, "blu") ||
			equalsLowerASCII(tok, "bd") || equalsLowerASCII(tok, "bdmv")
	case 'i':
		return equalsLowerASCII(tok, "iso")
	case 'm':
		return equalsLowerASCII(tok, "mbluray")
	case 'r':
		return equalsLowerASCII(tok, "ray")
	case 'u':
		return equalsLowerASCII(tok, "uhd") || equalsLowerASCII(tok, "ultrahd")
	default:
		return false
	}
}

// isCompleteDiscContext 检查 COMPLETE/FULL 左右紧邻（单分隔符）是否存在 BluRay/UHD/BDMV/ISO 等原盘词，
// 用于精准区分 COMPLETE.BLURAY / COMPLETE.UHD.BLURAY 与剧集整季 S01.COMPLETE。
func isCompleteDiscContext(s string, start, end int) bool {
	// 检查右侧邻词（COMPLETE.BLURAY / COMPLETE.UHD / FULL.BLURAY）
	if end < len(s) {
		j := end
		for j < len(s) && (s[j] == ' ' || s[j] == '.' || s[j] == '_' || s[j] == '-') {
			j++
		}
		if j < len(s) && isASCIIAlphaNumFilter(s[j]) {
			k := j + 1
			for k < len(s) && isASCIIAlphaNumFilter(s[k]) {
				k++
			}
			if isCompleteDiscNeighborToken(s[j:k]) {
				return true
			}
		}
	}
	// 检查左侧邻词（BLURAY.COMPLETE / Blu-ray.FULL）
	if start > 0 {
		j := start - 1
		for j >= 0 && (s[j] == ' ' || s[j] == '.' || s[j] == '_' || s[j] == '-') {
			j--
		}
		if j >= 0 && isASCIIAlphaNumFilter(s[j]) {
			k := j
			for k > 0 && isASCIIAlphaNumFilter(s[k-1]) {
				k--
			}
			if isCompleteDiscNeighborToken(s[k : j+1]) {
				return true
			}
		}
	}
	return false
}

// isBDEncodeToken 判断独立词元 encode 是否作为重编码标签出现，
// 严格排除媒体信息字段标签（如 "Video encode: H264" / "Audio encode:" / "Encode: AVC"）。
func isBDEncodeToken(s string, start, end int) bool {
	// 1. 右侧跳过空白后紧跟 ASCII ':' 或中文冒号 '：'（0xEF 0xBC 0x9A）视为键名而非压制标签
	j := end
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j < len(s) {
		if s[j] == ':' {
			return false
		}
		if s[j] == 0xEF && j+2 < len(s) && s[j+1] == 0xBC && s[j+2] == 0x9A {
			return false
		}
	}
	// 2. 左侧紧邻 video / audio / sub / subtitle 时属于字段描述（如 "Video encode H264"）
	p := start - 1
	for p >= 0 && (s[p] == ' ' || s[p] == '\t' || s[p] == '.' || s[p] == '_' || s[p] == '-' || s[p] == '/') {
		p--
	}
	if p >= 0 && isASCIIAlphaNumFilter(s[p]) {
		ps := p
		for ps > 0 && isASCIIAlphaNumFilter(s[ps-1]) {
			ps--
		}
		prev := s[ps : p+1]
		if equalsLowerASCII(prev, "video") || equalsLowerASCII(prev, "audio") ||
			equalsLowerASCII(prev, "sub") || equalsLowerASCII(prev, "subtitle") {
			return false
		}
	}
	return true
}

func toLowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func equalsLowerASCII(s string, lit string) bool {
	if len(s) != len(lit) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if toLowerASCIIByte(s[i]) != lit[i] {
			return false
		}
	}
	return true
}

func hasPrefixLowerASCII(s string, lit string) bool {
	if len(s) < len(lit) {
		return false
	}
	for i := 0; i < len(lit); i++ {
		if toLowerASCIIByte(s[i]) != lit[i] {
			return false
		}
	}
	return true
}

func isASCIIAlphaFilter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// scanCombinedTokens 在单遍线性字节扫描中同步提取全部定界 ASCII 词元与 UTF-8 语言/否定线索，零堆分配。
func scanCombinedTokens(s string) uint64 {
	bits, _ := scanTokensExt(s)
	return bits
}

// scanTokensExt 在单遍线性字节扫描中同步提取主 64 位特征位图与扩展位图，零堆分配。
func scanTokensExt(s string) (uint64, uint64) {
	var bits uint64
	var ext uint64
	n := len(s)
	i := 0
	for i < n {
		b := s[i]
		if b >= 0x80 {
			bits |= ftHasNonASCII
			// 同步检测中文否定字、中文字符提示、杜比/单层/双层/中字精确短语/粤/国/特/禁转线索（严格按 UTF-8 首字节长度步进）
			if b >= 0xE0 && b <= 0xEF && i+2 < n {
				b1, b2 := s[i+1], s[i+2]
				switch b {
				case 0xE4:
					// 中(E4B8AD) / 不(E4B88D)
					if b1 == 0xB8 && b2 == 0xAD {
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xAD && s[i+5] == 0x97 {
							bits |= ftHasCNSubExactZH // 中字(E4B8AD E5AD97)
						} else if i+5 < n && s[i+3] == 0xE6 && s[i+4] == 0x96 && s[i+5] == 0x87 {
							bits |= ftHasCNSubExactZH // 中文(E4B8AD E69687)
						}
					} else if b1 == 0xB8 && b2 == 0x8D {
						bits |= ftHasNegZH // 不(用于 不是/不含/不包含/不包括)
					}
				case 0xE5:
					// 国(E59BBD) 國(E59C8B) 内(E58685) 內(E585A7) 双(E58F8C) 单(E58D95) 單(E596AE)
					switch {
					case b1 == 0x9B && b2 == 0xBD:
						bits |= ftHasCNSubZH | ftHasMandarin
						if i+5 < n && s[i+3] == 0xE8 && s[i+4] == 0xAF && s[i+5] == 0xAD {
							bits |= ftHasCNSubExactZH // 国语(E59BBD E8AFAD)
						}
					case b1 == 0x9C && b2 == 0x8B:
						bits |= ftHasCNSubZH | ftHasMandarin
						if i+5 < n && s[i+3] == 0xE8 && s[i+4] == 0xAA && s[i+5] == 0x9E {
							bits |= ftHasCNSubExactZH // 國語(E59C8B E8AA9E)
						}
					case b1 == 0x86 && b2 == 0x85:
						bits |= ftHasCNSubZH
					case b1 == 0x85 && b2 == 0xA7:
						bits |= ftHasCNSubZH
					case b1 == 0x8F && b2 == 0x8C:
						bits |= ftHasCNSubZH
						// 双层(E58F8C E5B182)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82 {
							bits |= ftDualLayerZH
						}
					case b1 == 0x8D && b2 == 0x95:
						// 单层(E58D95 E5B182)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82 {
							bits |= ftSingleLayerZH
						}
					case b1 == 0x96 && b2 == 0xAE:
						// 單層(E596AE E5B1A4)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4 {
							bits |= ftSingleLayerZH
						}
					}
				case 0xE6:
					// 否定首字: 无(E697A0) 没(E6B2A1) 沒(E6B292) 未(E69CAA)
					if (b1 == 0x97 && b2 == 0xA0) || (b1 == 0xB2 && (b2 == 0xA1 || b2 == 0x92)) || (b1 == 0x9C && b2 == 0xAA) {
						bits |= ftHasNegZH
					} else if b1 == 0x9D && b2 == 0x9C {
						bits |= ftHasDolbyZH // 杜(E69D9C)
					} else if (b1 == 0xB1 && b2 == 0x89) || (b1 == 0xBC && b2 == 0xA2) {
						bits |= ftHasCNSubZH // 汉 / 漢
					}
				case 0xE7:
					// 無(E784A1)
					if b1 == 0x84 && b2 == 0xA1 {
						bits |= ftHasNegZH
					}
					// 简(E7AE80) 簡(E7B0A1) 繁(E7B981) 特(E789B9) 禁(E7A681) 粤(E7B2A4) 粵(E7B2B5)
					switch {
					case b1 == 0xAE && b2 == 0x80:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE4 && s[i+4] == 0xBD && s[i+5] == 0x93 {
							bits |= ftHasCNSubExactZH // 简体(E7AE80 E4BD93)
						} else if i+5 < n && s[i+3] == 0xE7 && s[i+4] == 0xB9 && s[i+5] == 0x81 {
							bits |= ftHasCNSubExactZH // 简繁(E7AE80 E7B981)
						}
					case b1 == 0xB0 && b2 == 0xA1:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE9 && s[i+4] == 0xAB && s[i+5] == 0x94 {
							bits |= ftHasCNSubExactZH // 簡體(E7B0A1 E9AB94)
						} else if i+5 < n && s[i+3] == 0xE7 && s[i+4] == 0xB9 && s[i+5] == 0x81 {
							bits |= ftHasCNSubExactZH // 簡繁(E7B0A1 E7B981)
						}
					case b1 == 0xB9 && b2 == 0x81:
						bits |= ftHasCNSubZH
						if i+5 < n && s[i+3] == 0xE9 && s[i+4] == 0xAB && s[i+5] == 0x94 {
							bits |= ftHasCNSubExactZH // 繁體(E7B981 E9AB94)
						} else if i+5 < n && s[i+3] == 0xE4 && s[i+4] == 0xBD && s[i+5] == 0x93 {
							bits |= ftHasCNSubExactZH // 繁体(E7B981 E4BD93)
						}
					case b1 == 0x89 && b2 == 0xB9:
						bits |= ftHasFX
					case b1 == 0xA6 && b2 == 0x81:
						bits |= ftHasNoRepost
					case (b1 == 0xB2 && b2 == 0xA4) || (b1 == 0xB2 && b2 == 0xB5):
						bits |= ftHasCantonese
					}
				case 0xE9:
					// 非(E99D9E)
					if b1 == 0x9D && b2 == 0x9E {
						bits |= ftHasNegZH
					} else if b1 == 0x9B && b2 == 0x99 {
						bits |= ftHasCNSubZH // 雙(E99B99)
						// 雙層(E99B99 E5B1A4)
						if i+5 < n && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4 {
							bits |= ftDualLayerZH
						}
					}
				case 0xE8:
					// 菁(E88F81) 触发菁彩HDR检测
					if b1 == 0x8F && b2 == 0x81 {
						bits |= ftVivid
					}
				}
				i += 3
				continue
			}
			if b >= 0xC2 && b <= 0xDF && i+1 < n {
				i += 2
			} else if b >= 0xF0 && b <= 0xF4 && i+3 < n {
				i += 4
			} else {
				i++
			}
			continue
		}

		if !isASCIIAlphaNumFilter(b) {
			i++
			continue
		}

		start := i
		i++
		for i < n && isASCIIAlphaNumFilter(s[i]) {
			i++
		}
		end := i
		tok := s[start:end]
		tLen := end - start

		// 扫描词内 p5/P5（排除 ddP5/DDP5）以及 60帧 等跨字面量触发
		for k := 0; k+1 < tLen; k++ {
			if (tok[k] == 'p' || tok[k] == 'P') && tok[k+1] == '5' {
				if (start+k) == 0 || (s[start+k-1] != 'd' && s[start+k-1] != 'D') {
					bits |= ftP5Hint
					break
				}
			}
		}

		// 检查常见前导拼接分隔符（'-', '.', '+', '_'）构成的复合词元
		if end < n {
			sep := s[end]
			switch sep {
			case '+':
				afterPlusEnd := end + 1
				rightDelim := afterPlusEnd >= n || !isASCIIAlphaNumFilter(s[afterPlusEnd])
				if rightDelim {
					if equalsLowerASCII(tok, "hdr10") {
						bits |= ftHDR10Plus | ftHDR
					} else if equalsLowerASCII(tok, "hdr") {
						bits |= ftHDRPlus | ftHDR
					} else if equalsLowerASCII(tok, "dd") {
						bits |= ftHighAudioHint
						ext |= ftExtCompatLossyAudio
					}
				} else if equalsLowerASCII(tok, "bl") && hasPrefixLowerASCII(s[afterPlusEnd:], "el") {
					bits |= ftP7Hint
				} else if equalsLowerASCII(tok, "dd") {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				}
			case ':':
				if end+1 < n && equalsLowerASCII(tok, "dts") && (s[end+1] == 'x' || s[end+1] == 'X') {
					bits |= ftDTSPrefix | ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case '-':
				if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					bits |= scanCodecPairBits(tok, tok2)
					switch toLowerASCIIByte(tok[0]) {
					case 'a':
						if equalsLowerASCII(tok, "ac") && equalsLowerASCII(tok2, "3") {
							ext |= ftExtAC3Audio
						}
					case 'w':
						if equalsLowerASCII(tok, "web") {
							if equalsLowerASCII(tok2, "dl") {
								bits |= ftPureWebDL | ftHighSrc
							} else if equalsLowerASCII(tok2, "rip") {
								bits |= ftWebRip
							}
						}
					case 'b':
						if equalsLowerASCII(tok, "blu") && equalsLowerASCII(tok2, "ray") {
							bits |= ftBluRay | ftBDGuard | ftHighSrc
						} else if equalsLowerASCII(tok, "bd") {
							switch {
							case equalsLowerASCII(tok2, "rip"):
								bits |= ftBDRipAll | ftBDEncode | ftHighSrc
							case equalsLowerASCII(tok2, "25") || equalsLowerASCII(tok2, "50"):
								bits |= ftBDDisc
							case equalsLowerASCII(tok2, "66") || equalsLowerASCII(tok2, "100"):
								bits |= ftBDDisc | ftBDGuard
							}
						} else if equalsLowerASCII(tok, "br") && equalsLowerASCII(tok2, "rip") {
							bits |= ftBDRipAll | ftBDEncode
						}
					case 'm':
						if equalsLowerASCII(tok, "mpeg") && equalsLowerASCII(tok2, "2") {
							bits |= ftHighSrc
							ext |= ftExtVC1MPEG2
						} else if equalsLowerASCII(tok, "mini") && equalsLowerASCII(tok2, "bd") {
							bits |= ftBDRipAll | ftBDEncode
						}
					case 'v':
						if equalsLowerASCII(tok, "vc") && equalsLowerASCII(tok2, "1") {
							ext |= ftExtVC1MPEG2
						}
					case 'd':
						if equalsLowerASCII(tok, "dts") {
							bits |= ftDTSPrefix | ftHighAudioHint
							if hasPrefixLowerASCII(tok2, "hd") || equalsLowerASCII(tok2, "x") {
								ext |= ftExtDiscAudio
							}
						}
					case 'e':
						if equalsLowerASCII(tok, "e") && equalsLowerASCII(tok2, "ac") {
							bits |= ftHighAudioHint
							ext |= ftExtCompatLossyAudio
						}
					case 'z':
						if equalsLowerASCII(tok, "zh") && (equalsLowerASCII(tok2, "cn") || equalsLowerASCII(tok2, "tw") || equalsLowerASCII(tok2, "hans") || equalsLowerASCII(tok2, "hant")) {
							bits |= ftCNSubASCII
						}
					}
				}
			case '.':
				if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					bits |= scanCodecPairBits(tok, tok2)
					if toLowerASCIIByte(tok[0]) == 'd' && (equalsLowerASCII(tok, "dvhe") || equalsLowerASCII(tok, "dvh1")) {
						if equalsLowerASCII(tok2, "08") {
							bits |= ftP8Hint
						} else if equalsLowerASCII(tok2, "07") {
							bits |= ftP7Hint
						} else if equalsLowerASCII(tok2, "05") {
							bits |= ftP5Hint
						}
					}
				}
			case '_':
				if equalsLowerASCII(tok, "ma10p") || equalsLowerASCII(tok, "ma10") {
					bits |= ftMa10pHint | ftBDEncode
				} else if end+1 < n && isASCIIAlphaNumFilter(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNumFilter(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					bits |= scanCodecPairBits(tok, tok2)
					switch toLowerASCIIByte(tok[0]) {
					case 'z':
						if equalsLowerASCII(tok, "zh") && (equalsLowerASCII(tok2, "cn") || equalsLowerASCII(tok2, "tw") || equalsLowerASCII(tok2, "hans") || equalsLowerASCII(tok2, "hant")) {
							bits |= ftCNSubASCII
						}
					case 'b':
						if equalsLowerASCII(tok, "blu") && equalsLowerASCII(tok2, "ray") {
							bits |= ftBluRay | ftBDGuard | ftHighSrc
						} else if equalsLowerASCII(tok, "bd") {
							switch {
							case equalsLowerASCII(tok2, "rip"):
								bits |= ftBDRipAll | ftBDEncode | ftHighSrc
							case equalsLowerASCII(tok2, "25") || equalsLowerASCII(tok2, "50"):
								bits |= ftBDDisc
							case equalsLowerASCII(tok2, "66") || equalsLowerASCII(tok2, "100"):
								bits |= ftBDDisc | ftBDGuard
							}
						} else if equalsLowerASCII(tok, "br") && equalsLowerASCII(tok2, "rip") {
							bits |= ftBDRipAll | ftBDEncode
						}
					case 'm':
						if equalsLowerASCII(tok, "mini") && equalsLowerASCII(tok2, "bd") {
							bits |= ftBDRipAll | ftBDEncode
						}
					case 'w':
						if equalsLowerASCII(tok, "web") {
							if equalsLowerASCII(tok2, "dl") {
								bits |= ftPureWebDL | ftHighSrc
							} else if equalsLowerASCII(tok2, "rip") {
								bits |= ftWebRip
							}
						}
					}
				}
			}
		}

		// 检查前置缀字符非字母边界匹配类词（TrueHD7.1 / DDPA5.1 / FLACx2 / DTSX7.1 / DDP5.1 / AAC2.0 / AC35.1 / LPCM2.0 / DVHDR）
		if tLen >= 3 {
			switch toLowerASCIIByte(tok[0]) {
			case 'a':
				if hasPrefixLowerASCII(tok, "aac") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtStrictLossyAudio
				} else if hasPrefixLowerASCII(tok, "ac3") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtAC3Audio
				}
			case 't':
				if tLen >= 6 && hasPrefixLowerASCII(tok, "truehd") && (tLen == 6 || !isASCIIAlphaFilter(tok[6])) {
					bits |= ftTrueHD | ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case 'd':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "ddpa") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftDDPA
					ext |= ftExtCompatLossyAudio
				} else if hasPrefixLowerASCII(tok, "ddp") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				} else if hasPrefixLowerASCII(tok, "dd") && tok[2] >= '1' && tok[2] <= '7' {
					ext |= ftExtAC3Audio
				} else if hasPrefixLowerASCII(tok, "dts") {
					bits |= ftDTSPrefix | ftHighAudioHint
					if (tLen >= 5 && hasPrefixLowerASCII(tok, "dtshd")) || (tLen >= 4 && hasPrefixLowerASCII(tok, "dtsx")) {
						ext |= ftExtDiscAudio
					}
				} else if tLen >= 5 && hasPrefixLowerASCII(tok, "dvhdr") {
					bits |= ftDV
				}
			case 'e':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "eac3") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftHighAudioHint
					ext |= ftExtCompatLossyAudio
				}
			case 'f':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "flac") {
					if tLen == 4 || !isASCIIAlphaFilter(tok[4]) ||
						(tLen == 6 && toLowerASCIIByte(tok[4]) == 'x' && tok[5] >= '1' && tok[5] <= '9') {
						bits |= ftFLAC | ftHighAudioHint
					}
				}
			case 'l':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "lpcm") && (tLen == 4 || !isASCIIAlphaFilter(tok[4])) {
					bits |= ftHighAudioHint
					ext |= ftExtDiscAudio
				}
			case 'o':
				if tLen >= 4 && hasPrefixLowerASCII(tok, "opus") && (tLen == 4 || (tok[4] >= '0' && tok[4] <= '9')) {
					ext |= ftExtStrictLossyAudio
				}
			case 'p':
				if hasPrefixLowerASCII(tok, "pcm") && (tLen == 3 || (tok[3] >= '0' && tok[3] <= '9')) {
					ext |= ftExtDiscAudio
				}
			}
		}

		// 处理标准定界词（switch (tLen, firstLowerChar) 高速分发，零切片分配）
		if tLen < 2 || tLen > 12 {
			continue
		}
		switch toLowerASCIIByte(tok[0]) {
		case '1':
			if equalsLowerASCII(tok, "1080p") || equalsLowerASCII(tok, "1080i") {
				bits |= ft1080P
			} else if equalsLowerASCII(tok, "1440x1080") {
				bits |= ftHighSrc
			}
		case '2':
			if equalsLowerASCII(tok, "2160p") {
				bits |= ft4K | ftHighSrc
			} else if equalsLowerASCII(tok, "2160i") {
				bits |= ft4K
			}
		case '3':
			if equalsLowerASCII(tok, "3d") {
				bits |= ft3D
			}
		case '4':
			if equalsLowerASCII(tok, "4k") {
				bits |= ft4K
			} else if equalsLowerASCII(tok, "480p") || equalsLowerASCII(tok, "480i") {
				bits |= ft480P
			}
		case '5':
			if equalsLowerASCII(tok, "576p") || equalsLowerASCII(tok, "576i") {
				bits |= ft480P
			}
		case '6':
			if equalsLowerASCII(tok, "60fps") {
				bits |= ft60FPS
			}
		case '7':
			if equalsLowerASCII(tok, "720p") || equalsLowerASCII(tok, "720i") {
				bits |= ft720P
			}
		case 'a':
			if equalsLowerASCII(tok, "atmos") {
				bits |= ftAtmos
				ext |= ftExtDiscAudio
			} else if equalsLowerASCII(tok, "avc") {
				bits |= ftH264
			} else if equalsLowerASCII(tok, "av1") {
				bits |= ftAV1
			}
		case 'b':
			switch {
			case equalsLowerASCII(tok, "bluray"):
				bits |= ftBluRay | ftBDGuard | ftHighSrc
			case equalsLowerASCII(tok, "bdremux"):
				bits |= ftRemux | ftHighSrc
			case equalsLowerASCII(tok, "bdrip"):
				bits |= ftBDRipAll | ftBDEncode | ftHighSrc
			case equalsLowerASCII(tok, "brrip"):
				bits |= ftBDRipAll | ftBDEncode
			case equalsLowerASCII(tok, "bdmv") || equalsLowerASCII(tok, "bd66") || equalsLowerASCII(tok, "bd100"):
				bits |= ftBDDisc | ftBDGuard
			case equalsLowerASCII(tok, "bd50") || equalsLowerASCII(tok, "bd25"):
				bits |= ftBDDisc
			case equalsLowerASCII(tok, "big5"):
				bits |= ftCNSubASCII
			}
		case 'c':
			switch {
			case equalsLowerASCII(tok, "chs") || equalsLowerASCII(tok, "cht"):
				bits |= ftCNSubASCII
			case equalsLowerASCII(tok, "complete"):
				bits |= ftCompFull | ftCompleteHint
				if isCompleteDiscContext(s, start, end) {
					ext |= ftExtCompleteDisc
				}
			case equalsLowerASCII(tok, "cam"):
				bits |= ftCAMStrict
			}
		case 'd':
			switch {
			case equalsLowerASCII(tok, "dv") || equalsLowerASCII(tok, "dovi") || equalsLowerASCII(tok, "dolbyvision"):
				bits |= ftDV
			case equalsLowerASCII(tok, "dolby"):
				bits |= ftDolbyWord
			case equalsLowerASCII(tok, "diy"):
				bits |= ftDIY
			case equalsLowerASCII(tok, "dvd") || equalsLowerASCII(tok, "dvdrip") || equalsLowerASCII(tok, "dvd5") || equalsLowerASCII(tok, "dvd9"):
				bits |= ftDVD
			case equalsLowerASCII(tok, "dvdscr"):
				bits |= ftCAMStrict
			}
		case 'e':
			if equalsLowerASCII(tok, "edr") {
				bits |= ftEDR
			} else if equalsLowerASCII(tok, "encode") && isBDEncodeToken(s, start, end) {
				bits |= ftBDEncode
			} else if equalsLowerASCII(tok, "eac3") {
				bits |= ftHighAudioHint
				ext |= ftExtCompatLossyAudio
			}
		case 'f':
			if equalsLowerASCII(tok, "full") {
				bits |= ftCompFull | ftCompleteHint
				if isCompleteDiscContext(s, start, end) {
					ext |= ftExtCompleteDisc
				}
			} else if equalsLowerASCII(tok, "fin") {
				bits |= ftCompleteHint
			} else if equalsLowerASCII(tok, "fel") {
				bits |= ftP7Hint
			}
		case 'g':
			if equalsLowerASCII(tok, "gb") && isSubtitleGBToken(s, start, end) {
				bits |= ftGB
			}
		case 'h':
			switch {
			case equalsLowerASCII(tok, "hdr10"):
				bits |= ftHDR10 | ftHDR
			case equalsLowerASCII(tok, "hdr"):
				bits |= ftHDR
			case equalsLowerASCII(tok, "hdr10p") || equalsLowerASCII(tok, "hdr10plus"):
				bits |= ftHDR10Plus | ftHDR
			case equalsLowerASCII(tok, "hdrvivid"):
				bits |= ftHDRVivid | ftHDR
			case equalsLowerASCII(tok, "hlg"):
				bits |= ftHLG
			case equalsLowerASCII(tok, "hybrid"):
				bits |= ftHybrid
			case equalsLowerASCII(tok, "hevc") || equalsLowerASCII(tok, "h265"):
				bits |= ftH265 | ftHEVCOnly
			case equalsLowerASCII(tok, "h264"):
				bits |= ftH264
			case equalsLowerASCII(tok, "hi10p") || equalsLowerASCII(tok, "hi10"):
				bits |= ftBDEncode
			case equalsLowerASCII(tok, "hdtv"):
				bits |= ftHDTV | ftHighSrc
			case equalsLowerASCII(tok, "hdtvraw"):
				bits |= ftHighSrc
			case equalsLowerASCII(tok, "hdcam") || equalsLowerASCII(tok, "hdts") || equalsLowerASCII(tok, "hdtc"):
				bits |= ftCAMStrict
			case equalsLowerASCII(tok, "hq"):
				bits |= ftHQ
			}
		case 'i':
			if equalsLowerASCII(tok, "iso") {
				ext |= ftExtISO
			}
		case 'j':
			if equalsLowerASCII(tok, "jpsc") || equalsLowerASCII(tok, "jptc") {
				bits |= ftCNSubASCII
			}
		case 'l':
			if equalsLowerASCII(tok, "lpcm") {
				bits |= ftHighAudioHint
				ext |= ftExtDiscAudio
			}
		case 'm':
			if equalsLowerASCII(tok, "muhd") {
				bits |= ftBDEncode
			} else if equalsLowerASCII(tok, "ma10p") || equalsLowerASCII(tok, "ma10") {
				bits |= ftBDEncode | ftMa10pHint
			} else if equalsLowerASCII(tok, "mel") {
				bits |= ftP7Hint
			} else if equalsLowerASCII(tok, "minibd") {
				bits |= ftBDRipAll | ftBDEncode
			} else if equalsLowerASCII(tok, "mpeg2") {
				bits |= ftHighSrc
				ext |= ftExtVC1MPEG2
			} else if equalsLowerASCII(tok, "mvc") {
				ext |= ftExtVC1MPEG2
			}
		case 'p':
			if equalsLowerASCII(tok, "p8") {
				bits |= ftP8Hint
			} else if equalsLowerASCII(tok, "p7") {
				bits |= ftP7Hint
			} else if equalsLowerASCII(tok, "profile") {
				bits |= ftP8Hint | ftP7Hint | ftP5Hint
			}
		case 'r':
			if equalsLowerASCII(tok, "remux") {
				bits |= ftRemux | ftHighSrc
			}
		case 's':
			if equalsLowerASCII(tok, "sdr") {
				bits |= ftSDR
			} else if equalsLowerASCII(tok, "scr") {
				bits |= ftCAMStrict
			} else if equalsLowerASCII(tok, "season") || isSeasonCodeToken(tok) {
				ext |= ftExtSeasonTag
			}
		case 't':
			if equalsLowerASCII(tok, "ts") {
				bits |= ftTS
			} else if equalsLowerASCII(tok, "tc") || equalsLowerASCII(tok, "telesync") || equalsLowerASCII(tok, "telecine") {
				bits |= ftCAMStrict
			}
		case 'u':
			switch {
			case equalsLowerASCII(tok, "uhd") || equalsLowerASCII(tok, "ultrahd"):
				bits |= ftUHD
			case equalsLowerASCII(tok, "uhdtv"):
				bits |= ftHDTV | ftHighSrc
			case equalsLowerASCII(tok, "uhdremux"):
				bits |= ftRemux | ftHighSrc
			case equalsLowerASCII(tok, "uhdbdrip") || equalsLowerASCII(tok, "uhdbrrip"):
				bits |= ftBDRipAll | ftBDEncode
			}
		case 'v':
			if equalsLowerASCII(tok, "vivid") {
				bits |= ftVivid
			} else if equalsLowerASCII(tok, "vc1") {
				ext |= ftExtVC1MPEG2
			}
		case 'w':
			switch {
			case equalsLowerASCII(tok, "webdl"):
				bits |= ftPureWebDL | ftHighSrc
			case equalsLowerASCII(tok, "webrip"):
				bits |= ftWebRip | ftHighSrc
			case equalsLowerASCII(tok, "web"):
				bits |= ftWebWord
			}
		case 'x':
			switch {
			case equalsLowerASCII(tok, "x265"):
				bits |= ftH265 | ftBDEncode
			case equalsLowerASCII(tok, "x264"):
				bits |= ftH264 | ftBDEncode
			case equalsLowerASCII(tok, "x2160"):
				bits |= ft4K
			case equalsLowerASCII(tok, "x1080"):
				bits |= ft1080P
			case equalsLowerASCII(tok, "x720"):
				bits |= ft720P
			}
		case 'z':
			if equalsLowerASCII(tok, "zhcn") || equalsLowerASCII(tok, "zhtw") || equalsLowerASCII(tok, "zhhans") || equalsLowerASCII(tok, "zhhant") {
				bits |= ftCNSubASCII
			}
		}
	}
	return bits, ext
}

func isGBSeparator(b byte) bool {
	return b == ' ' || b == '.' || b == '_' || b == '-' || b == '/' || b == '&' || b == '+' || b == '|' || b == ','
}

func isSubtitleGBPairToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'a':
		return equalsLowerASCII(tok, "ass")
	case 'b':
		return equalsLowerASCII(tok, "big5")
	case 'c':
		return equalsLowerASCII(tok, "chs") || equalsLowerASCII(tok, "cht") || equalsLowerASCII(tok, "cn")
	case 'g':
		return equalsLowerASCII(tok, "gbk")
	case 'j':
		return equalsLowerASCII(tok, "jp") || equalsLowerASCII(tok, "jpn") || equalsLowerASCII(tok, "jap") ||
			equalsLowerASCII(tok, "jpsc") || equalsLowerASCII(tok, "jptc")
	case 'p':
		return equalsLowerASCII(tok, "pgs")
	case 's':
		return equalsLowerASCII(tok, "sc") || equalsLowerASCII(tok, "srt") || equalsLowerASCII(tok, "sup") ||
			equalsLowerASCII(tok, "sub") || equalsLowerASCII(tok, "subs")
	case 't':
		return equalsLowerASCII(tok, "tc")
	case 'u':
		return equalsLowerASCII(tok, "utf8")
	default:
		return false
	}
}

func isGBRegionOrMediaToken(tok string) bool {
	if tok == "" {
		return false
	}
	switch toLowerASCIIByte(tok[0]) {
	case 'a':
		return equalsLowerASCII(tok, "au")
	case 'b':
		return equalsLowerASCII(tok, "bluray") || equalsLowerASCII(tok, "blu") || equalsLowerASCII(tok, "bdrip")
	case 'c':
		return equalsLowerASCII(tok, "ca")
	case 'd':
		return equalsLowerASCII(tok, "de") || equalsLowerASCII(tok, "dvd") || equalsLowerASCII(tok, "dvdrip")
	case 'e':
		return equalsLowerASCII(tok, "eu") || equalsLowerASCII(tok, "en") || equalsLowerASCII(tok, "eng")
	case 'f':
		return equalsLowerASCII(tok, "fr")
	case 'r':
		return equalsLowerASCII(tok, "remux")
	case 'u':
		return equalsLowerASCII(tok, "uk") || equalsLowerASCII(tok, "us") || equalsLowerASCII(tok, "usa") || equalsLowerASCII(tok, "uhd")
	case 'w':
		return equalsLowerASCII(tok, "web") || equalsLowerASCII(tok, "webdl") || equalsLowerASCII(tok, "webrip")
	default:
		return false
	}
}

func isCNSubRuneBytes(b0, b1, b2 byte) bool {
	switch b0 {
	case 0xE4:
		// 中(E4B8AD)
		return b1 == 0xB8 && b2 == 0xAD
	case 0xE5:
		// 内(E58685) 內(E585A7) 双(E58F8C) 字(E5AD97) 封(E5B081) 嵌(E5B58C)
		return (b1 == 0x86 && b2 == 0x85) || (b1 == 0x85 && b2 == 0xA7) ||
			(b1 == 0x8F && b2 == 0x8C) || (b1 == 0xAD && b2 == 0x97) ||
			(b1 == 0xB0 && b2 == 0x81) || (b1 == 0xB5 && b2 == 0x8C)
	case 0xE6:
		// 汉(E6B189) 漢(E6BCA2)
		return (b1 == 0xB1 && b2 == 0x89) || (b1 == 0xBC && b2 == 0xA2)
	case 0xE7:
		// 简(E7AE80) 簡(E7B0A1) 繁(E7B981)
		return (b1 == 0xAE && b2 == 0x80) || (b1 == 0xB0 && b2 == 0xA1) || (b1 == 0xB9 && b2 == 0x81)
	case 0xE9:
		// 雙(E99B99)
		return b1 == 0x9B && b2 == 0x99
	default:
		return false
	}
}

func isInsideSubtitleBrackets(s string, start, end int) bool {
	// 向左查找最近的未闭合 '[' 或 '【'
	openKind := 0 // 1: '[', 2: '【'
	for i := start - 1; i >= 0; i-- {
		switch s[i] {
		case ']':
			return false
		case '[':
			openKind = 1
		case 0x91:
			if i >= 2 && s[i-2] == 0xE3 && s[i-1] == 0x80 {
				return false // '】'
			}
		case 0x90:
			if i >= 2 && s[i-2] == 0xE3 && s[i-1] == 0x80 {
				openKind = 2 // '【'
			}
		}
		if openKind != 0 {
			break
		}
	}
	if openKind == 0 {
		return false
	}
	// 向右查找匹配的 ']' 或 '】'
	for i := end; i < len(s); i++ {
		if openKind == 1 {
			if s[i] == '[' {
				return false
			}
			if s[i] == ']' {
				return true
			}
		} else {
			if s[i] == 0xE3 && i+2 < len(s) && s[i+1] == 0x80 {
				if s[i+2] == 0x90 {
					return false // '【'
				}
				if s[i+2] == 0x91 {
					return true // '】'
				}
			}
		}
	}
	return false
}

// isSubtitleGBToken 仅在简体中文字幕语境下确认独立词元 GB（如 [GB]、【GB】、GB/BIG5、GB_JP、简繁/GB），
// 严格排除文件体积（4 GB）、英语语言码（en-GB）以及英国发行地区码（.GB.BluRay.REMUX）。
func isSubtitleGBToken(s string, start, end int) bool {
	// 1. 排除体积单位：跳过空格后前一位为数字（如 "4 GB" / "12.5 GB"）
	ws := start - 1
	for ws >= 0 && s[ws] == ' ' {
		ws--
	}
	if ws >= 0 && s[ws] >= '0' && s[ws] <= '9' {
		return false
	}

	// 提取左右紧邻的 ASCII 词元（仅跨单个分隔符）
	var prevTok, nextTok string
	if start >= 2 && isGBSeparator(s[start-1]) && isASCIIAlphaNumFilter(s[start-2]) {
		pe := start - 1
		ps := pe - 1
		for ps > 0 && isASCIIAlphaNumFilter(s[ps-1]) {
			ps--
		}
		prevTok = s[ps:pe]
	}
	if end+1 < len(s) && isGBSeparator(s[end]) && isASCIIAlphaNumFilter(s[end+1]) {
		ns := end + 1
		ne := ns + 1
		for ne < len(s) && isASCIIAlphaNumFilter(s[ne]) {
			ne++
		}
		nextTok = s[ns:ne]
	}

	// 2. 排除英语地区码（en-GB / en_GB / en.GB / eng-GB）
	if equalsLowerASCII(prevTok, "en") || equalsLowerASCII(prevTok, "eng") {
		return false
	}

	// 3. 与常见字幕/双语编码紧邻搭配（如 GB/BIG5, GB_JP, CHS.GB, GB.ASS）
	if isSubtitleGBPairToken(prevTok) || isSubtitleGBPairToken(nextTok) {
		return true
	}

	// 4. 与中文字幕修饰字紧邻（如 简繁/GB, 简体GB, GB内嵌, GB字幕）
	pIdx := start
	if pIdx > 0 && isGBSeparator(s[pIdx-1]) {
		pIdx--
	}
	if pIdx >= 3 && isCNSubRuneBytes(s[pIdx-3], s[pIdx-2], s[pIdx-1]) {
		return true
	}
	nIdx := end
	if nIdx < len(s) && isGBSeparator(s[nIdx]) {
		nIdx++
	}
	if nIdx+2 < len(s) && isCNSubRuneBytes(s[nIdx], s[nIdx+1], s[nIdx+2]) {
		return true
	}

	// 5. 位于方括号/六角括号字幕标签内（如 [GB], 【GB】, [GB_MP4], [1080p GB]），排除括号内地区/介质上下文
	if isInsideSubtitleBrackets(s, start, end) {
		if isGBRegionOrMediaToken(prevTok) || isGBRegionOrMediaToken(nextTok) {
			return false
		}
		return true
	}
	return false
}

// 副标题否定与对比技术词短语剥离（零回溯原子正则，仅在 fast-path 命中否定/对比字时触发，
// 防止副标题中的 "非x265" / "非REMUX" / "不含BDRip" / "对比WEB-DL" 污染编码与片源位图）。
const (
	subTechWordToken = `(?:` +
		`UHD[\s._\-]*Blu-?Ray|Blu-?Ray|` +
		`UHDBD-?Rip|UHDBR-?Rip|BD-?Rip|BR-?Rip|` +
		`BD-?REMUX|UHD-?REMUX|REMUX|` +
		`WEB-?DL|WEB-?Rip|HDTV|DVDRip|DVD|` +
		`BDMV|Mini-?BD|BD-?(?:25|50|66|100)|ISO|` +
		`x[._\-]?265|x[._\-]?264|h[._\-]?265|h[._\-]?264|` +
		`HEVC|AVC|AV1|Hi10P?|Ma10p(?:_\d+p)?|mUHD|Encode|` +
		`HDR10P(?:lus)?|HDR[\s._\-]*Vivid|HDR10|HDR|HLG|SDR|` +
		`Dolby[\s._\-]*Vision|DoVi|DV` +
		`)\b`
	subTechNonWordToken = `HDR10\+|HDR\+|杜比[视視]界|蓝光原盘|藍光原盤|原盘|原盤`
	subTechTokenAlt     = `(?:` + subTechNonWordToken + `|` + subTechWordToken + `)`
)

var reSubNegOrCompareTech = regexp.MustCompile(
	`(?i)(?:` +
		`并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|无需|無需|无|無|非|` +
		`对比|對比|对照|對照|相比|比起|优于|優於|胜过|勝過|吊打|秒杀|秒殺|区别于|區別於|远胜|遠勝|强于|強於|` +
		`\bno\b|\bnot\b|\bnon(?:\b|[- ])|\bvs\.?\b` +
		`)[\s:：/._\-]{0,3}` + subTechTokenAlt +
		`(?:[\s/、,，&与和]{1,3}` + subTechTokenAlt + `)*`,
)

func joinTitleDesc(title, desc string) string {
	if desc == "" {
		return strings.TrimSpace(title)
	}
	if title == "" {
		return strings.TrimSpace(desc)
	}
	return strings.TrimSpace(title + " " + desc)
}

// hasSubtitleNoiseTrigger 零分配线性快筛副标题是否可能包含否定或对比前缀，
// 95%+ 常规中文副标题（如 "中英字幕" / "简繁特效字幕" / "杜比视界"）直接短路跳过正则。
func hasSubtitleNoiseTrigger(s string) bool {
	n := len(s)
	for i := 0; i < n; {
		b := s[i]
		if b >= 0x80 {
			if b >= 0xE0 && b <= 0xEF && i+2 < n {
				b1, b2 := s[i+1], s[i+2]
				switch b {
				case 0xE4:
					// 不(E4B88D) / 並(E4B8A6) / 优(E4BC98)
					if (b1 == 0xB8 && (b2 == 0x8D || b2 == 0xA6)) || (b1 == 0xBC && b2 == 0x98) {
						return true
					}
				case 0xE5:
					// 優(E584AA) / 胜繁勝(E58B9D) / 区(E58CBA) / 區(E58D80) / 吊(E5908A) / 对(E5AFB9) / 對(E5B08D) / 并(E5B9B6) / 强(E5BCBA) / 強(E5BCB7)
					if (b1 == 0x84 && b2 == 0xAA) || (b1 == 0x8B && b2 == 0x9D) ||
						(b1 == 0x8C && b2 == 0xBA) || (b1 == 0x8D && b2 == 0x80) ||
						(b1 == 0x90 && b2 == 0x8A) || (b1 == 0xAF && b2 == 0xB9) ||
						(b1 == 0xB0 && b2 == 0x8D) || (b1 == 0xB9 && b2 == 0xB6) ||
						(b1 == 0xBC && (b2 == 0xBA || b2 == 0xB7)) {
						return true
					}
				case 0xE6:
					// 无(E697A0) / 未(E69CAA) / 比(E6AF94，跳过 "杜比" E69D9C+E6AF94) / 没(E6B2A1) / 沒(E6B292)
					if (b1 == 0x97 && b2 == 0xA0) || (b1 == 0x9C && b2 == 0xAA) ||
						(b1 == 0xB2 && (b2 == 0xA1 || b2 == 0x92)) {
						return true
					}
					if b1 == 0xAF && b2 == 0x94 {
						if !(i >= 3 && s[i-3] == 0xE6 && s[i-2] == 0x9D && s[i-1] == 0x9C) {
							return true
						}
					}
				case 0xE7:
					// 無(E784A1) / 相(E79BB8) / 秒(E7A792)
					if (b1 == 0x84 && b2 == 0xA1) || (b1 == 0x9B && b2 == 0xB8) || (b1 == 0xA7 && b2 == 0x92) {
						return true
					}
				case 0xE8:
					// 胜(E8839C) / 远(E8BF9C)
					if (b1 == 0x83 && b2 == 0x9C) || (b1 == 0xBF && b2 == 0x9C) {
						return true
					}
				case 0xE9:
					// 遠(E981A0) / 非(E99D9E)
					if (b1 == 0x81 && b2 == 0xA0) || (b1 == 0x9D && b2 == 0x9E) {
						return true
					}
				}
				i += 3
				continue
			}
			if b >= 0xC2 && b <= 0xDF && i+1 < n {
				i += 2
			} else if b >= 0xF0 && b <= 0xF4 && i+3 < n {
				i += 4
			} else {
				i++
			}
			continue
		}
		if isASCIIAlphaNumFilter(b) {
			start := i
			i++
			for i < n && isASCIIAlphaNumFilter(s[i]) {
				i++
			}
			tok := s[start:i]
			switch len(tok) {
			case 2:
				if equalsLowerASCII(tok, "no") || equalsLowerASCII(tok, "vs") {
					return true
				}
			case 3:
				if equalsLowerASCII(tok, "not") || equalsLowerASCII(tok, "non") {
					return true
				}
			}
			continue
		}
		i++
	}
	return false
}

// sanitizeSubtitleForFeatureScan 剥离副标题中明确的否定与对比技术词片段（如 "非x265" / "非REMUX" / "对比WEB-DL"），
// 保留全部中文正向特征（如 "中英字幕" / "简繁特效" / "国粤双语" / "杜比视界"）。
func sanitizeSubtitleForFeatureScan(desc string) string {
	if desc == "" || !hasSubtitleNoiseTrigger(desc) {
		return desc
	}
	return reSubNegOrCompareTech.ReplaceAllString(desc, " ")
}
