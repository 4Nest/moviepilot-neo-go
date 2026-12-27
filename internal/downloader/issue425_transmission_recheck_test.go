package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

var _ TorrentRechecker = (*TransmissionClient)(nil)

func TestIssue425_TransmissionRecheckTorrents(t *testing.T) {
	ctx := context.Background()
	const (
		hashA = "0123456789abcdef0123456789abcdef01234567"
		hashB = "fedcba9876543210fedcba9876543210fedcba98"
	)

	type recordedRPC struct {
		Method    string
		Arguments map[string]any
	}

	var (
		mu       sync.Mutex
		calls    []recordedRPC
		respCode int
		respBody string
	)
	respCode = http.StatusOK
	respBody = `{"result":"success","arguments":{}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Method    string         `json:"method"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(body, &req)

		mu.Lock()
		calls = append(calls, recordedRPC{Method: req.Method, Arguments: req.Arguments})
		code := respCode
		out := respBody
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(out))
	}))
	defer srv.Close()

	mgr := NewMultiManager(srv.Client())
	mgr.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := mgr.Register(InstanceConfig{
		Name:    "tr-recheck",
		Type:    TypeTransmission,
		BaseURL: srv.URL,
	}); err != nil {
		t.Fatalf("register transmission failed: %v", err)
	}
	wrappedDrv, err := mgr.Get("tr-recheck")
	if err != nil {
		t.Fatalf("get transmission driver failed: %v", err)
	}
	rawClient, err := NewTransmissionClient(InstanceConfig{
		Name:    "tr-raw",
		Type:    TypeTransmission,
		BaseURL: srv.URL,
	}, srv.Client())
	if err != nil {
		t.Fatalf("NewTransmissionClient failed: %v", err)
	}

	t.Run("empty_and_blank_hashes_short_circuit", func(t *testing.T) {
		mu.Lock()
		calls = nil
		mu.Unlock()

		for _, input := range [][]string{nil, {}, {"", "   "}} {
			if err := rawClient.RecheckTorrents(ctx, input); err != nil {
				t.Fatalf("rawClient.RecheckTorrents(%v) unexpected error: %v", input, err)
			}
			if err := RecheckTorrents(ctx, wrappedDrv, input); err != nil {
				t.Fatalf("RecheckTorrents(%v) unexpected error: %v", input, err)
			}
		}

		mu.Lock()
		gotCalls := len(calls)
		mu.Unlock()
		if gotCalls != 0 {
			t.Fatalf("expected 0 RPC calls for empty inputs, got %d", gotCalls)
		}
	})

	t.Run("sends_torrent_verify_payload_with_normalized_ids", func(t *testing.T) {
		mu.Lock()
		calls = nil
		respCode = http.StatusOK
		respBody = `{"result":"success","arguments":{}}`
		mu.Unlock()

		if err := RecheckTorrents(ctx, wrappedDrv, []string{
			"  " + strings.ToUpper(hashA) + " ",
			hashA,
			strings.ToUpper(hashB),
		}); err != nil {
			t.Fatalf("RecheckTorrents failed: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 1 {
			t.Fatalf("expected 1 RPC call, got %d", len(calls))
		}
		if calls[0].Method != "torrent-verify" {
			t.Fatalf("expected method torrent-verify, got %q", calls[0].Method)
		}
		rawIDs, ok := calls[0].Arguments["ids"].([]any)
		if !ok {
			t.Fatalf("expected ids slice in arguments, got %#v", calls[0].Arguments)
		}
		gotIDs := make([]string, 0, len(rawIDs))
		for _, item := range rawIDs {
			s, _ := item.(string)
			gotIDs = append(gotIDs, s)
		}
		wantIDs := []string{hashA, hashB}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("expected ids=%v, got %v", wantIDs, gotIDs)
		}
	})

	t.Run("propagates_rpc_and_http_errors", func(t *testing.T) {
		mu.Lock()
		respCode = http.StatusOK
		respBody = `{"result":"no such torrent","arguments":{}}`
		mu.Unlock()

		err := RecheckTorrents(ctx, wrappedDrv, []string{hashA})
		if err == nil {
			t.Fatal("expected RPC failure error, got nil")
		}
		if errors.Is(err, ErrActionUnsupported) {
			t.Fatalf("RPC error must not be classified as ErrActionUnsupported: %v", err)
		}
		var de *DriverError
		if !errors.As(err, &de) || !strings.Contains(de.Message, "no such torrent") {
			t.Fatalf("expected DriverError containing RPC failure message, got %v", err)
		}

		mu.Lock()
		respCode = http.StatusInternalServerError
		respBody = `internal error`
		mu.Unlock()

		err = rawClient.RecheckTorrents(ctx, []string{hashA})
		if err == nil {
			t.Fatal("expected HTTP 500 error, got nil")
		}
		if !errors.As(err, &de) || de.StatusCode != http.StatusInternalServerError {
			t.Fatalf("expected DriverError with HTTP 500, got %v", err)
		}
	})
}
