package cloud115

import (
	"bytes"
	"testing"
)

func TestCloudUploadAESRoundTrip(t *testing.T) {
	plain := []byte(`{"request":"upload","status":1,"bucket":"fhnfile"}`)
	ct := cloudUploadAESEncrypt(plain)
	// 115 的 4.0 响应密文末尾可能带非 16 字节倍数的尾巴，解密按块截断。
	ct = append(ct, bytes.Repeat([]byte{0xAA}, 12)...)
	got, err := cloudUploadAESDecrypt(ct)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("roundtrip mismatch: %q", got)
	}
}

func TestCloudUploadLZ4BlockLiteralAndOverlap(t *testing.T) {
	// token 0x32: literal=3 ("abc"), matchLen=2+4=6, offset=3 -> abcabcabc
	block := []byte{0x32, 'a', 'b', 'c', 0x03, 0x00}
	got, err := cloudUploadLZ4BlockDecompress(block)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if string(got) != "abcabcabc" {
		t.Fatalf("got %q", got)
	}
}

func TestCloudUploadDecryptResponsePlainJSON(t *testing.T) {
	raw := []byte(` {"status":2} `)
	got, err := cloudUploadDecryptResponse(raw)
	if err != nil || string(got) != `{"status":2}` {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestCloudUploadEncodeTokenStable(t *testing.T) {
	if got := cloudUploadEncodeToken(1700000000); got != "HQMOgKF43O7OzaN33hKNAHMAAAAA8VNljtndz1WuYe1G6hIaHPyBAAEAAACWHoRq" {
		t.Fatalf("encodeToken mismatch: %s", got)
	}
}

func TestCloudUploadAESDecryptFullBlockPadding(t *testing.T) {
	plain := bytes.Repeat([]byte("A"), 16) // PKCS7 会补 16 字节整块，n == BlockSize
	ct := cloudUploadAESEncrypt(plain)
	got, err := cloudUploadAESDecrypt(ct)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("full-block padding not trimmed: len=%d", len(got))
	}
}
