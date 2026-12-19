package api

import "testing"

func TestHostMatchesSiteDomain_APISiblingSubdomain(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		siteDom string
		want    bool
	}{
		{name: "exact", host: "tracker.example", siteDom: "tracker.example", want: true},
		{name: "subdomain", host: "api.tracker.example", siteDom: "tracker.example", want: true},
		{name: "api sibling subdomain", host: "api.tracker.example", siteDom: "kp.tracker.example", want: true},
		{name: "non-api sibling blocked", host: "img.tracker.example", siteDom: "kp.tracker.example", want: false},
		{name: "public suffix blocked", host: "api.co.uk", siteDom: "evil.co.uk", want: false},
		{name: "com.cn public suffix blocked", host: "api.com.cn", siteDom: "other.com.cn", want: false},
		{name: "single label blocked", host: "api.localhost", siteDom: "kp.localhost", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostMatchesSiteDomain(tc.host, tc.siteDom); got != tc.want {
				t.Fatalf("hostMatchesSiteDomain(%q, %q) = %v, want %v", tc.host, tc.siteDom, got, tc.want)
			}
		})
	}
}
