package api

import (
	"context"
	"net/url"
	"sort"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type pluginAnnualStatsAdapter struct {
	db         *db.DB
	ms         *mediaserver.Manager
	signSecret string
}

func (a *pluginAnnualStatsAdapter) signInternalArtworkRef(raw string, defaultWidth int) string {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "/api/v1/plugin/artwork?") {
		return ref
	}
	// 1. TMDB 内部路径引用 tmdb:/abc.jpg
	if strings.HasPrefix(ref, "tmdb:/") {
		tmdbPath := strings.TrimPrefix(ref, "tmdb:")
		if !isValidSafeTMDBArtworkPath(tmdbPath) {
			return ""
		}
		w := defaultWidth
		if w <= 0 {
			w = 500
		}
		tok, _, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:  "tmdb",
			Path:  tmdbPath,
			Width: clampArtworkWidth(w, "Primary"),
		}, maxPluginArtworkTTL)
		if err != nil {
			return ""
		}
		return "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok)
	}
	// 2. 宿主已验证媒体服引用 ms-verified://<server>/<itemID>/<Primary|Backdrop>
	if strings.HasPrefix(ref, mediaserver.VerifiedArtworkScheme) {
		rest := strings.TrimPrefix(ref, mediaserver.VerifiedArtworkScheme)
		parts := strings.Split(rest, "/")
		if len(parts) != 3 {
			return ""
		}
		srv, err1 := url.PathUnescape(parts[0])
		itemID, err2 := url.PathUnescape(parts[1])
		imgType := parts[2]
		if err1 != nil || err2 != nil || srv == "" || itemID == "" {
			return ""
		}
		if _, serr := mediaserver.SanitizeItemID(itemID); serr != nil {
			return ""
		}
		if imgType != "Backdrop" {
			imgType = "Primary"
		}
		w := defaultWidth
		if w <= 0 {
			if imgType == "Backdrop" {
				w = 1280
			} else {
				w = 500
			}
		}
		tok, _, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:     "mediaserver",
			Server:   srv,
			ItemID:   itemID,
			ImgType:  imgType,
			Width:    clampArtworkWidth(w, imgType),
			Verified: true,
		}, maxPluginArtworkTTL)
		if err != nil {
			return ""
		}
		return "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok)
	}
	// 兼容直接提取 TMDB URL
	if extracted := db.ExtractTMDBPathFromImageRef(ref); extracted != "" && extracted != ref {
		return a.signInternalArtworkRef(extracted, defaultWidth)
	}
	return ""
}

func (a *pluginAnnualStatsAdapter) signPosterItems(items []pluginsdk.AnnualMediaPosterItem) {
	for i := range items {
		items[i].PosterURL = a.signInternalArtworkRef(items[i].PosterURL, 500)
		items[i].BackdropURL = a.signInternalArtworkRef(items[i].BackdropURL, 1280)
	}
}

func (a *pluginAnnualStatsAdapter) signMonthlyPoints(pts []pluginsdk.AnnualMonthlyPoint) {
	for i := range pts {
		pts[i].TopPosterURL = a.signInternalArtworkRef(pts[i].TopPosterURL, 342)
	}
}

func (a *pluginAnnualStatsAdapter) signTicket(tk *pluginsdk.AnnualTicketMilestone) {
	if tk == nil {
		return
	}
	tk.PosterURL = a.signInternalArtworkRef(tk.PosterURL, 342)
	tk.BackdropURL = a.signInternalArtworkRef(tk.BackdropURL, 780)
}

func (a *pluginAnnualStatsAdapter) ListAnnualMediaServers(ctx context.Context) ([]pluginsdk.AnnualMediaServerOverview, error) {
	if a.ms == nil {
		return []pluginsdk.AnnualMediaServerOverview{}, nil
	}
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	out := make([]pluginsdk.AnnualMediaServerOverview, 0, len(clients))
	for _, cli := range clients {
		if cli == nil {
			continue
		}
		cfg := cli.Config()
		st := strings.ToLower(strings.TrimSpace(cfg.Type))
		if st != mediaserver.ServerTypeEmby && st != mediaserver.ServerTypeJellyfin && st != mediaserver.ServerTypePlex {
			continue
		}
		ov := pluginsdk.AnnualMediaServerOverview{
			Name:    cfg.Name,
			Type:    st,
			Enabled: cfg.Enabled,
		}
		if cfg.Enabled {
			switch c := cli.(type) {
			case *mediaserver.EmbyJellyfinClient:
				if users, err := c.ListUsers(ctx); err == nil {
					for _, u := range users {
						if u.IsDisabled {
							continue
						}
						ov.Users = append(ov.Users, pluginsdk.AnnualServerUser{
							ID:      u.UserID,
							Name:    u.Name,
							IsAdmin: u.IsAdmin,
						})
					}
				}
			case *mediaserver.PlexClient:
				if accs, err := c.ListAccounts(ctx); err == nil {
					ov.Users = accs
				}
			}
		}
		out = append(out, ov)
	}
	return out, nil
}

func (a *pluginAnnualStatsAdapter) GetMPAnnualStats(ctx context.Context, query pluginsdk.MPAnnualStatsQuery, scope pluginhost.MPAnnualBridgeScope) (*pluginsdk.MPAnnualStatsResponse, error) {
	if a.db == nil {
		return &pluginsdk.MPAnnualStatsResponse{}, nil
	}
	res, err := a.db.AggregateMPAnnualStats(ctx, query, db.MPAnnualScopeOptions{
		AllowTransfer:  scope.AllowTransfer,
		AllowSubscribe: scope.AllowSubscribe,
		AllowSite:      scope.AllowSite,
	})
	if err != nil {
		return nil, err
	}
	a.signPosterItems(res.TopWorks)
	if res.Subscribe != nil {
		a.signPosterItems(res.Subscribe.TopWorks)
	}
	if res.Transfer != nil {
		a.signMonthlyPoints(res.Transfer.Monthly)
		a.signTicket(res.Transfer.FirstTransfer)
		a.signTicket(res.Transfer.LatestTransfer)
	}
	if scope.AllowMediaServer && strings.TrimSpace(query.Username) == "" {
		if srvs, serr := a.ListAnnualMediaServers(ctx); serr == nil {
			res.Servers = srvs
		}
	}
	return res, nil
}

func (a *pluginAnnualStatsAdapter) resolveEmbyClient(serverName string) *mediaserver.EmbyJellyfinClient {
	if a.ms == nil {
		return nil
	}
	want := strings.TrimSpace(serverName)
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	for _, cli := range clients {
		ec, ok := cli.(*mediaserver.EmbyJellyfinClient)
		if !ok || !ec.Config().Enabled {
			continue
		}
		if want == "" || strings.EqualFold(ec.Config().Name, want) {
			return ec
		}
	}
	return nil
}

func (a *pluginAnnualStatsAdapter) resolvePlexClient(serverName string) *mediaserver.PlexClient {
	if a.ms == nil {
		return nil
	}
	want := strings.TrimSpace(serverName)
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	for _, cli := range clients {
		pc, ok := cli.(*mediaserver.PlexClient)
		if !ok || !pc.Config().Enabled {
			continue
		}
		if want == "" || strings.EqualFold(pc.Config().Name, want) {
			return pc
		}
	}
	return nil
}

func (a *pluginAnnualStatsAdapter) backfillArtworkFromLocalDB(
	ctx context.Context,
	items []*[]pluginsdk.AnnualMediaPosterItem,
	monthlies []*[]pluginsdk.AnnualMonthlyPoint,
	tickets []*pluginsdk.AnnualTicketMilestone,
) {
	if a.db == nil {
		return
	}
	needsLookup := false
	for _, slicePtr := range items {
		if slicePtr == nil {
			continue
		}
		for _, it := range *slicePtr {
			if strings.TrimSpace(it.PosterURL) == "" || strings.TrimSpace(it.BackdropURL) == "" {
				needsLookup = true
				break
			}
		}
		if needsLookup {
			break
		}
	}
	if !needsLookup {
		for _, mPtr := range monthlies {
			if mPtr == nil {
				continue
			}
			for _, pt := range *mPtr {
				if pt.TopTitle != "" && strings.TrimSpace(pt.TopPosterURL) == "" {
					needsLookup = true
					break
				}
			}
		}
	}
	if !needsLookup {
		for _, tk := range tickets {
			if tk != nil && tk.Title != "" && (strings.TrimSpace(tk.PosterURL) == "" || strings.TrimSpace(tk.BackdropURL) == "") {
				needsLookup = true
				break
			}
		}
	}
	if !needsLookup {
		return
	}

	fallbacks := a.db.LookupAnnualArtworkFallbacks(ctx)
	if len(fallbacks) == 0 {
		return
	}
	findPair := func(title, origTitle string) (db.AnnualTMDBArtworkPair, bool) {
		for _, cand := range []string{title, origTitle} {
			if k := mediaserver.NormalizeWorkTitleKey(cand); k != "" {
				if pair, ok := fallbacks[k]; ok {
					return pair, true
				}
			}
		}
		for _, cand := range []string{title, origTitle} {
			if bk := mediaserver.NormalizeWorkBaseTitleKey(cand); bk != "" {
				if pair, ok := fallbacks[bk]; ok {
					return pair, true
				}
			}
		}
		return db.AnnualTMDBArtworkPair{}, false
	}

	for _, slicePtr := range items {
		if slicePtr == nil {
			continue
		}
		list := *slicePtr
		for i := range list {
			if strings.TrimSpace(list[i].PosterURL) == "" || strings.TrimSpace(list[i].BackdropURL) == "" {
				if pair, ok := findPair(list[i].Title, list[i].OriginalTitle); ok {
					if strings.TrimSpace(list[i].PosterURL) == "" && pair.PosterRef != "" {
						list[i].PosterURL = pair.PosterRef
					}
					if strings.TrimSpace(list[i].BackdropURL) == "" && pair.BackdropRef != "" {
						list[i].BackdropURL = pair.BackdropRef
					}
				}
			}
		}
	}
	for _, mPtr := range monthlies {
		if mPtr == nil {
			continue
		}
		pts := *mPtr
		for i := range pts {
			if pts[i].TopTitle != "" && strings.TrimSpace(pts[i].TopPosterURL) == "" {
				if pair, ok := findPair(pts[i].TopTitle, ""); ok && pair.PosterRef != "" {
					pts[i].TopPosterURL = pair.PosterRef
				}
			}
		}
	}
	for _, tk := range tickets {
		if tk != nil && tk.Title != "" {
			if strings.TrimSpace(tk.PosterURL) == "" || strings.TrimSpace(tk.BackdropURL) == "" {
				if pair, ok := findPair(tk.Title, ""); ok {
					if strings.TrimSpace(tk.PosterURL) == "" && pair.PosterRef != "" {
						tk.PosterURL = pair.PosterRef
					}
					if strings.TrimSpace(tk.BackdropURL) == "" && pair.BackdropRef != "" {
						tk.BackdropURL = pair.BackdropRef
					}
				}
			}
		}
	}
}

func (a *pluginAnnualStatsAdapter) GetEmbyAnnualStats(ctx context.Context, query pluginsdk.EmbyAnnualStatsQuery) (*pluginsdk.EmbyAnnualStatsResponse, error) {
	cli := a.resolveEmbyClient(query.Server)
	if cli == nil {
		return &pluginsdk.EmbyAnnualStatsResponse{Configured: false}, nil
	}
	res, err := cli.CollectAnnualStats(ctx, query)
	if err != nil {
		return nil, err
	}
	a.backfillArtworkFromLocalDB(
		ctx,
		[]*[]pluginsdk.AnnualMediaPosterItem{&res.TopWorks, &res.TopMovies, &res.TopSeries},
		[]*[]pluginsdk.AnnualMonthlyPoint{&res.WatchOverview.Monthly},
		[]*pluginsdk.AnnualTicketMilestone{res.Circadian.FirstWatchTicket, res.Circadian.LastWatchTicket, res.Circadian.LatestNightTicket},
	)
	a.signPosterItems(res.TopWorks)
	a.signPosterItems(res.TopMovies)
	a.signPosterItems(res.TopSeries)
	a.signMonthlyPoints(res.WatchOverview.Monthly)
	a.signTicket(res.Circadian.FirstWatchTicket)
	a.signTicket(res.Circadian.LastWatchTicket)
	a.signTicket(res.Circadian.LatestNightTicket)
	return res, nil
}

func (a *pluginAnnualStatsAdapter) GetPlexAnnualStats(ctx context.Context, query pluginsdk.PlexAnnualStatsQuery) (*pluginsdk.PlexAnnualStatsResponse, error) {
	cli := a.resolvePlexClient(query.Server)
	if cli == nil {
		return &pluginsdk.PlexAnnualStatsResponse{Configured: false}, nil
	}
	res, err := cli.CollectAnnualStats(ctx, query)
	if err != nil {
		return nil, err
	}
	a.backfillArtworkFromLocalDB(
		ctx,
		[]*[]pluginsdk.AnnualMediaPosterItem{&res.TopWorks, &res.TopWatched, &res.TopCurated},
		[]*[]pluginsdk.AnnualMonthlyPoint{&res.LibrarySummary.MonthlyAdded, &res.WatchOverview.MonthlyWatch},
		[]*pluginsdk.AnnualTicketMilestone{res.Circadian.FirstWatchTicket, res.Circadian.LastWatchTicket, res.Circadian.LatestNightTicket},
	)
	a.signPosterItems(res.TopWorks)
	a.signPosterItems(res.TopWatched)
	a.signPosterItems(res.TopCurated)
	a.signMonthlyPoints(res.LibrarySummary.MonthlyAdded)
	a.signMonthlyPoints(res.WatchOverview.MonthlyWatch)
	a.signTicket(res.Circadian.FirstWatchTicket)
	a.signTicket(res.Circadian.LastWatchTicket)
	a.signTicket(res.Circadian.LatestNightTicket)
	return res, nil
}
