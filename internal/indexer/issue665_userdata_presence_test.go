package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIssue665_HTMLParserFieldPresence_ZeroVsMissing(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "presence-html.example.test", Name: "PresenceHTML", Schema: "NexusPhp"},
		Runtime: RuntimeSiteConfig{ID: 6651, Domain: "presence-html.example.test", Name: "PresenceHTML"},
	}

	t.Run("explicit zero values are marked as parsed", func(t *testing.T) {
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=80001" class="User_Name"><b>zero_member</b></a>
				<font class="color_bonus">星币</font>[<a href="mybonus.php">使用</a>]: 0.0
				上传量: 0 B 下载量: 0 B 分享率: 0
				加入日期: 2026-01-02
				<font class="color_active">当前活动:</font>
				<img class="arrowup" alt="Torrents seeding" title="当前做种" src="pic/trans.gif" />0
				<img class="arrowdown" alt="Torrents leeching" title="当前下载" src="pic/trans.gif" />0
				<a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 5 (0 新)
			</td></tr></table>
		</body></html>`

		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), site)
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if !ud.HasParsedPresence() {
			t.Fatalf("expected FieldPresenceKnown=true")
		}
		for _, tc := range []struct {
			name string
			mask UserDataFieldMask
		}{
			{"username", UserDataFieldUsername},
			{"userid", UserDataFieldUserID},
			{"user_level", UserDataFieldUserLevel},
			{"join_at", UserDataFieldJoinAt},
			{"bonus", UserDataFieldBonus},
			{"upload", UserDataFieldUpload},
			{"download", UserDataFieldDownload},
			{"ratio", UserDataFieldRatio},
			{"seeding", UserDataFieldSeeding},
			{"seeding_size", UserDataFieldSeedingSize},
			{"leeching", UserDataFieldLeeching},
			{"message_unread", UserDataFieldMessageUnread},
		} {
			if !ud.HasParsedField(tc.mask) {
				t.Fatalf("expected %s to be marked parsed for explicit value", tc.name)
			}
		}
		if ud.SupportsField(UserDataFieldLeechingSize) {
			t.Fatalf("HTML parser must not declare LeechingSize as supported")
		}
		if ud.Bonus != 0 || ud.Upload != 0 || ud.Download != 0 || ud.Ratio != 0 || ud.Seeding != 0 || ud.SeedingSize != 0 || ud.Leeching != 0 || ud.MessageUnread != 0 {
			t.Fatalf("expected explicit zero metrics, got %+v", ud)
		}
	})

	t.Run("missing fields after layout change are not marked as parsed", func(t *testing.T) {
		rawHTML := `<html><body>
			<table id="info_block"><tr><td>
				<a href="userdetails.php?id=80002"><img src="avatar.png" alt="avatar" /></a>
				下载量: 50.00 GB
			</td></tr></table>
		</body></html>`

		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), site)
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if !ud.HasParsedField(UserDataFieldUserID) || !ud.HasParsedField(UserDataFieldDownload) {
			t.Fatalf("expected userid & download parsed, got mask=%b", ud.ParsedFields)
		}
		// Upload 缺失时，不应把 0/Download 误标记为已解析 Ratio
		for _, tc := range []struct {
			name string
			mask UserDataFieldMask
		}{
			{"username", UserDataFieldUsername},
			{"user_level", UserDataFieldUserLevel},
			{"join_at", UserDataFieldJoinAt},
			{"bonus", UserDataFieldBonus},
			{"upload", UserDataFieldUpload},
			{"ratio", UserDataFieldRatio},
			{"seeding", UserDataFieldSeeding},
			{"seeding_size", UserDataFieldSeedingSize},
			{"leeching", UserDataFieldLeeching},
			{"message_unread", UserDataFieldMessageUnread},
		} {
			if ud.HasParsedField(tc.mask) {
				t.Fatalf("expected missing field %s to NOT be marked parsed", tc.name)
			}
		}
	})

	t.Run("modern data-uploader-stats distinguishes zero from placeholder dash", func(t *testing.T) {
		rawHTML := `<html><body>
			<div class="site-userbar"
				data-uploader-label="modern_user"
				data-uploader-meta-primary="UID 80003"
				data-uploader-stats="[{&quot;label&quot;:&quot;上传量&quot;,&quot;value&quot;:&quot;-&quot;,&quot;tone&quot;:&quot;uploaded&quot;},{&quot;label&quot;:&quot;下载量&quot;,&quot;value&quot;:&quot;0 B&quot;,&quot;tone&quot;:&quot;downloaded&quot;},{&quot;label&quot;:&quot;魔力&quot;,&quot;value&quot;:&quot;0&quot;,&quot;tone&quot;:&quot;bonus&quot;},{&quot;label&quot;:&quot;活跃&quot;,&quot;value&quot;:&quot;↑ 0 / ↓ 2&quot;,&quot;tone&quot;:&quot;active&quot;}]">
			</div>
		</body></html>`

		ud, err := eng.ParsePayload("NexusPhp", []byte(rawHTML), site)
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		if ud.HasParsedField(UserDataFieldUpload) {
			t.Fatalf("placeholder '-' must not mark upload as parsed")
		}
		if !ud.HasParsedField(UserDataFieldDownload) || ud.Download != 0 {
			t.Fatalf("explicit '0 B' must mark download as parsed 0")
		}
		if !ud.HasParsedField(UserDataFieldBonus) || ud.Bonus != 0 {
			t.Fatalf("explicit '0' must mark bonus as parsed 0")
		}
		if !ud.HasParsedField(UserDataFieldSeeding) || ud.Seeding != 0 || !ud.HasParsedField(UserDataFieldSeedingSize) {
			t.Fatalf("explicit 0 seeding must mark seeding & seeding_size as parsed 0")
		}
		if !ud.HasParsedField(UserDataFieldLeeching) || ud.Leeching != 2 {
			t.Fatalf("expected leeching=2 parsed, got %d", ud.Leeching)
		}
	})

	t.Run("internal presence fields are never serialized to JSON", func(t *testing.T) {
		ud := &SiteUserData{
			Domain:             "json-clean.example.test",
			Username:           "clean_user",
			ParsedFields:       UserDataFieldUsername | UserDataFieldBonus,
			SupportedFields:    allUserDataFields,
			FieldPresenceKnown: true,
		}
		raw, err := json.Marshal(ud)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		s := string(raw)
		for _, forbidden := range []string{"ParsedFields", "parsed_fields", "SupportedFields", "supported_fields", "FieldPresenceKnown", "field_presence_known"} {
			if strings.Contains(s, forbidden) {
				t.Fatalf("internal field %q must not leak into SiteUserData JSON: %s", forbidden, s)
			}
		}
	})
}

func TestIssue665_JSONParserFieldPresence_ZeroEmptyVsMissingNull(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "presence-json.example.test", Name: "PresenceJSON", Schema: "Unit3d"},
		Runtime: RuntimeSiteConfig{ID: 6652, Domain: "presence-json.example.test", Name: "PresenceJSON"},
	}

	t.Run("explicit zero and explicit empty string are marked parsed while missing and null are unparsed", func(t *testing.T) {
		body := []byte(`{
			"data": {
				"id": "9001",
				"username": "",
				"user_level": null,
				"uploaded": 0,
				"downloaded": "0",
				"bonus": 0,
				"ratio": 0,
				"seeding": 0,
				"leeching": null,
				"unread": 0
			}
		}`)
		ud, err := eng.ParsePayload("Unit3d", body, site)
		if err != nil {
			t.Fatalf("ParsePayload failed: %v", err)
		}
		for _, tc := range []struct {
			name string
			mask UserDataFieldMask
			want bool
		}{
			{"userid", UserDataFieldUserID, true},
			{"username_explicit_empty", UserDataFieldUsername, true},
			{"user_level_null", UserDataFieldUserLevel, false},
			{"join_at_missing", UserDataFieldJoinAt, false},
			{"upload_zero", UserDataFieldUpload, true},
			{"download_zero_str", UserDataFieldDownload, true},
			{"bonus_zero", UserDataFieldBonus, true},
			{"ratio_zero", UserDataFieldRatio, true},
			{"seeding_zero", UserDataFieldSeeding, true},
			{"seeding_size_derived_from_zero_seeding", UserDataFieldSeedingSize, true},
			{"leeching_null", UserDataFieldLeeching, false},
			{"leeching_size_missing", UserDataFieldLeechingSize, false},
			{"message_unread_zero", UserDataFieldMessageUnread, true},
		} {
			if got := ud.HasParsedField(tc.mask); got != tc.want {
				t.Fatalf("field %s parsed=%v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("mtorrent declares unsupported fields accurately and aligns seeding_size presence", func(t *testing.T) {
		oldRetry, oldPage := mtorrentRateLimitRetryDelay, mtorrentSeedingPageDelay
		mtorrentRateLimitRetryDelay = 0
		mtorrentSeedingPageDelay = 0
		t.Cleanup(func() {
			mtorrentRateLimitRetryDelay = oldRetry
			mtorrentSeedingPageDelay = oldPage
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/member/profile":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "0",
					"data": map[string]any{
						"id":       "42",
						"username": "mt_zero_seeder",
						"role":     "3",
						"memberCount": map[string]any{
							"uploaded":   "100000",
							"downloaded": "10000",
							"bonus":      "500.5",
							"shareRate":  "10.0",
						},
					},
				})
			case "/api/tracker/myPeerStatus":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": "0",
					"data": map[string]any{
						"seeder":  "0",
						"leecher": "0",
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		mtSite := &ResolvedSite{
			Def:     SiteDefinition{Domain: "mt.mock-site.invalid", Name: "MTMock", Schema: "MTorrent", APIURL: srv.URL + "/api"},
			Runtime: RuntimeSiteConfig{Domain: "mt.mock-site.invalid", Name: "MTMock", APIKey: "mock-key"},
		}
		ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), mtSite)
		if err != nil {
			t.Fatalf("FetchAndParseWithClient failed: %v", err)
		}
		if !ud.HasParsedField(UserDataFieldSeeding) || !ud.HasParsedField(UserDataFieldSeedingSize) || ud.SeedingSizeUnknown {
			t.Fatalf("expected 0 seeding to mark seeding & seeding_size parsed known: mask=%b unknown=%v", ud.ParsedFields, ud.SeedingSizeUnknown)
		}
		if ud.SupportsField(UserDataFieldLeechingSize) || ud.SupportsField(UserDataFieldMessageUnread) {
			t.Fatalf("MTorrent must not mark unsupported LeechingSize/MessageUnread as supported")
		}
	})
}

func TestIssue665_NexusPHPSeedingSizeUnknownAlignsWithParsedFields(t *testing.T) {
	oldDelay := nexusPHPSeedingPageDelay
	nexusPHPSeedingPageDelay = 0
	t.Cleanup(func() { nexusPHPSeedingPageDelay = oldDelay })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<table id="info_block"><tr><td>
				<a href="userdetails.php?id=7001" class="EliteUser_Name"><b>seeder_demo</b></a>
				上传量: 2.00 TB 下载量: 100.00 GB 魔力值: 888.8
				<img class="arrowup" title="当前做种" src="pic/trans.gif" />15
			</td></tr></table>`))
		case "/userdetails.php":
			_, _ = w.Write([]byte(`<table><tr><td>加入日期</td><td>2024-06-01</td></tr></table>`))
		case "/getusertorrentlistajax.php":
			http.Error(w, "upstream failure", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "seeding-unknown.example.test", Name: "SeedingUnknown", Schema: "NexusPhp", URL: srv.URL},
		Runtime: RuntimeSiteConfig{ID: 6653, Domain: "seeding-unknown.example.test", Name: "SeedingUnknown", URL: srv.URL, Cookie: "c=mock"},
	}
	ud, err := NewUserDataEngine(srv.Client()).FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchAndParseWithClient failed: %v", err)
	}
	if !ud.SeedingSizeUnknown || ud.SeedingSize != 0 {
		t.Fatalf("expected SeedingSizeUnknown=true & SeedingSize=0 on ajax failure, got size=%d unknown=%v", ud.SeedingSize, ud.SeedingSizeUnknown)
	}
	if ud.HasParsedField(UserDataFieldSeedingSize) {
		t.Fatalf("SeedingSizeUnknown=true must NOT mark UserDataFieldSeedingSize as parsed")
	}
	if !ud.HasParsedField(UserDataFieldSeeding) || ud.Seeding != 15 {
		t.Fatalf("expected Seeding=15 parsed, got %d (parsed=%v)", ud.Seeding, ud.HasParsedField(UserDataFieldSeeding))
	}
}
