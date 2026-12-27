package pluginsdk_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestSiteFetchResponse_RawBody(t *testing.T) {
	t.Run("text encoding returns Body bytes", func(t *testing.T) {
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode:   200,
			Body:         "<html>签到成功</html>",
			BodyEncoding: pluginsdk.SiteFetchBodyEncodingText,
		}
		got, err := resp.RawBody()
		if err != nil {
			t.Fatalf("RawBody failed: %v", err)
		}
		if string(got) != resp.Body {
			t.Fatalf("got %q, want %q", string(got), resp.Body)
		}
	})

	t.Run("legacy response without BodyEncoding returns Body bytes", func(t *testing.T) {
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode: 200,
			Body:       "legacy plain body",
		}
		got, err := resp.RawBody()
		if err != nil {
			t.Fatalf("RawBody failed: %v", err)
		}
		if string(got) != "legacy plain body" {
			t.Fatalf("got %q, want %q", string(got), "legacy plain body")
		}
	})

	t.Run("base64 encoding decodes arbitrary binary bytes losslessly", func(t *testing.T) {
		raw := []byte{0x64, 0x38, 0x3a, 0x00, 0x80, 0xc3, 0x28, 0xfe, 0xff}
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode:   200,
			ContentType:  "application/x-bittorrent",
			BodyBase64:   base64.StdEncoding.EncodeToString(raw),
			BodyEncoding: pluginsdk.SiteFetchBodyEncodingBase64,
		}
		got, err := resp.RawBody()
		if err != nil {
			t.Fatalf("RawBody failed: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("decoded bytes mismatch: got=%x want=%x", got, raw)
		}
	})

	t.Run("base64 field populated without BodyEncoding still decodes", func(t *testing.T) {
		raw := []byte{0x01, 0x02, 0xff}
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode: 200,
			BodyBase64: base64.StdEncoding.EncodeToString(raw),
		}
		got, err := resp.RawBody()
		if err != nil {
			t.Fatalf("RawBody failed: %v", err)
		}
		if !bytes.Equal(got, raw) {
			t.Fatalf("decoded bytes mismatch: got=%x want=%x", got, raw)
		}
	})

	t.Run("empty base64 body returns empty slice", func(t *testing.T) {
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode:   200,
			BodyEncoding: pluginsdk.SiteFetchBodyEncodingBase64,
		}
		got, err := resp.RawBody()
		if err != nil {
			t.Fatalf("RawBody failed: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected empty bytes, got %x", got)
		}
	})

	t.Run("invalid base64 returns error", func(t *testing.T) {
		resp := &pluginsdk.SiteFetchResponse{
			StatusCode:   200,
			BodyBase64:   "!!!not-valid-base64!!!",
			BodyEncoding: pluginsdk.SiteFetchBodyEncodingBase64,
		}
		if _, err := resp.RawBody(); err == nil {
			t.Fatalf("expected base64 decode error, got nil")
		}
	})

	t.Run("nil receiver returns nil without panic", func(t *testing.T) {
		var resp *pluginsdk.SiteFetchResponse
		got, err := resp.RawBody()
		if err != nil || got != nil {
			t.Fatalf("expected (nil, nil), got (%v, %v)", got, err)
		}
	})
}

func TestSiteFetchResponse_JSONRoundTrip(t *testing.T) {
	raw := []byte("d4:info6:pieces20:\xff\xfe\x80\x00\x9a\xc3\x28\xa0\xa1\xe2\x28\xa1\xf0\x28\x8c\xbc\x11\x22\x33\x44e")
	orig := pluginsdk.SiteFetchResponse{
		StatusCode:   200,
		FinalURL:     "https://tracker.example.test/download.php",
		ContentType:  "application/x-bittorrent",
		BodyBase64:   base64.StdEncoding.EncodeToString(raw),
		BodyEncoding: pluginsdk.SiteFetchBodyEncodingBase64,
	}
	encoded, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var decoded pluginsdk.SiteFetchResponse
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if decoded.Body != "" || decoded.BodyEncoding != pluginsdk.SiteFetchBodyEncodingBase64 {
		t.Fatalf("unexpected decoded response: %+v", decoded)
	}
	got, err := decoded.RawBody()
	if err != nil {
		t.Fatalf("RawBody failed: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("round-trip binary mismatch: got=%x want=%x", got, raw)
	}
}
