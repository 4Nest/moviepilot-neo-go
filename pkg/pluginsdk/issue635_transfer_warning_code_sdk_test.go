package pluginsdk

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIssue635_TransferWarningCodeConstantsAndJSON(t *testing.T) {
	if HostFeatureDownloaderTransferWarningCode != "downloader.transfer.warning_code.v1" {
		t.Fatalf("HostFeatureDownloaderTransferWarningCode = %q, want %q", HostFeatureDownloaderTransferWarningCode, "downloader.transfer.warning_code.v1")
	}

	initReq := InitRequest{HostFeatures: []string{HostFeatureDownloaderTransferWarningCode}}
	if !initReq.HasHostFeature(HostFeatureDownloaderTransferWarningCode) {
		t.Fatal("InitRequest.HasHostFeature should match downloader.transfer.warning_code.v1")
	}
	caps := HostCapabilitiesResponse{Features: []string{HostFeatureDownloaderTransferWarningCode}}
	if !caps.HasFeature(HostFeatureDownloaderTransferWarningCode) {
		t.Fatal("HostCapabilitiesResponse.HasFeature should match downloader.transfer.warning_code.v1")
	}

	wantCodes := map[string]string{
		"selection_guard_failed":        TransferWarningSelectionGuardFailed,
		"already_exists_selection_kept": TransferWarningAlreadyExistsSelectionKept,
		"start_failed":                  TransferWarningStartFailed,
		"recheck_failed":                TransferWarningRecheckFailed,
	}
	for want, got := range wantCodes {
		if got != want {
			t.Fatalf("warning code constant mismatch: got %q, want %q", got, want)
		}
	}

	// 空值时 warning_code 必须通过 omitempty 省略
	okResp := TransferTorrentResponse{
		Success:          true,
		SourceDownloader: "qb",
		TargetDownloader: "tr",
		Hash:             "1111111111111111111111111111111111111101",
		Message:          "ok",
	}
	rawOK, err := json.Marshal(okResp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawOK), "warning_code") {
		t.Fatalf("empty warning_code must be omitted from JSON, got %s", string(rawOK))
	}
	if strings.Contains(string(rawOK), "selection_guard_failed") {
		t.Fatalf("unexpected warning_code or redundant boolean field in OK JSON: %s", string(rawOK))
	}

	// 非空时正确序列化并反序列化 warning_code
	for _, code := range []string{
		TransferWarningSelectionGuardFailed,
		TransferWarningAlreadyExistsSelectionKept,
		TransferWarningStartFailed,
		TransferWarningRecheckFailed,
	} {
		warnResp := TransferTorrentResponse{
			Success:          true,
			SourceDownloader: "qb",
			TargetDownloader: "tr",
			Hash:             "1111111111111111111111111111111111111102",
			WarningCode:      code,
			Message:          "partial warning",
		}
		raw, err := json.Marshal(warnResp)
		if err != nil {
			t.Fatalf("marshal(%s) failed: %v", code, err)
		}
		wantField := `"warning_code":"` + code + `"`
		if !strings.Contains(string(raw), wantField) {
			t.Fatalf("expected JSON to contain %s, got %s", wantField, string(raw))
		}
		var decoded TransferTorrentResponse
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal(%s) failed: %v", code, err)
		}
		if decoded.WarningCode != code || !decoded.Success || decoded.Hash != warnResp.Hash {
			t.Fatalf("decoded mismatch for %s: %+v", code, decoded)
		}
	}
}
