package cloud115

import (
	"encoding/binary"
	"reflect"
	"testing"
	"unicode/utf16"
)

func TestParseExportDirTreePaths(t *testing.T) {
	text := "|——根目录\n|——动漫原创\n|  |——A.mkv\n|  |——Sub\n|  |  |——B.mkv\n"
	want := []string{"动漫原创", "动漫原创/A.mkv", "动漫原创/Sub", "动漫原创/Sub/B.mkv"}
	if got := parseExportDirTreePaths(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseExportDirTreePaths=%q want=%q", got, want)
	}
}

func TestDecodeExportDirUTF16LittleEndianWithBOM(t *testing.T) {
	units := utf16.Encode([]rune("|——根目录\r\n|——动漫原创\r\n"))
	raw := []byte{0xFF, 0xFE}
	for _, u := range units {
		var b [2]byte
		binary.LittleEndian.PutUint16(b[:], u)
		raw = append(raw, b[0], b[1])
	}
	if got := decodeExportDirUTF16(raw); got != "|——根目录\r\n|——动漫原创\r\n" {
		t.Fatalf("decodeExportDirUTF16=%q", got)
	}
}
