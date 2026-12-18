package domain

import "testing"

func TestMonitorTypeSemantics(t *testing.T) {
	cases := []struct {
		raw            string
		forTransfer    bool
		forDownloader  bool
		forMonitorScan bool
	}{
		{raw: "", forTransfer: true, forDownloader: true, forMonitorScan: false},
		{raw: "downloader", forTransfer: true, forDownloader: true, forMonitorScan: false},
		{raw: "monitor", forTransfer: true, forDownloader: true, forMonitorScan: true},
		{raw: " MONITOR ", forTransfer: true, forDownloader: true, forMonitorScan: true},
		{raw: "all", forTransfer: true, forDownloader: true, forMonitorScan: true},
		{raw: "manual", forTransfer: true, forDownloader: false, forMonitorScan: false},
		{raw: "disabled", forTransfer: false, forDownloader: false, forMonitorScan: false},
		{raw: "off", forTransfer: false, forDownloader: false, forMonitorScan: false},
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
	}
}
