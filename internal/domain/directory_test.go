package domain

import "testing"

func TestMonitorTypeSemantics(t *testing.T) {
	// 核查既有前端(settingsTypes.ts)与后端(routes_transfer_download.go)：
	// 有效模式仅 ''(不整理) / downloader / monitor / manual / all，不存在将 "none" 视为允许手动整理的逻辑；
	// "none" 与 "disabled" / "off" 统一作为显式关闭/禁用语义处理。
	cases := []struct {
		raw            string
		forTransfer    bool
		forDownloader  bool
		forMonitorScan bool
		forManual      bool
	}{
		{raw: "", forTransfer: true, forDownloader: true, forMonitorScan: false, forManual: false},
		{raw: "downloader", forTransfer: true, forDownloader: true, forMonitorScan: false, forManual: false},
		{raw: "monitor", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: " MONITOR ", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: "all", forTransfer: true, forDownloader: true, forMonitorScan: true, forManual: false},
		{raw: "manual", forTransfer: true, forDownloader: false, forMonitorScan: false, forManual: true},
		{raw: "disabled", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: "off", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: "none", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
		{raw: " NONE ", forTransfer: false, forDownloader: false, forMonitorScan: false, forManual: false},
	}
	for _, tc := range cases {
		if got := IsDirectoryRuleEnabledForTransfer(tc.raw); got != tc.forTransfer {
			t.Errorf("IsDirectoryRuleEnabledForTransfer(%q) = %v, want %v", tc.raw, got, tc.forTransfer)
		}
		if got := IsDownloaderMonitorType(tc.raw); got != tc.forDownloader {
			t.Errorf("IsDownloaderMonitorType(%q) = %v, want %v", tc.raw, got, tc.forDownloader)
		}
		if got := IsDirectoryMonitorScanEnabled(tc.raw); got != tc.forMonitorScan {
			t.Errorf("IsDirectoryMonitorScanEnabled(%q) = %v, want %v", tc.raw, got, tc.forMonitorScan)
		}
		if got := IsDirectoryMonitorType(tc.raw); got != tc.forMonitorScan {
			t.Errorf("IsDirectoryMonitorType(%q) = %v, want %v", tc.raw, got, tc.forMonitorScan)
		}
		if got := IsManualMonitorType(tc.raw); got != tc.forManual {
			t.Errorf("IsManualMonitorType(%q) = %v, want %v", tc.raw, got, tc.forManual)
		}
	}
}
