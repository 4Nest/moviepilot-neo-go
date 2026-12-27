package domain

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
)

const maxBencodeDepth = 64

type bencodeDecoder struct {
	data         []byte
	pos          int
	depth        int
	hasRawInfo   bool
	rawInfoStart int
	rawInfoEnd   int
}

func (d *bencodeDecoder) parseValue() (any, int, int, error) {
	if d.pos >= len(d.data) {
		return nil, 0, 0, errors.New("bencode: unexpected EOF")
	}
	start := d.pos
	b := d.data[d.pos]
	switch {
	case b == 'i':
		d.pos++
		endIdx := bytes.IndexByte(d.data[d.pos:], 'e')
		if endIdx < 0 {
			return nil, 0, 0, errors.New("bencode: unterminated integer")
		}
		numRaw := string(d.data[d.pos : d.pos+endIdx])
		if numRaw == "" || numRaw == "-0" || (len(numRaw) > 1 && numRaw[0] == '0') || (len(numRaw) > 2 && numRaw[0] == '-' && numRaw[1] == '0') {
			return nil, 0, 0, fmt.Errorf("bencode: invalid integer %q", numRaw)
		}
		n, err := strconv.ParseInt(numRaw, 10, 64)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("bencode: invalid integer %q: %w", numRaw, err)
		}
		d.pos += endIdx + 1
		return n, start, d.pos, nil

	case b >= '0' && b <= '9':
		s, err := d.parseByteString()
		if err != nil {
			return nil, 0, 0, err
		}
		return s, start, d.pos, nil

	case b == 'l':
		if d.depth >= maxBencodeDepth {
			return nil, 0, 0, fmt.Errorf("bencode: max nesting depth %d exceeded", maxBencodeDepth)
		}
		d.pos++
		d.depth++
		list := make([]any, 0)
		for {
			if d.pos >= len(d.data) {
				return nil, 0, 0, errors.New("bencode: unterminated list")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				d.depth--
				return list, start, d.pos, nil
			}
			item, _, _, err := d.parseValue()
			if err != nil {
				return nil, 0, 0, err
			}
			list = append(list, item)
		}

	case b == 'd':
		if d.depth >= maxBencodeDepth {
			return nil, 0, 0, fmt.Errorf("bencode: max nesting depth %d exceeded", maxBencodeDepth)
		}
		currentDepth := d.depth
		d.pos++
		d.depth++
		dict := make(map[string]any)
		for {
			if d.pos >= len(d.data) {
				return nil, 0, 0, errors.New("bencode: unterminated dict")
			}
			if d.data[d.pos] == 'e' {
				d.pos++
				d.depth--
				return dict, start, d.pos, nil
			}
			if d.data[d.pos] < '0' || d.data[d.pos] > '9' {
				return nil, 0, 0, fmt.Errorf("bencode: dict key must be byte string at offset %d", d.pos)
			}
			key, err := d.parseByteString()
			if err != nil {
				return nil, 0, 0, err
			}
			if _, exists := dict[key]; exists {
				return nil, 0, 0, fmt.Errorf("bencode: duplicate dict key %q", key)
			}
			val, valStart, valEnd, err := d.parseValue()
			if err != nil {
				return nil, 0, 0, err
			}
			dict[key] = val
			if currentDepth == 0 && key == "info" {
				if _, ok := val.(map[string]any); ok {
					d.hasRawInfo = true
					d.rawInfoStart = valStart
					d.rawInfoEnd = valEnd
				}
			}
		}

	default:
		return nil, 0, 0, fmt.Errorf("bencode: invalid token %q at offset %d", b, d.pos)
	}
}

func (d *bencodeDecoder) parseByteString() (string, error) {
	colonIdx := bytes.IndexByte(d.data[d.pos:], ':')
	if colonIdx <= 0 {
		return "", fmt.Errorf("bencode: invalid string length at offset %d", d.pos)
	}
	lenRaw := string(d.data[d.pos : d.pos+colonIdx])
	if len(lenRaw) > 1 && lenRaw[0] == '0' {
		return "", fmt.Errorf("bencode: leading zero in string length %q", lenRaw)
	}
	strLen, err := strconv.Atoi(lenRaw)
	if err != nil || strLen < 0 {
		return "", fmt.Errorf("bencode: invalid string length %q", lenRaw)
	}
	d.pos += colonIdx + 1
	if strLen < 0 || strLen > len(d.data)-d.pos {
		return "", errors.New("bencode: string exceeds input buffer")
	}
	val := string(d.data[d.pos : d.pos+strLen])
	d.pos += strLen
	return val, nil
}

// BencodeDecode 解码 Bencode 字节流（byte string 统一表示为 Go string，int 表示为 int64）。
func BencodeDecode(data []byte) (any, error) {
	if len(data) == 0 {
		return nil, errors.New("bencode: empty input")
	}
	dec := &bencodeDecoder{data: data}
	val, _, _, err := dec.parseValue()
	if err != nil {
		return nil, err
	}
	if dec.pos != len(data) {
		return nil, fmt.Errorf("bencode: trailing %d bytes after root value", len(data)-dec.pos)
	}
	return val, nil
}

// ExtractRawTorrentInfoAndDict 严格解析 .torrent 字节流并提取顶层 "info" 字典的原始字节切片与解码后的字典对象。
func ExtractRawTorrentInfoAndDict(torrentBytes []byte) ([]byte, map[string]any, error) {
	if len(torrentBytes) == 0 {
		return nil, nil, errors.New("empty torrent content")
	}
	dec := &bencodeDecoder{data: torrentBytes}
	val, _, _, err := dec.parseValue()
	if err != nil {
		return nil, nil, err
	}
	if dec.pos != len(torrentBytes) {
		return nil, nil, errors.New("trailing garbage after torrent root dictionary")
	}
	root, ok := val.(map[string]any)
	if !ok || !dec.hasRawInfo {
		return nil, nil, errors.New("torrent missing valid info dictionary")
	}
	infoDict, ok := root["info"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("torrent missing valid info dictionary")
	}
	out := make([]byte, dec.rawInfoEnd-dec.rawInfoStart)
	copy(out, torrentBytes[dec.rawInfoStart:dec.rawInfoEnd])
	return out, infoDict, nil
}

// ValidateTorrentBencode 严格校验给定字节是否为合法 BitTorrent .torrent Bencode 字典（含有效顶层 info 字典且无尾部垃圾）。
func ValidateTorrentBencode(torrentBytes []byte) error {
	_, _, err := ExtractRawTorrentInfoAndDict(torrentBytes)
	return err
}
