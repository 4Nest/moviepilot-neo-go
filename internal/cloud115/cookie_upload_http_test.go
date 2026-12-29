package cloud115

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newCookieUploadTestClient(t *testing.T, base string, priority ChannelPriority) *Client {
	t.Helper()
	cli := NewClient(Config{
		StorageSlug:     "u115",
		WebAPIBaseURL:   base,
		OpenAPIBaseURL:  base,
		APIQPS:          100,
		DownURLQPS:      100,
		ChannelPriority: priority,
		OpenAPI: OpenAPICredential{
			AccessToken: "test-token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		Cookies: []CookieCredential{
			{ID: "ck-tv", App: AppTV, Cookie: "UID=1001_I1_1700; CID=cid1; SEID=seid1"},
		},
	})
	t.Cleanup(cli.Close)
	return cli
}

func TestCookieWritePathsUseCookieOnly(t *testing.T) {
	var openCalls atomic.Int32
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/open/") {
			openCalls.Add(1)
			http.Error(w, "must not call openapi", http.StatusBadRequest)
			return
		}
		_ = r.ParseForm()
		mu.Lock()
		seen = append(seen, r.URL.Path+"?"+r.PostForm.Encode())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":true}`))
	}))
	defer srv.Close()

	cli := newCookieUploadTestClient(t, srv.URL, PriorityCookieOnly)
	ctx := context.Background()
	if err := cli.Rename(ctx, "f_1", "renamed.mkv"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if got, err := cli.MoveWithResult(ctx, []string{"f_1", "f_2"}, "dir_200"); err != nil || len(got) != 2 {
		t.Fatalf("MoveWithResult: got=%v err=%v", got, err)
	}
	if err := cli.CloudRenameAndMove(ctx, FileItem{FileID: "f_1", Name: "a.mkv"}, nil, "b.mkv", "dir_200"); err != nil {
		t.Fatalf("CloudRenameAndMove: %v", err)
	}
	if err := cli.Delete(ctx, FileItem{FileID: "f_1", Path: "/Movies/demo.mkv"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got, err := cli.DeleteIDsWithResult(ctx, []string{"f_1", "f_2"}); err != nil || len(got) != 2 {
		t.Fatalf("DeleteIDsWithResult: got=%v err=%v", got, err)
	}
	if openCalls.Load() != 0 {
		t.Fatalf("cookie_only write path called OpenAPI %d times", openCalls.Load())
	}
	joined := strings.Join(seen, "\n")
	for _, want := range []string{
		"/files/batch_rename?files_new_name%5Bf_1%5D=renamed.mkv",
		"/files/move?fid%5B0%5D=f_1&fid%5B1%5D=f_2&pid=dir_200",
		"/rb/delete?fid%5B0%5D=f_1&ignore_warn=1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected cookie write call %q in:\n%s", want, joined)
		}
	}
}

func lz4LiteralBlockForTest(payload []byte) []byte {
	n := len(payload)
	out := make([]byte, 0, len(payload)+8)
	if n < 15 {
		out = append(out, byte(n<<4))
	} else {
		out = append(out, 0xF0)
		left := n - 15
		for left >= 255 {
			out = append(out, 255)
			left -= 255
		}
		out = append(out, byte(left))
	}
	return append(out, payload...)
}

func encryptedUploadJSONForTest(t *testing.T, v any) []byte {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	block := lz4LiteralBlockForTest(payload)
	if len(block) > 0xFFFF {
		t.Fatal("test payload too large")
	}
	framed := make([]byte, 2+len(block))
	binary.LittleEndian.PutUint16(framed, uint16(len(block)))
	copy(framed[2:], block)
	return cloudUploadAESEncrypt(framed)
}

func TestNegotiateCookieUploadStatus7(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var plaintexts []string
	var kecs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/uploadinfo":
			_, _ = w.Write([]byte(`{"state":true,"user_id":"80009434","userkey":"test-userkey"}`))
		case "/4.0/initupload.php":
			body, _ := io.ReadAll(r.Body)
			dec, derr := cloudUploadAESDecrypt(body)
			if derr != nil {
				t.Errorf("decrypt request: %v", derr)
				return
			}
			mu.Lock()
			plaintexts = append(plaintexts, string(dec))
			kecs = append(kecs, r.URL.Query().Get("k_ec"))
			mu.Unlock()
			n := calls.Add(1)
			var resp map[string]any
			if n == 1 {
				resp = map[string]any{"status": 7, "statuscode": 0, "sign_key": "sk1", "sign_check": "0-3"}
			} else {
				resp = map[string]any{"status": 2, "statuscode": 0, "file_id": "f_9", "pick_code": "pc9", "bucket": "bkt", "object": "obj"}
			}
			_, _ = w.Write(encryptedUploadJSONForTest(t, resp))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	local := dir + "/sample.mkv"
	if err := os.WriteFile(local, []byte("abcd"), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := newCookieUploadTestClient(t, srv.URL, PriorityCookieOnly)
	d, err := cli.negotiateUploadSession(context.Background(), local, "sample.mkv", 4, "U_1_dir_100", strings.Repeat("a", 40), strings.Repeat("b", 40))
	if err != nil {
		t.Fatalf("negotiateUploadSession status7: %v", err)
	}
	if d.Status != 2 || d.PickCode != "pc9" || !d.CookieUpload {
		t.Fatalf("unexpected init data: %+v", d)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 initupload calls, got %d", calls.Load())
	}
	mu.Lock()
	first, second := plaintexts[0], plaintexts[1]
	k1 := kecs[0]
	mu.Unlock()
	if strings.Contains(first, "sign_val=") {
		t.Fatalf("first body unexpectedly signed: %q", first)
	}
	sum := sha1.Sum([]byte("abcd"))
	wantSign := strings.ToUpper(hex.EncodeToString(sum[:]))
	if !strings.Contains(second, "sign_key=sk1") || !strings.Contains(second, "sign_val="+wantSign) {
		t.Fatalf("second body missing sign_key/sign_val: %q (want %s)", second, wantSign)
	}
	if k1 == "" {
		t.Fatal("k_ec query missing on first call")
	}
}

func TestCookieUploadUserInfoErrorClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		want error
	}{
		{"expired990001", "990001", ErrCookieAuthExpired},
		{"ratelimit429", "429", ErrCloudGuardTripped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"state":false,"errno":` + tc.code + `,"error":"test"}`))
			}))
			defer srv.Close()
			cli := newCookieUploadTestClient(t, srv.URL, PriorityCookieOnly)
			ck, ok := cli.pickCookieHealthy()
			if !ok {
				t.Fatal("no healthy cookie")
			}
			_, _, err := cli.cookieUploadUserInfo(context.Background(), ck)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v got %v", tc.want, err)
			}
		})
	}
}
