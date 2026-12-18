package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type ccRSSRoundTripFunc func(req *http.Request) (*http.Response, error)

func (f ccRSSRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type memCCRSSSiteRepo struct {
	mu           sync.Mutex
	sites        []indexer.RuntimeSiteConfig
	nextID       int64
	rssUpdatedBy map[int64]string
}

func (r *memCCRSSSiteRepo) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]indexer.RuntimeSiteConfig, 0, len(r.sites))
	for _, s := range r.sites {
		if s.IsActive {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *memCCRSSSiteRepo) ListAllSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]indexer.RuntimeSiteConfig, len(r.sites))
	copy(out, r.sites)
	return out, nil
}

func (r *memCCRSSSiteRepo) UpdateSiteCredentials(_ context.Context, siteID int64, cookie, ua string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].Cookie = cookie
			if ua != "" {
				r.sites[i].UA = ua
			}
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) UpdateSiteFromCookieCloud(_ context.Context, siteID int64, cookie, ua string, proxy bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].Cookie = cookie
			if ua != "" {
				r.sites[i].UA = ua
			}
			r.sites[i].Proxy = proxy
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) CreateSiteFromCookieCloud(_ context.Context, site indexer.RuntimeSiteConfig) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	site.ID = r.nextID
	r.sites = append(r.sites, site)
	return site.ID, nil
}

func (r *memCCRSSSiteRepo) UpdateSiteRSS(_ context.Context, siteID int64, rss string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rssUpdatedBy == nil {
		r.rssUpdatedBy = make(map[int64]string)
	}
	r.rssUpdatedBy[siteID] = rss
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].RSS = rss
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) SaveSiteUserData(_ context.Context, _ *indexer.SiteUserData) error {
	return nil
}

func TestSiteChain_CookieCloudSyncAutoBackfillsAndPreservesCustomRSS(t *testing.T) {
	const (
		ccUUID = "test-rss-sync-uuid"
		ccPass = "test-rss-sync-pass"
	)
	plainCC, _ := json.Marshal(map[string]any{
		"cookie_data": map[string][]map[string]string{
			"pterclub.net": {
				{"domain": ".pterclub.net", "name": "c_secure_uid", "value": "101"},
			},
			"ubits.club": {
				{"domain": ".ubits.club", "name": "c_secure_uid", "value": "202"},
			},
			"audiences.me": {
				{"domain": ".audiences.me", "name": "c_secure_uid", "value": "303"},
			},
			"azusa.wiki": {
				{"domain": ".azusa.wiki", "name": "c_secure_uid", "value": "404"},
			},
		},
	})
	encCC, err := indexer.EncryptCryptoJSAESCBC(plainCC, indexer.DeriveCookieCloudKey(ccUUID, ccPass), []byte("12345678"))
	if err != nil {
		t.Fatalf("加密 CookieCloud 测试载荷失败: %v", err)
	}
	ccEnvelope, _ := json.Marshal(map[string]string{
		"encrypted":  encCC,
		"user_agent": "Mozilla/5.0 TestBrowser",
	})

	var audiencesGetRSSHits atomic.Int32
	var blacklistGetRSSHits atomic.Int32

	httpResp := func(req *http.Request, code int, ctype, body string) *http.Response {
		h := make(http.Header)
		h.Set("Content-Type", ctype)
		return &http.Response{
			StatusCode: code,
			Header:     h,
			Body:       io.NopCloser(bytes.NewBufferString(body)),
			Request:    req,
		}
	}

	stubClient := &http.Client{
		Transport: ccRSSRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "cc.example.test":
				return httpResp(req, 200, "application/json", string(ccEnvelope)), nil
			case "pterclub.net":
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodGet {
					return httpResp(req, 200, "text/html", `<form action="getrss.php" method="post"><input type="checkbox" name="itemsmalldescr" value="1"><select name="showrows"><option value="50">50</option></select><input type="submit" value="ok"></form>`), nil
				}
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodPost {
					return httpResp(req, 200, "text/html", `<a href="https://pterclub.net/torrentrss.php?rows=50&amp;ismalldescr=1&amp;linktype=dl&amp;passkey=pk_pter">dl</a>`), nil
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "ubits.club":
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodGet {
					return httpResp(req, 200, "text/html", `<form action="getrss.php" method="post"><input type="hidden" name="_token" value="ub_tok"><input type="checkbox" name="itemsmalldescr" value="1"><select name="showrows"><option value="50">50</option></select><input type="submit" value="ok"></form>`), nil
				}
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodPost {
					return httpResp(req, 200, "text/html", `<a href="https://ubits.club/torrentrss.php?rows=50&amp;ismalldescr=1&amp;linktype=dl&amp;passkey=pk_ubits">dl</a>`), nil
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "audiences.me":
				if req.URL.Path == "/getrss.php" {
					audiencesGetRSSHits.Add(1)
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "azusa.wiki":
				if req.URL.Path == "/getrss.php" {
					blacklistGetRSSHits.Add(1)
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "api.m-team.cc":
				if req.URL.Path == "/api/rss/genlink" && req.Header.Get("x-api-key") == "mt_ak_ok" {
					return httpResp(req, 200, "application/json", `{"code":"0","message":"SUCCESS","data":{"dlUrl":"https://rss.m-team.cc/api/rss/fetch?dl=1&pageSize=50&sign=mt_sig&t=1&uid=9"}}`), nil
				}
				return httpResp(req, 401, "application/json", `{}`), nil
			default:
				return httpResp(req, 404, "text/plain", "not found"), nil
			}
		}),
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载 BundleRegistry 失败: %v", err)
	}
	const customAudRSS = "https://audiences.me/torrentrss.php?rows=50&cat401=1&linktype=dl&rsskey=user_custom_keep"
	repo := &memCCRSSSiteRepo{
		nextID: 10,
		sites: []indexer.RuntimeSiteConfig{
			{ID: 1, Name: "PTerClub", Domain: "pterclub.net", URL: "https://pterclub.net/", Cookie: "c_secure_uid=101", RSS: "", IsActive: true},
			{ID: 2, Name: "UBits", Domain: "ubits.club", URL: "https://ubits.club/", Cookie: "c_secure_uid=202", RSS: "https://ubits.club/attendance.php", IsActive: true},
			{ID: 3, Name: "Audiences", Domain: "audiences.me", URL: "https://audiences.me/", Cookie: "c_secure_uid=303", RSS: customAudRSS, IsActive: true},
			{ID: 4, Name: "M-Team", Domain: "m-team.cc", URL: "https://kp.m-team.cc/", APIKey: "mt_ak_ok", RSS: "", IsActive: true},
			{ID: 5, Name: "Azusa", Domain: "azusa.wiki", URL: "https://azusa.wiki/", Cookie: "c_secure_uid=404", RSS: "", IsActive: true},
		},
	}

	sc := NewSiteChain(reg, nil, nil, nil, repo)
	sc.SetHTTPClient(stubClient)

	rep, err := sc.SyncCookieCloudWithOptions(context.Background(), indexer.CookieCloudConfig{
		ServerURL: "https://cc.example.test",
		UUID:      ccUUID,
		Password:  ccPass,
	}, CookieCloudSyncOptions{
		Blacklist:     []string{"azusa.wiki"},
		OnlyOnInvalid: false,
	})
	if err != nil {
		t.Fatalf("SyncCookieCloudWithOptions 失败: %v", err)
	}

	// 1. pterclub.net (空 RSS)、ubits.club (误填 attendance.php)、m-team.cc (APIKey 无 RSS) 全部按规范补全
	gotPter := repo.rssUpdatedBy[1]
	if gotPter != "https://pterclub.net/torrentrss.php?rows=50&ismalldescr=1&linktype=dl&passkey=pk_pter" {
		t.Fatalf("PTerClub RSS 未按规范补全: %q", gotPter)
	}
	gotUbits := repo.rssUpdatedBy[2]
	if gotUbits != "https://ubits.club/torrentrss.php?rows=50&ismalldescr=1&linktype=dl&passkey=pk_ubits" {
		t.Fatalf("UBits 误填 attendance.php 未自动修复: %q", gotUbits)
	}
	gotMT := repo.rssUpdatedBy[4]
	if !strings.Contains(gotMT, "https://rss.m-team.cc/api/rss/fetch?dl=1") {
		t.Fatalf("M-Team 官方 API RSS 未自动补全: %q", gotMT)
	}

	// 2. audiences.me 已有合法自定义 RSS，绝不能被覆盖或请求 getrss.php
	if _, touched := repo.rssUpdatedBy[3]; touched || audiencesGetRSSHits.Load() != 0 {
		t.Fatalf("已有合法 RSS 不应被覆盖或探测: touched=%v hits=%d", touched, audiencesGetRSSHits.Load())
	}
	if repo.sites[2].RSS != customAudRSS {
		t.Fatalf("自定义 RSS 被篡改: %q", repo.sites[2].RSS)
	}

	// 3. 黑名单站点 azusa.wiki 严格跳过
	if _, touched := repo.rssUpdatedBy[5]; touched || blacklistGetRSSHits.Load() != 0 {
		t.Fatalf("黑名单站点不应自动补全 RSS: touched=%v hits=%d", touched, blacklistGetRSSHits.Load())
	}

	// 4. 报告汇总包含 3 个已补全 RSS 域名
	if len(rep.RSSUpdatedDomains) != 3 {
		t.Fatalf("期望 RSSUpdatedDomains=3，实际=%v", rep.RSSUpdatedDomains)
	}
}
