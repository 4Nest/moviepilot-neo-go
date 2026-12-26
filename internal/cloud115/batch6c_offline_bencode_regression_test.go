package cloud115

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestBatch6C_H10R24_01_BencodeLengthOverflowNoPanic(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{
			name:    "root key maxint64 overflow",
			payload: []byte(fmt.Sprintf("d%d:ae", math.MaxInt64)),
		},
		{
			name:    "info value maxint64 overflow",
			payload: []byte(fmt.Sprintf("d4:info%d:abcdef", math.MaxInt64)),
		},
		{
			name:    "plus sign length prefix",
			payload: []byte("d+4:infod4:name4:teste"),
		},
		{
			name:    "leading zero length prefix",
			payload: []byte("d04:infod4:name4:testee"),
		},
		{
			name:    "invalid integer syntax",
			payload: []byte("d4:infod6:lengthi01e4:name4:testee"),
		},
		{
			name:    "unterminated root dict",
			payload: []byte("d4:infod4:name4:teste"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("ParseTorrentBytes panicked on %s: %v", tc.name, r)
				}
			}()
			got, err := ParseTorrentBytes(tc.payload)
			if err == nil {
				t.Fatalf("expected error for malformed bencode %s, got %+v", tc.name, got)
			}
		})
	}
}

func TestBatch6C_H10R24_03_RejectsNonDictInfoAndTrailingBytes(t *testing.T) {
	invalidPayloads := []struct {
		name string
		raw  string
	}{
		{name: "info is integer", raw: "d4:infoi1ee"},
		{name: "info is string", raw: "d4:info3:abce"},
		{name: "info is list", raw: "d4:infol3:abcee"},
		{name: "trailing garbage after root", raw: "d4:infod4:name4:testeeEXTRA"},
		{name: "missing info key", raw: "d8:announce10:http://a.be"},
	}

	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTorrentBytes([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected rejection for %s (%q), got %+v", tc.name, tc.raw, got)
			}
		})
	}

	validInfo := []byte("d6:lengthi1024e4:name8:demo.mkve")
	validTor := append(append([]byte("d4:info"), validInfo...), 'e')
	parsed, err := ParseTorrentBytes(validTor)
	if err != nil {
		t.Fatalf("expected valid torrent to parse, got err=%v", err)
	}
	wantSum := sha1.Sum(validInfo)
	if parsed.InfoHash != hex.EncodeToString(wantSum[:]) || parsed.Name != "demo.mkv" {
		t.Fatalf("unexpected parsed torrent: %+v", parsed)
	}
}

func TestBatch6C_H10R24_04_ParseOfflineURLAnchorsXTParam(t *testing.T) {
	hDecoy := strings.Repeat("1", 40)
	hReal := strings.Repeat("a", 40)

	validCases := []struct {
		name     string
		raw      string
		wantHash string
		wantName string
	}{
		{
			name:     "decoy in unknown param before real xt",
			raw:      "magnet:?foo=xt=urn:btih:" + hDecoy + "&xt=urn:btih:" + hReal + "&dn=RealShow",
			wantHash: hReal,
			wantName: "RealShow",
		},
		{
			name:     "decoy in dn param before real xt",
			raw:      "magnet:?dn=xt=urn:btih:" + hDecoy + "&xt=urn:btih:" + strings.ToUpper(hReal),
			wantHash: hReal,
			wantName: "xt=urn:btih:" + hDecoy,
		},
		{
			name:     "real xt with decoy in fragment",
			raw:      "magnet:?xt=urn:btih:" + hReal + "#xt=urn:btih:" + hDecoy,
			wantHash: hReal,
		},
		{
			name:     "case-insensitive XT param with base32 hash",
			raw:      "magnet:?foo=xt=urn:btih:" + hDecoy + "&XT=urn:btih:MFRGGZDFMZTWQ2LKNNWG23TPOBYXE43U&dn=Base32",
			wantHash: "6162636465666768696a6b6c6d6e6f7071727374",
			wantName: "Base32",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseOfflineURL(tc.raw)
			if err != nil {
				t.Fatalf("ParseOfflineURL(%q) unexpected error: %v", tc.raw, err)
			}
			if got.InfoHash != tc.wantHash {
				t.Fatalf("ParseOfflineURL(%q) InfoHash=%s, want %s", tc.raw, got.InfoHash, tc.wantHash)
			}
			if tc.wantName != "" && got.Name != tc.wantName {
				t.Fatalf("ParseOfflineURL(%q) Name=%q, want %q", tc.raw, got.Name, tc.wantName)
			}
		})
	}

	invalidCases := []string{
		"magnet:?foo=xt=urn:btih:" + hDecoy,
		"magnet:?dn=xt=urn:btih:" + hDecoy,
		"magnet:?xt=urn:btih:" + strings.Repeat("z", 40),
		"magnet:?xt=urn:btih:short",
		"magnet:?xt=urn:btmh:1220" + strings.Repeat("2", 64),
	}
	for _, raw := range invalidCases {
		if got, err := ParseOfflineURL(raw); err == nil {
			t.Fatalf("expected error for invalid/decoy-only magnet %q, got %+v", raw, got)
		}
	}
}

func TestBatch6C_H10R24_05_RejectsDuplicateInfoKeyAcrossParsers(t *testing.T) {
	info1, err := downloader.BencodeEncode(map[string]any{
		"name":   "FirstTitle",
		"length": int64(100),
	})
	if err != nil {
		t.Fatal(err)
	}
	info2, err := downloader.BencodeEncode(map[string]any{
		"name":   "SecondTitle",
		"length": int64(200),
	})
	if err != nil {
		t.Fatal(err)
	}

	var dupInfoTor bytes.Buffer
	dupInfoTor.WriteString("d4:info")
	dupInfoTor.Write(info1)
	dupInfoTor.WriteString("4:info")
	dupInfoTor.Write(info2)
	dupInfoTor.WriteByte('e')

	if got, err := ParseTorrentBytes(dupInfoTor.Bytes()); err == nil {
		t.Fatalf("cloud115.ParseTorrentBytes should reject duplicate top-level info key, got %+v", got)
	}
	if got, err := downloader.ComputeTorrentInfoHash(dupInfoTor.Bytes()); err == nil {
		t.Fatalf("downloader.ComputeTorrentInfoHash should reject duplicate top-level info key, got %q", got)
	}
	if got, err := downloader.ExtractRawInfoBytes(dupInfoTor.Bytes()); err == nil {
		t.Fatalf("downloader.ExtractRawInfoBytes should reject duplicate top-level info key, got %x", got)
	}

	// 嵌套 info 字典中的重复键也必须同时被两边拒绝
	nestedDup := []byte("d4:infod4:name3:foo4:name3:baree")
	if got, err := ParseTorrentBytes(nestedDup); err == nil {
		t.Fatalf("cloud115.ParseTorrentBytes should reject duplicate nested key, got %+v", got)
	}
	if got, err := downloader.ComputeTorrentInfoHash(nestedDup); err == nil {
		t.Fatalf("downloader.ComputeTorrentInfoHash should reject duplicate nested key, got %q", got)
	}
}
