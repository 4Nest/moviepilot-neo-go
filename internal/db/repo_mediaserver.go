package db

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// MediaServerItemRow 描述 mediaserveritem 持久化行（PG17 json/integer 与 SQLite TEXT/VARCHAR 双兼容）。
type MediaServerItemRow struct {
	Server        string
	Library       string
	ItemID        string
	ItemType      string // "电影" | "电视剧"
	Title         string
	OriginalTitle string
	Year          string
	TMDBID        int
	IMDBID        string
	TVDBID        string
	Path          string
	SeasonInfo    map[int][]int
	Note          string
	LstModDate    string
}

// MediaServerPresenceResult 汇总本地 mediaserveritem 中某作品的存在情况。
type MediaServerPresenceResult struct {
	HasRows        bool
	MovieExists    bool
	SeasonEpisodes map[int][]int
}

// MediaServerPresenceQuery 描述本地 mediaserveritem 快照查询参数（支持通用外部身份与防串台保护）。
type MediaServerPresenceQuery struct {
	Type           domain.MediaType
	TMDBID         int
	IMDBID         string
	ExternalSource string
	ExternalID     string
	Title          string
	Year           string
	Servers        []string
}

func normalizeDBExternalMediaIdentity(rawSource, rawID string) (string, string) {
	source := strings.ToLower(strings.TrimSpace(rawSource))
	id := strings.TrimSpace(rawID)
	switch source {
	case "themoviedb", "tmdbid", "tmdb_id":
		source = "tmdb"
	case "imdbid", "imdb_id":
		source = "imdb"
	case "thetvdb", "tvdbid", "tvdb_id":
		source = "tvdb"
	case "doubanid", "douban_id":
		source = "douban"
	case "bangumiid", "bangumi_id", "bgm", "bgmid", "bgm_id":
		source = "bangumi"
	case "anilistid", "anilist_id":
		source = "anilist"
	}
	if idx := strings.IndexByte(id, ':'); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(id[:idx]))
		switch prefix {
		case "themoviedb", "tmdbid", "tmdb_id":
			prefix = "tmdb"
		case "imdbid", "imdb_id":
			prefix = "imdb"
		case "thetvdb", "tvdbid", "tvdb_id":
			prefix = "tvdb"
		case "doubanid", "douban_id":
			prefix = "douban"
		case "bangumiid", "bangumi_id", "bgm", "bgmid", "bgm_id":
			prefix = "bangumi"
		case "anilistid", "anilist_id":
			prefix = "anilist"
		}
		if prefix != "" && (source == "" || source == prefix) {
			source = prefix
			id = strings.TrimSpace(id[idx+1:])
		}
	}
	if source == "" || id == "" {
		return "", ""
	}
	return source, id
}

func parseExternalIDsFromNoteJSON(raw string) map[string]string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" || !strings.Contains(trimmed, `"ext_ids"`) {
		return nil
	}
	var doc struct {
		ExtIDs map[string]string `json:"ext_ids"`
	}
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil || len(doc.ExtIDs) == 0 {
		return nil
	}
	out := make(map[string]string, len(doc.ExtIDs))
	for k, v := range doc.ExtIDs {
		src, val := normalizeDBExternalMediaIdentity(k, v)
		if src != "" && val != "" {
			out[src] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// QueryMediaServerPresence 从本地 mediaserveritem 表高速检索某作品（电影/剧集季集）的存在快照。
// 可选传入 servers 按媒体服务器实例名筛选（为空则查询全部服务器快照）。
func (d *DB) QueryMediaServerPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
	servers ...string,
) (MediaServerPresenceResult, error) {
	return d.QueryMediaServerPresenceWithIdentity(ctx, MediaServerPresenceQuery{
		Type:    mtype,
		TMDBID:  tmdbID,
		IMDBID:  imdbID,
		Title:   title,
		Year:    year,
		Servers: servers,
	})
}

func escapeSQLLikeBang(raw string) string {
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return r.Replace(raw)
}

// QueryMediaServerPresenceWithIdentity 从本地 mediaserveritem 表检索某作品的存在快照，
// 支持 TMDB / IMDb / TVDB / note.ext_ids（douban/bangumi/anilist）精确匹配，并在携带明确外部身份的标题兜底中启用防串台校验。
func (d *DB) QueryMediaServerPresenceWithIdentity(
	ctx context.Context,
	q MediaServerPresenceQuery,
) (MediaServerPresenceResult, error) {
	out := MediaServerPresenceResult{SeasonEpisodes: make(map[int][]int)}
	if d == nil {
		return out, nil
	}

	mtype := q.Type
	tmdbID := q.TMDBID
	imdbID := strings.TrimSpace(q.IMDBID)
	extSource, extID := normalizeDBExternalMediaIdentity(q.ExternalSource, q.ExternalID)
	if extSource == "tmdb" && extID != "" {
		if tmdbID <= 0 {
			if parsed, err := strconv.Atoi(extID); err == nil && parsed > 0 {
				tmdbID = parsed
			}
		}
		extSource, extID = "", ""
	} else if extSource == "imdb" && extID != "" {
		if imdbID == "" {
			imdbID = extID
		}
		extSource, extID = "", ""
	}
	title := strings.TrimSpace(q.Title)
	year := strings.TrimSpace(q.Year)

	var typeCond string
	if mtype == domain.MediaTypeTV {
		typeCond = `item_type IN ('电视剧','Series','TV','tv','show')`
	} else {
		typeCond = `item_type IN ('电影','Movie','movie')`
	}

	var (
		serverCond string
		serverArgs []any
	)
	if len(q.Servers) > 0 {
		seenSrv := make(map[string]struct{}, len(q.Servers))
		placeholders := make([]string, 0, len(q.Servers))
		for _, srv := range q.Servers {
			name := strings.TrimSpace(srv)
			if name == "" {
				continue
			}
			if _, dup := seenSrv[name]; dup {
				continue
			}
			seenSrv[name] = struct{}{}
			placeholders = append(placeholders, "?")
			serverArgs = append(serverArgs, name)
		}
		if len(placeholders) > 0 {
			// 使用 COALESCE(server,'') 避免 SQLite 在无 ANALYZE 统计信息时误选低选择性 ix_mediaserveritem_server_library (server=?) 全扫单服全部条目；
			// serverArgs 均已过滤空串，与 server IN (...) 语义完全等价。
			serverCond = ` AND COALESCE(server,'') IN (` + strings.Join(placeholders, ",") + `)`
		}
	}

	queryRows := func(where string, args ...any) (bool, error) {
		sqlText := `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),'') FROM mediaserveritem WHERE ` + typeCond + serverCond + ` AND ` + where
		fullArgs := make([]any, 0, len(serverArgs)+len(args))
		fullArgs = append(fullArgs, serverArgs...)
		fullArgs = append(fullArgs, args...)
		rows, err := d.Query(ctx, sqlText, fullArgs...)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var itType, seasonRaw string
			if serr := rows.Scan(&itType, &seasonRaw); serr != nil {
				continue
			}
			found = true
			out.HasRows = true
			if mtype == domain.MediaTypeMovie {
				out.MovieExists = true
				continue
			}
			if parsed := parseSeasonInfoJSON(seasonRaw); len(parsed) > 0 {
				mergeIntSliceMap(out.SeasonEpisodes, parsed)
			}
		}
		return found, rows.Err()
	}

	if tmdbID > 0 {
		if found, err := queryRows(`tmdbid = ?`, tmdbID); err != nil {
			return out, err
		} else if found {
			return out, nil
		}
	}
	if imdbID != "" {
		if found, err := queryRows(`LOWER(COALESCE(imdbid,'')) = ?`, strings.ToLower(imdbID)); err != nil {
			return out, err
		} else if found {
			return out, nil
		}
	}
	if extSource == "tvdb" && extID != "" {
		if found, err := queryRows(`LOWER(COALESCE(CAST(tvdbid AS TEXT),'')) = ?`, strings.ToLower(extID)); err != nil {
			return out, err
		} else if found {
			return out, nil
		}
	}
	// 非 TMDB/IMDb/TVDB 外部身份（如 douban/bangumi/anilist）：优先从 mediaserveritem.note.ext_ids 精确命中（支持无标题查询）
	if extSource != "" && extID != "" && extSource != "tvdb" {
		likePattern := "%" + escapeSQLLikeBang(strings.ToLower(extID)) + "%"
		sqlText := `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),''), COALESCE(CAST(note AS TEXT),'')
			FROM mediaserveritem
			WHERE ` + typeCond + serverCond + ` AND LOWER(COALESCE(CAST(note AS TEXT),'')) LIKE '%ext_ids%' AND LOWER(COALESCE(CAST(note AS TEXT),'')) LIKE ? ESCAPE '!'`
		fullArgs := make([]any, 0, len(serverArgs)+1)
		fullArgs = append(fullArgs, serverArgs...)
		fullArgs = append(fullArgs, likePattern)
		rows, err := d.Query(ctx, sqlText, fullArgs...)
		if err != nil {
			return out, err
		}
		foundExt := false
		for rows.Next() {
			var itType, seasonRaw, noteRaw string
			if serr := rows.Scan(&itType, &seasonRaw, &noteRaw); serr != nil {
				continue
			}
			extIDs := parseExternalIDsFromNoteJSON(noteRaw)
			if v, ok := extIDs[extSource]; !ok || !strings.EqualFold(v, extID) {
				continue
			}
			foundExt = true
			out.HasRows = true
			if mtype == domain.MediaTypeMovie {
				out.MovieExists = true
				continue
			}
			if parsed := parseSeasonInfoJSON(seasonRaw); len(parsed) > 0 {
				mergeIntSliceMap(out.SeasonEpisodes, parsed)
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return out, rowsErr
		}
		if foundExt {
			return out, nil
		}
	}
	if tmdbID <= 0 && title != "" {
		var (
			where string
			args  []any
		)
		if len(year) >= 4 {
			where = `LOWER(COALESCE(title,'')) = LOWER(?) AND COALESCE(year,'') = ?`
			args = []any{title, year[:4]}
		} else {
			where = `LOWER(COALESCE(title,'')) = LOWER(?)`
			args = []any{title}
		}
		sqlText := `SELECT COALESCE(item_type,''), COALESCE(CAST(seasoninfo AS TEXT),''), COALESCE(tmdbid,0), COALESCE(imdbid,''), COALESCE(CAST(tvdbid AS TEXT),''), COALESCE(CAST(note AS TEXT),'')
			FROM mediaserveritem WHERE ` + typeCond + serverCond + ` AND ` + where
		fullArgs := make([]any, 0, len(serverArgs)+len(args))
		fullArgs = append(fullArgs, serverArgs...)
		fullArgs = append(fullArgs, args...)
		rows, err := d.Query(ctx, sqlText, fullArgs...)
		if err != nil {
			return out, err
		}
		defer rows.Close()

		type snapshotRow struct {
			seasonRaw string
			tmdbID    int
			imdbID    string
			tvdbID    string
			extIDs    map[string]string
		}
		var (
			exactExtRows []snapshotRow
			fallbackRows []snapshotRow
		)
		for rows.Next() {
			var (
				itType, seasonRaw, rowIMDB, rowTVDB, noteRaw string
				rowTMDB                                      int
			)
			if serr := rows.Scan(&itType, &seasonRaw, &rowTMDB, &rowIMDB, &rowTVDB, &noteRaw); serr != nil {
				continue
			}
			sr := snapshotRow{
				seasonRaw: seasonRaw,
				tmdbID:    rowTMDB,
				imdbID:    strings.TrimSpace(rowIMDB),
				tvdbID:    strings.TrimSpace(rowTVDB),
				extIDs:    parseExternalIDsFromNoteJSON(noteRaw),
			}
			if extSource != "" && extID != "" {
				if v, ok := sr.extIDs[extSource]; ok && strings.EqualFold(v, extID) {
					exactExtRows = append(exactExtRows, sr)
					continue
				}
				// 防串台保护：携带非 TMDB/IMDb 明确外部身份且未精确命中该身份时，
				// 跳过已绑定任意权威外部 ID（tmdbid/imdbid/tvdbid/其他 ext_ids）的同名异作品。
				if sr.tmdbID > 0 || sr.imdbID != "" || sr.tvdbID != "" || len(sr.extIDs) > 0 {
					continue
				}
			}
			fallbackRows = append(fallbackRows, sr)
		}
		if err := rows.Err(); err != nil {
			return out, err
		}
		chosen := fallbackRows
		if len(exactExtRows) > 0 {
			chosen = exactExtRows
		}
		for _, sr := range chosen {
			out.HasRows = true
			if mtype == domain.MediaTypeMovie {
				out.MovieExists = true
				continue
			}
			if parsed := parseSeasonInfoJSON(sr.seasonRaw); len(parsed) > 0 {
				mergeIntSliceMap(out.SeasonEpisodes, parsed)
			}
		}
	}
	return out, nil
}

// MediaServerSeriesSnapshotRow 描述 mediaserveritem 中单部剧集的季集与增量指纹快照。
type MediaServerSeriesSnapshotRow struct {
	SeasonInfo      map[int][]int
	SyncFingerprint string
}

// QueryMediaServerSeriesSnapshots 查询指定媒体服务器已落库的剧集 item_id -> (seasoninfo, sync_fp) 映射，
// 供进程重启后从本地 mediaserveritem 重建增量同步基线，避免重启后必退化为全量拉取全部剧集。
func (d *DB) QueryMediaServerSeriesSnapshots(ctx context.Context, serverName string) (map[string]MediaServerSeriesSnapshotRow, error) {
	out := make(map[string]MediaServerSeriesSnapshotRow)
	srv := strings.TrimSpace(serverName)
	if d == nil || srv == "" {
		return out, nil
	}
	rows, err := d.Query(ctx,
		`SELECT COALESCE(item_id,''), COALESCE(CAST(seasoninfo AS TEXT),''), COALESCE(CAST(note AS TEXT),'')
		 FROM mediaserveritem
		 WHERE server = ? AND item_type IN ('电视剧','Series','TV','tv','show')`,
		srv,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var itemID, seasonRaw, noteRaw string
		if serr := rows.Scan(&itemID, &seasonRaw, &noteRaw); serr != nil {
			continue
		}
		itemID = strings.TrimSpace(itemID)
		if itemID == "" {
			continue
		}
		if parsed := parseSeasonInfoJSON(seasonRaw); len(parsed) > 0 {
			out[itemID] = MediaServerSeriesSnapshotRow{
				SeasonInfo:      parsed,
				SyncFingerprint: parseSyncFingerprintFromNoteJSON(noteRaw),
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func parseSyncFingerprintFromNoteJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" || !strings.Contains(trimmed, `"sync_fp"`) {
		return ""
	}
	var doc struct {
		SyncFP string `json:"sync_fp"`
	}
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.SyncFP)
}

// QueryMediaServerSeriesSeasons 查询指定媒体服务器已落库的剧集 item_id -> seasoninfo 映射，
// 供增量全库同步复用未变化剧集的季集信息。
func (d *DB) QueryMediaServerSeriesSeasons(ctx context.Context, serverName string) (map[string]map[int][]int, error) {
	out := make(map[string]map[int][]int)
	srv := strings.TrimSpace(serverName)
	if d == nil || srv == "" {
		return out, nil
	}
	rows, err := d.Query(ctx,
		`SELECT COALESCE(item_id,''), COALESCE(CAST(seasoninfo AS TEXT),'')
		 FROM mediaserveritem
		 WHERE server = ? AND item_type IN ('电视剧','Series','TV','tv','show')`,
		srv,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var itemID, seasonRaw string
		if serr := rows.Scan(&itemID, &seasonRaw); serr != nil {
			continue
		}
		itemID = strings.TrimSpace(itemID)
		if itemID == "" {
			continue
		}
		if parsed := parseSeasonInfoJSON(seasonRaw); len(parsed) > 0 {
			out[itemID] = parsed
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

var (
	reTransferSeasonNum         = regexp.MustCompile(`(?i)S(\d{1,3})`)
	reTransferEpisodeNum        = regexp.MustCompile(`(?i)E(\d{1,4})(?:\s*-\s*E?(\d{1,4}))?`)
	reTransferSEAnchor          = regexp.MustCompile(`(?i)(?:^|[\s.\-_\[【(（])S\d{1,4}[\s._\-]?EP?\d{1,4}(?:[\s._\-]*E?\d{1,4})*`)
	reTransferAtSubGroup        = regexp.MustCompile(`(?:[^\s.\-\[\]()【】（）/\\@]+@)+[^\s.\-\[\]()【】（）/\\@]+`)
	reTransferBracketTag        = regexp.MustCompile(`\[([^\[\]/\\]{1,32})\]`)
	reTransferENHighConfVariant = regexp.MustCompile(`(?i)(?:^|[\s.\-_\[【(（])(?:Extra[\s._\-]+Version|Plus[\s._\-]+Version|Pure[\s._\-]+Version|Advanced[\s._\-]+Bonus[\s._\-]+Scene|Viewing[\s._\-]+Room|Backstage[\s._\-]+Tour|First[\s._\-]+Look|Side[\s._\-]+Story|Behind[\s._\-]+the[\s._\-]+Scenes|Making[\s._\-]+Of|Bonus[\s._\-]+Disc|Warm[\s._\-]?Up|Immersive|Gathering|Preview|Benefit|Bonus|Extra|Uncut|Plus|Pure|Vlog|Backstage|Fancam|Special|Pilot|Egg|Eggs|Compilation|Highlights|Highlight|Planning|Essence|Opening|Peek|Podcast|Documentary|Handpick|VIP|SVIP)\d{0,2}(?:$|[\s.\-_\]】)）])`)
	reTransferPlusFalsePre      = regexp.MustCompile(`(?i)(?:HDR10|Digital|Disney|Apple[\s._\-]?TV|Paramount|Discovery|AMC|MGM|ESPN|MAX|Presents|Peacock|Bet|Starz|Canal|Crunchyroll|YouTube|Google|Prime|Dolby)$`)
	reTransferPureFalsePre      = regexp.MustCompile(`(?:广告|头尾|片尾|片头|无广)$`)
	reTransferZHVariant         = regexp.MustCompile(`(?i)(特别加更|会员\s*Plus\s*版?|加更版?|加时版?|加码|会员精选|会员版|VIP版|抢先逛|抢[鲜先]版?|超前营业|超前营夜|超前彩蛋|超前探班|超前企划|超长营业|舞台纯享版?|纯享版?|直拍|沉浸版|歌手集结|预热直播|观演区|陪看|福利篇|特别企划|重制企划|精编版?|精剪版?|精华版?|特辑|一口气|先导片|花絮|番外|未播|彩蛋|全纪实|全纪录|长播客)`)
	transferBracketCompactSep   = regexp.MustCompile(`[\s._\-]+`)
	transferKnownBracketVar     = map[string]struct{}{
		"plus": {}, "plusversion": {}, "extraversion": {}, "vip": {}, "svip": {}, "member": {},
		"preview": {}, "advancedbonusscene": {}, "coming": {}, "opening": {}, "open": {}, "peek": {},
		"firstlook": {}, "pure": {}, "pureversion": {}, "fancam": {}, "extra": {}, "bonusdisc": {},
		"sidestory": {}, "bonus": {}, "egg": {}, "eggs": {}, "behindthescenes": {}, "backstagetour": {},
		"backstage": {}, "makingof": {}, "special": {}, "planning": {}, "program": {}, "binge": {},
		"compilation": {}, "highlights": {}, "highlight": {}, "essence": {}, "immersive": {},
		"viewingroom": {}, "watch": {}, "warmup": {}, "gathering": {}, "benefit": {}, "uncut": {},
		"pilot": {}, "prologue": {}, "vlog": {}, "diary": {}, "podcast": {}, "documentary": {},
		"record": {}, "moments": {}, "handpick": {}, "broadcast": {}, "tape": {}, "live": {},
	}
)

// isTransferDerivativeVariantPath 轻量判定整理记录的 dest/src 文件名是否带有衍生变体标记（L1 零跨层依赖）。
// 仅检查季集锚点 SxxExx 之后的尾段，防止剧名自带变体词（如 "Pure Love - S01E02"）或技术标签误伤。
func isTransferDerivativeVariantPath(rawPath string) bool {
	base := rawPath
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return false
	}
	stem := base
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		ext := strings.ToLower(base[dot:])
		switch ext {
		case ".mkv", ".mp4", ".ts", ".m2ts", ".avi", ".mov", ".wmv", ".flv", ".webm", ".strm", ".iso", ".rmvb":
			stem = base[:dot]
		}
	}
	seLoc := reTransferSEAnchor.FindStringIndex(stem)
	if seLoc == nil || seLoc[1] >= len(stem) {
		return false
	}
	nextCh := stem[seLoc[1]]
	if nextCh >= '0' && nextCh <= '9' {
		return false
	}
	tail := stem[seLoc[1]:]
	if strings.ContainsRune(tail, '@') {
		tail = reTransferAtSubGroup.ReplaceAllString(tail, " ")
	}
	if loc := reTransferZHVariant.FindStringIndex(tail); loc != nil {
		if !(strings.Contains(tail[loc[0]:loc[1]], "纯享") && reTransferPureFalsePre.MatchString(tail[:loc[0]])) {
			return true
		}
	}
	for _, m := range reTransferBracketTag.FindAllStringSubmatch(tail, -1) {
		if len(m) < 2 {
			continue
		}
		compact := strings.ToLower(transferBracketCompactSep.ReplaceAllString(strings.TrimSpace(m[1]), ""))
		if _, ok := transferKnownBracketVar[compact]; ok {
			return true
		}
	}
	for _, loc := range reTransferENHighConfVariant.FindAllStringIndex(tail, -1) {
		seg := strings.ToLower(tail[loc[0]:loc[1]])
		if strings.Contains(seg, "plus") {
			pre := tail[:loc[0]]
			if len(pre) > 24 {
				pre = pre[len(pre)-24:]
			}
			if reTransferPlusFalsePre.MatchString(strings.TrimRight(pre, " ._-")) {
				continue
			}
		}
		return true
	}
	return false
}

// buildTransferExternalIdentitySQLCondition 构造 transferhistory 中外部媒体身份（douban/bangumi/anilist/tvdb/imdb/动态来源）的跨方言强类型 SQL 过滤条件。
func buildTransferExternalIdentitySQLCondition(extSource, extID string) (string, []any) {
	src, id := normalizeDBExternalMediaIdentity(extSource, extID)
	if src == "" || id == "" {
		return "", nil
	}
	lowerID := strings.ToLower(id)
	prefixedID := src + ":" + lowerID
	parts := []string{`(LOWER(COALESCE(media_source,'')) = ? AND LOWER(COALESCE(media_id,'')) IN (?, ?))`}
	args := []any{src, lowerID, prefixedID}

	switch src {
	case "douban":
		parts = append(parts, `LOWER(COALESCE(doubanid,'')) = ?`)
		args = append(args, lowerID)
	case "imdb":
		parts = append(parts, `LOWER(COALESCE(imdbid,'')) = ?`)
		args = append(args, lowerID)
	case "bangumi":
		if n, err := strconv.Atoi(id); err == nil && n > 0 {
			parts = append(parts, `bangumiid = ?`)
			args = append(args, n)
		}
	case "anilist":
		if n, err := strconv.Atoi(id); err == nil && n > 0 {
			parts = append(parts, `anilistid = ?`)
			args = append(args, n)
		}
	case "tvdb":
		if n, err := strconv.Atoi(id); err == nil && n > 0 {
			parts = append(parts, `tvdbid = ?`)
			args = append(args, n)
		}
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// LookupTransferHistoryStandardIDs 从本地 transferhistory 检索外部身份（douban/bangumi/anilist/tvdb 等）最近关联的标准 TMDB/IMDb ID（零外网开销）。
func (d *DB) LookupTransferHistoryStandardIDs(
	ctx context.Context,
	mtype domain.MediaType,
	extSource string,
	extID string,
) (int, string, error) {
	if d == nil {
		return 0, "", nil
	}
	idCond, idArgs := buildTransferExternalIdentitySQLCondition(extSource, extID)
	if idCond == "" {
		return 0, "", nil
	}
	typeCond, typeArgs := mediaTypeSQLCondition("type", mtype)
	q := `SELECT COALESCE(tmdbid,0), COALESCE(imdbid,'') FROM transferhistory
		WHERE ` + idCond + ` AND ` + typeCond + ` AND (COALESCE(tmdbid,0) > 0 OR COALESCE(imdbid,'') != '')
		ORDER BY id DESC LIMIT 1`
	args := make([]any, 0, len(idArgs)+len(typeArgs))
	args = append(args, idArgs...)
	args = append(args, typeArgs...)
	var (
		tmdbID int
		imdbID string
	)
	err := d.QueryRow(ctx, q, args...).Scan(&tmdbID, &imdbID)
	if err != nil {
		return 0, "", nil
	}
	return tmdbID, strings.TrimSpace(imdbID), nil
}

// QueryRecentTransferPresenceByIdentity 按 TMDBID / IMDbID / 外部身份查询指定时间窗内已成功整理入库的记录。
func (d *DB) QueryRecentTransferPresenceByIdentity(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	extSource string,
	extID string,
	since time.Time,
) (MediaServerPresenceResult, error) {
	out := MediaServerPresenceResult{SeasonEpisodes: make(map[int][]int)}
	if d == nil {
		return out, nil
	}
	if tmdbID > 0 {
		return d.QueryRecentTransferPresence(ctx, mtype, tmdbID, since)
	}
	var (
		idParts []string
		idArgs  []any
	)
	if iid := strings.TrimSpace(imdbID); iid != "" {
		idParts = append(idParts, `LOWER(COALESCE(imdbid,'')) = ?`)
		idArgs = append(idArgs, strings.ToLower(iid))
	}
	if extCond, extArgs := buildTransferExternalIdentitySQLCondition(extSource, extID); extCond != "" {
		idParts = append(idParts, extCond)
		idArgs = append(idArgs, extArgs...)
	}
	if len(idParts) == 0 {
		return out, nil
	}
	sinceStr := since.Format("2006-01-02 15:04:05")
	typeCond, typeArgs := mediaTypeSQLCondition("type", mtype)
	q := `SELECT COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(dest,''), COALESCE(src,'') FROM transferhistory
		WHERE status = ? AND (` + strings.Join(idParts, " OR ") + `) AND ` + typeCond + ` AND date >= ?`
	queryArgs := make([]any, 0, 2+len(idArgs)+len(typeArgs))
	queryArgs = append(queryArgs, true)
	queryArgs = append(queryArgs, idArgs...)
	queryArgs = append(queryArgs, typeArgs...)
	queryArgs = append(queryArgs, sinceStr)
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var sRaw, eRaw, destRaw, srcRaw string
		if serr := rows.Scan(&sRaw, &eRaw, &destRaw, &srcRaw); serr != nil {
			continue
		}
		if mtype == domain.MediaTypeMovie {
			out.HasRows = true
			out.MovieExists = true
			continue
		}
		if isTransferDerivativeVariantPath(destRaw) || isTransferDerivativeVariantPath(srcRaw) {
			continue
		}
		out.HasRows = true
		season := 1
		if sm := reTransferSeasonNum.FindStringSubmatch(sRaw); len(sm) >= 2 {
			if v, cerr := strconv.Atoi(sm[1]); cerr == nil && v >= 0 {
				season = v
			}
		}
		matches := reTransferEpisodeNum.FindAllStringSubmatch(eRaw, -1)
		var eps []int
		for _, em := range matches {
			startEp, cerr1 := strconv.Atoi(em[1])
			if cerr1 != nil || startEp <= 0 {
				continue
			}
			endEp := startEp
			if len(em) >= 3 && em[2] != "" {
				if v2, cerr2 := strconv.Atoi(em[2]); cerr2 == nil && v2 >= startEp && v2-startEp <= 500 {
					endEp = v2
				}
			}
			for ep := startEp; ep <= endEp; ep++ {
				eps = append(eps, ep)
			}
		}
		if len(eps) > 0 {
			mergeIntSliceMap(out.SeasonEpisodes, map[int][]int{season: eps})
		}
	}
	return out, rows.Err()
}

// QueryRecentTransferPresence 查询指定时间窗内已成功整理入库的记录（防止刚入库 Emby 尚未扫库时触发重复下载）。
// 电视剧场景下排除 Pure/Plus/Special 等衍生变体记录，避免变体先入库时误判正片已入库。
func (d *DB) QueryRecentTransferPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	since time.Time,
) (MediaServerPresenceResult, error) {
	out := MediaServerPresenceResult{SeasonEpisodes: make(map[int][]int)}
	if d == nil || tmdbID <= 0 {
		return out, nil
	}
	sinceStr := since.Format("2006-01-02 15:04:05")
	typeCond, typeArgs := mediaTypeSQLCondition("type", mtype)
	q := `SELECT COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(dest,''), COALESCE(src,'') FROM transferhistory
		WHERE status = ? AND tmdbid = ? AND ` + typeCond + ` AND date >= ?`
	queryArgs := make([]any, 0, 3+len(typeArgs))
	queryArgs = append(queryArgs, true, tmdbID)
	queryArgs = append(queryArgs, typeArgs...)
	queryArgs = append(queryArgs, sinceStr)
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var sRaw, eRaw, destRaw, srcRaw string
		if serr := rows.Scan(&sRaw, &eRaw, &destRaw, &srcRaw); serr != nil {
			continue
		}
		if mtype == domain.MediaTypeMovie {
			out.HasRows = true
			out.MovieExists = true
			continue
		}
		if isTransferDerivativeVariantPath(destRaw) || isTransferDerivativeVariantPath(srcRaw) {
			continue
		}
		out.HasRows = true
		season := 1
		if sm := reTransferSeasonNum.FindStringSubmatch(sRaw); len(sm) >= 2 {
			if v, cerr := strconv.Atoi(sm[1]); cerr == nil && v >= 0 {
				season = v
			}
		}
		matches := reTransferEpisodeNum.FindAllStringSubmatch(eRaw, -1)
		var eps []int
		for _, em := range matches {
			startEp, cerr1 := strconv.Atoi(em[1])
			if cerr1 != nil || startEp <= 0 {
				continue
			}
			endEp := startEp
			if len(em) >= 3 && em[2] != "" {
				if v2, cerr2 := strconv.Atoi(em[2]); cerr2 == nil && v2 >= startEp && v2-startEp <= 500 {
					endEp = v2
				}
			}
			for ep := startEp; ep <= endEp; ep++ {
				eps = append(eps, ep)
			}
		}
		if len(eps) > 0 {
			mergeIntSliceMap(out.SeasonEpisodes, map[int][]int{season: eps})
		}
	}
	return out, rows.Err()
}

// QueryAnySuccessfulTransferPresence 不限时间窗查询 transferhistory 中该作品是否曾经成功整理入库
// （仅当实时媒体服务器不可达且 mediaserveritem 快照未命中时作为辅助防重兜底）。
func (d *DB) QueryAnySuccessfulTransferPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
) (MediaServerPresenceResult, error) {
	out := MediaServerPresenceResult{SeasonEpisodes: make(map[int][]int)}
	if d == nil || tmdbID <= 0 {
		return out, nil
	}
	typeCond, typeArgs := mediaTypeSQLCondition("type", mtype)
	q := `SELECT COALESCE(seasons,''), COALESCE(episodes,'') FROM transferhistory
		WHERE status = ? AND tmdbid = ? AND ` + typeCond
	queryArgs := make([]any, 0, 2+len(typeArgs))
	queryArgs = append(queryArgs, true, tmdbID)
	queryArgs = append(queryArgs, typeArgs...)
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var sRaw, eRaw string
		if serr := rows.Scan(&sRaw, &eRaw); serr != nil {
			continue
		}
		out.HasRows = true
		if mtype == domain.MediaTypeMovie {
			out.MovieExists = true
			continue
		}
		season := 1
		if sm := reTransferSeasonNum.FindStringSubmatch(sRaw); len(sm) >= 2 {
			if v, cerr := strconv.Atoi(sm[1]); cerr == nil && v >= 0 {
				season = v
			}
		}
		matches := reTransferEpisodeNum.FindAllStringSubmatch(eRaw, -1)
		var eps []int
		for _, em := range matches {
			startEp, cerr1 := strconv.Atoi(em[1])
			if cerr1 != nil || startEp <= 0 {
				continue
			}
			endEp := startEp
			if len(em) >= 3 && em[2] != "" {
				if v2, cerr2 := strconv.Atoi(em[2]); cerr2 == nil && v2 >= startEp && v2-startEp <= 500 {
					endEp = v2
				}
			}
			for ep := startEp; ep <= endEp; ep++ {
				eps = append(eps, ep)
			}
		}
		if len(eps) > 0 {
			mergeIntSliceMap(out.SeasonEpisodes, map[int][]int{season: eps})
		}
	}
	return out, rows.Err()
}

// QueryVerifiedTransferPresence 不限时间窗查询 transferhistory 中已成功整理入库且目标仍有效的记录
// （本地目标校验磁盘文件存在，云端目标信任成功记录；电视剧场景排除衍生变体），用于无实时媒体服务器时的订阅进度重算。
func (d *DB) QueryVerifiedTransferPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
) (MediaServerPresenceResult, error) {
	return d.queryVerifiedTransferPresence(ctx, mtype, tmdbID, true)
}

// QueryVerifiedLocalTransferPresence 仅查询本地目标磁盘文件仍物理存在的成功整理记录（排除衍生变体），
// 用于实时媒体服务器在线时的辅助对齐，避免已删除的云盘文件被旧整理历史复活。
func (d *DB) QueryVerifiedLocalTransferPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
) (MediaServerPresenceResult, error) {
	return d.queryVerifiedTransferPresence(ctx, mtype, tmdbID, false)
}

func (d *DB) queryVerifiedTransferPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	includeCloud bool,
) (MediaServerPresenceResult, error) {
	out := MediaServerPresenceResult{SeasonEpisodes: make(map[int][]int)}
	if d == nil || tmdbID <= 0 {
		return out, nil
	}
	typeCond, typeArgs := mediaTypeSQLCondition("type", mtype)
	q := `SELECT COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(dest_storage,'local'), COALESCE(dest,''), COALESCE(src,'')
		FROM transferhistory
		WHERE status = ? AND tmdbid = ? AND ` + typeCond
	queryArgs := make([]any, 0, 2+len(typeArgs))
	queryArgs = append(queryArgs, true, tmdbID)
	queryArgs = append(queryArgs, typeArgs...)
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return out, err
	}
	type transferRow struct {
		sRaw, eRaw, destStorage, destPath, srcPath string
	}
	var scanned []transferRow
	for rows.Next() {
		var r transferRow
		if serr := rows.Scan(&r.sRaw, &r.eRaw, &r.destStorage, &r.destPath, &r.srcPath); serr != nil {
			continue
		}
		scanned = append(scanned, r)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return out, rowsErr
	}

	// 先关闭 DB 游标再执行磁盘 os.Stat，避免在慢速 SMB/NFS/FUSE 挂载上长时间占住 SQLite/PG 连接
	for _, r := range scanned {
		stor := strings.ToLower(strings.TrimSpace(r.destStorage))
		isLocal := stor == "" || stor == "local" || stor == "本地"
		if isLocal {
			cleanDest := strings.TrimSpace(r.destPath)
			if cleanDest == "" {
				continue
			}
			// 实时媒体服在线（!includeCloud）时跳过本地 .strm 占位文件，避免已从云盘/Emby 删片的孤立 .strm 复活旧进度
			if !includeCloud && strings.HasSuffix(strings.ToLower(cleanDest), ".strm") {
				continue
			}
			if _, statErr := os.Stat(cleanDest); statErr != nil {
				continue
			}
		} else if !includeCloud {
			continue
		}
		if mtype == domain.MediaTypeMovie {
			out.HasRows = true
			out.MovieExists = true
			continue
		}
		if isTransferDerivativeVariantPath(r.destPath) || isTransferDerivativeVariantPath(r.srcPath) {
			continue
		}
		out.HasRows = true
		season := 1
		if sm := reTransferSeasonNum.FindStringSubmatch(r.sRaw); len(sm) >= 2 {
			if v, cerr := strconv.Atoi(sm[1]); cerr == nil && v >= 0 {
				season = v
			}
		}
		matches := reTransferEpisodeNum.FindAllStringSubmatch(r.eRaw, -1)
		var eps []int
		for _, em := range matches {
			startEp, cerr1 := strconv.Atoi(em[1])
			if cerr1 != nil || startEp <= 0 {
				continue
			}
			endEp := startEp
			if len(em) >= 3 && em[2] != "" {
				if v2, cerr2 := strconv.Atoi(em[2]); cerr2 == nil && v2 >= startEp && v2-startEp <= 500 {
					endEp = v2
				}
			}
			for ep := startEp; ep <= endEp; ep++ {
				eps = append(eps, ep)
			}
		}
		if len(eps) > 0 {
			mergeIntSliceMap(out.SeasonEpisodes, map[int][]int{season: eps})
		}
	}
	return out, nil
}

// isPGMediaServerTVDBInteger 探测 PostgreSQL 下 mediaserveritem.tvdbid 是否为存量 Python 遗留的整型列。
// 仅在查询成功后写入无锁三态缓存（0=未知，1=非整型，2=整型），避免瞬态查询失败锁死错误结果。
func (d *DB) isPGMediaServerTVDBInteger(ctx context.Context) bool {
	if d == nil || d.Dialect != DialectPostgres {
		return false
	}
	switch d.pgTVDBIsIntState.Load() {
	case 1:
		return false
	case 2:
		return true
	}
	var dataType string
	err := d.QueryRow(
		ctx,
		`SELECT COALESCE(data_type, '')
		 FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'mediaserveritem'
		   AND column_name = 'tvdbid'
		 LIMIT 1`,
	).Scan(&dataType)
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "integer", "bigint", "smallint":
		d.pgTVDBIsIntState.Store(2)
		return true
	default:
		d.pgTVDBIsIntState.Store(1)
		return false
	}
}

// UpsertMediaServerItems 将媒体服务器条目按每批 200 行 multi-row 批量安全 upsert 至 mediaserveritem，
// 并带变更保护（PG: IS DISTINCT FROM / SQLite: IS NOT），零变更条目零 WAL 写放大、零死元组。
func (d *DB) UpsertMediaServerItems(ctx context.Context, items []MediaServerItemRow) error {
	if d == nil || len(items) == 0 {
		return nil
	}
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	// 过滤有效条目并去重 (server, item_id)，避免同批 multi-row INSERT 触发 PG "ON CONFLICT DO UPDATE command cannot affect row a second time"
	valid := make([]MediaServerItemRow, 0, len(items))
	idxByKey := make(map[string]int, len(items))
	for _, it := range items {
		srv := strings.TrimSpace(it.Server)
		iid := strings.TrimSpace(it.ItemID)
		if srv == "" || iid == "" {
			continue
		}
		key := srv + "\x00" + iid
		if prevIdx, exists := idxByKey[key]; exists {
			if len(it.SeasonInfo) == 0 && len(valid[prevIdx].SeasonInfo) > 0 {
				it.SeasonInfo = valid[prevIdx].SeasonInfo
			}
			if normalizeMediaServerNoteJSON(it.Note) == "{}" && normalizeMediaServerNoteJSON(valid[prevIdx].Note) != "{}" {
				it.Note = valid[prevIdx].Note
			}
			valid[prevIdx] = it
		} else {
			idxByKey[key] = len(valid)
			valid = append(valid, it)
		}
	}
	if len(valid) == 0 {
		return nil
	}

	diffCond := `mediaserveritem.library IS NOT excluded.library
		OR mediaserveritem.item_type IS NOT excluded.item_type
		OR mediaserveritem.title IS NOT excluded.title
		OR mediaserveritem.original_title IS NOT excluded.original_title
		OR mediaserveritem.year IS NOT excluded.year
		OR (excluded.tmdbid IS NOT NULL AND mediaserveritem.tmdbid IS NOT excluded.tmdbid)
		OR (COALESCE(excluded.imdbid, '') != '' AND mediaserveritem.imdbid IS NOT excluded.imdbid)
		OR (COALESCE(excluded.tvdbid, '') != '' AND mediaserveritem.tvdbid IS NOT excluded.tvdbid)
		OR mediaserveritem.path IS NOT excluded.path
		OR (excluded.seasoninfo NOT IN ('', '{}') AND mediaserveritem.seasoninfo IS NOT excluded.seasoninfo)
		OR (excluded.note NOT IN ('', '{}') AND mediaserveritem.note IS NOT excluded.note)`
	seasonUpdateExpr := `CASE
			WHEN excluded.seasoninfo IN ('', '{}') AND COALESCE(mediaserveritem.seasoninfo, '') NOT IN ('', '{}', 'null')
			THEN mediaserveritem.seasoninfo
			ELSE excluded.seasoninfo
		END`
	noteUpdateExpr := `CASE
			WHEN excluded.note IN ('', '{}') AND COALESCE(mediaserveritem.note, '') NOT IN ('', '{}', 'null')
			THEN mediaserveritem.note
			ELSE excluded.note
		END`
	if d.Dialect == DialectPostgres {
		diffCond = `mediaserveritem.library IS DISTINCT FROM excluded.library
		OR mediaserveritem.item_type IS DISTINCT FROM excluded.item_type
		OR mediaserveritem.title IS DISTINCT FROM excluded.title
		OR mediaserveritem.original_title IS DISTINCT FROM excluded.original_title
		OR mediaserveritem.year IS DISTINCT FROM excluded.year
		OR (excluded.tmdbid IS NOT NULL AND mediaserveritem.tmdbid IS DISTINCT FROM excluded.tmdbid)
		OR (COALESCE(excluded.imdbid, '') != '' AND mediaserveritem.imdbid IS DISTINCT FROM excluded.imdbid)
		OR (COALESCE(CAST(excluded.tvdbid AS TEXT), '') != '' AND mediaserveritem.tvdbid IS DISTINCT FROM excluded.tvdbid)
		OR mediaserveritem.path IS DISTINCT FROM excluded.path
		OR (excluded.seasoninfo::text NOT IN ('', '{}') AND mediaserveritem.seasoninfo::text IS DISTINCT FROM excluded.seasoninfo::text)
		OR (excluded.note::text NOT IN ('', '{}') AND mediaserveritem.note::text IS DISTINCT FROM excluded.note::text)`
		seasonUpdateExpr = `CASE
			WHEN excluded.seasoninfo::text IN ('', '{}') AND COALESCE(mediaserveritem.seasoninfo::text, '') NOT IN ('', '{}', 'null')
			THEN mediaserveritem.seasoninfo
			ELSE excluded.seasoninfo
		END`
		noteUpdateExpr = `CASE
			WHEN excluded.note::text IN ('', '{}') AND COALESCE(mediaserveritem.note::text, '') NOT IN ('', '{}', 'null')
			THEN mediaserveritem.note
			ELSE excluded.note
		END`
	}

	pgTVDBInt := d.isPGMediaServerTVDBInteger(ctx)
	const batchSize = 200
	return d.WithTx(ctx, func(tx *Tx) error {
		for start := 0; start < len(valid); start += batchSize {
			end := start + batchSize
			if end > len(valid) {
				end = len(valid)
			}
			chunk := valid[start:end]
			placeholders := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)*14)
			for i, it := range chunk {
				placeholders[i] = "(?,?,?,?,?,?,?,?,?,?,?,?,?,?)"
				seasonJSON := "{}"
				if len(it.SeasonInfo) > 0 {
					m := make(map[string][]int, len(it.SeasonInfo))
					for s, eps := range it.SeasonInfo {
						m[strconv.Itoa(s)] = eps
					}
					if raw, err := json.Marshal(m); err == nil {
						seasonJSON = string(raw)
					}
				}
				var tmdbArg any
				if it.TMDBID > 0 {
					tmdbArg = it.TMDBID
				}
				var tvdbArg any
				if tv := strings.TrimSpace(it.TVDBID); tv != "" {
					if pgTVDBInt {
						// 兼容存量 Python PG17 库 mediaserveritem.tvdbid 为 INTEGER 列，避免非数字/空字符串触发 SQLSTATE 22P02
						if n, nerr := strconv.Atoi(tv); nerr == nil && n > 0 {
							tvdbArg = n
						}
					} else {
						// mediaserveritem.tvdbid 建表为 VARCHAR 字符串列，统一按 string 绑定保留数字与非数字 ID
						tvdbArg = tv
					}
				}
				modDate := strings.TrimSpace(it.LstModDate)
				if modDate == "" {
					modDate = nowStr
				}
				noteJSON := normalizeMediaServerNoteJSON(it.Note)
				args = append(args,
					strings.TrimSpace(it.Server),
					strings.TrimSpace(it.Library),
					strings.TrimSpace(it.ItemID),
					strings.TrimSpace(it.ItemType),
					strings.TrimSpace(it.Title),
					strings.TrimSpace(it.OriginalTitle),
					strings.TrimSpace(it.Year),
					tmdbArg,
					strings.ToLower(strings.TrimSpace(it.IMDBID)),
					tvdbArg,
					strings.TrimSpace(it.Path),
					seasonJSON,
					noteJSON,
					modDate,
				)
			}
			q := `INSERT INTO mediaserveritem (
				server, library, item_id, item_type, title, original_title, year,
				tmdbid, imdbid, tvdbid, path, seasoninfo, note, lst_mod_date
			) VALUES ` + strings.Join(placeholders, ",") + `
			ON CONFLICT (server, item_id) DO UPDATE SET
				library = excluded.library,
				item_type = excluded.item_type,
				title = excluded.title,
				original_title = excluded.original_title,
				year = excluded.year,
				tmdbid = COALESCE(excluded.tmdbid, mediaserveritem.tmdbid),
				imdbid = COALESCE(NULLIF(excluded.imdbid, ''), mediaserveritem.imdbid),
				tvdbid = COALESCE(excluded.tvdbid, mediaserveritem.tvdbid),
				path = excluded.path,
				seasoninfo = ` + seasonUpdateExpr + `,
				note = ` + noteUpdateExpr + `,
				lst_mod_date = excluded.lst_mod_date
			WHERE ` + diffCond
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

func normalizeMediaServerNoteJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return "{}"
	}
	return trimmed
}

// PruneMediaServerItemsForServer 在单台媒体服务器完成全量同步后，清理本地 mediaserveritem 中已从该服删除或移出同步库的陈旧条目。
// 仅在调用方确认本次全量拉取成功（err == nil）后执行：
// - keepItemIDs 非空时先读差集再分批删除，无变更时零写入；
// - keepItemIDs 为空（确认上游返回空库）时若该服存在陈旧行则清空该服快照，无行时零写入。
func (d *DB) PruneMediaServerItemsForServer(ctx context.Context, serverName string, keepItemIDs []string) (int64, error) {
	if d == nil {
		return 0, nil
	}
	srv := strings.TrimSpace(serverName)
	if srv == "" {
		return 0, nil
	}
	keepSet := make(map[string]struct{}, len(keepItemIDs))
	for _, id := range keepItemIDs {
		if clean := strings.TrimSpace(id); clean != "" {
			keepSet[clean] = struct{}{}
		}
	}
	if len(keepSet) == 0 {
		var existing int64
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM mediaserveritem WHERE server = ?`, srv).Scan(&existing); err != nil {
			return 0, err
		}
		if existing == 0 {
			return 0, nil
		}
		res, err := d.Exec(ctx, `DELETE FROM mediaserveritem WHERE server = ?`, srv)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return n, nil
	}

	rows, err := d.Query(ctx, `SELECT COALESCE(item_id, '') FROM mediaserveritem WHERE server = ?`, srv)
	if err != nil {
		return 0, err
	}
	staleSeen := make(map[string]struct{})
	var stale []string
	hasEmptyID := false
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if id == "" {
			hasEmptyID = true
			continue
		}
		if _, ok := keepSet[id]; !ok {
			if _, dup := staleSeen[id]; !dup {
				staleSeen[id] = struct{}{}
				stale = append(stale, id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(stale) == 0 && !hasEmptyID {
		return 0, nil
	}

	var deleted int64
	const batchSize = 200
	err = d.WithTx(ctx, func(tx *Tx) error {
		if hasEmptyID {
			res, err := tx.Exec(ctx, `DELETE FROM mediaserveritem WHERE server = ? AND (item_id IS NULL OR item_id = '')`, srv)
			if err != nil {
				return err
			}
			if n, nerr := res.RowsAffected(); nerr == nil {
				deleted += n
			}
		}
		for start := 0; start < len(stale); start += batchSize {
			end := start + batchSize
			if end > len(stale) {
				end = len(stale)
			}
			chunk := stale[start:end]
			placeholders := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)+1)
			args = append(args, srv)
			for i, id := range chunk {
				placeholders[i] = "?"
				args = append(args, id)
			}
			res, err := tx.Exec(
				ctx,
				`DELETE FROM mediaserveritem WHERE server = ? AND item_id IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			if n, nerr := res.RowsAffected(); nerr == nil {
				deleted += n
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// PruneRemovedMediaServers 清理本地 mediaserveritem 中已停用、删除、改名或带前后空白的旧媒体服务器残留孤儿条目。
func (d *DB) PruneRemovedMediaServers(ctx context.Context, activeServers []string) (int64, error) {
	if d == nil || len(activeServers) == 0 {
		return 0, nil
	}
	activeSet := make(map[string]struct{}, len(activeServers))
	for _, s := range activeServers {
		if clean := strings.TrimSpace(s); clean != "" {
			activeSet[clean] = struct{}{}
		}
	}
	if len(activeSet) == 0 {
		return 0, nil
	}

	rows, err := d.Query(ctx, `SELECT DISTINCT COALESCE(server, '') FROM mediaserveritem`)
	if err != nil {
		return 0, err
	}
	var removed []string
	hasEmptyServer := false
	for rows.Next() {
		var srv string
		if err := rows.Scan(&srv); err != nil {
			rows.Close()
			return 0, err
		}
		if srv == "" {
			hasEmptyServer = true
			continue
		}
		// 严格按精确匹配检查：UpsertMediaServerItems 恒写入 TrimSpace 后的 server 名，带空白的历史脏行也一并清理。
		if _, ok := activeSet[srv]; !ok {
			removed = append(removed, srv)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(removed) == 0 && !hasEmptyServer {
		return 0, nil
	}

	var deleted int64
	err = d.WithTx(ctx, func(tx *Tx) error {
		if hasEmptyServer {
			res, err := tx.Exec(ctx, `DELETE FROM mediaserveritem WHERE server IS NULL OR server = ''`)
			if err != nil {
				return err
			}
			if n, nerr := res.RowsAffected(); nerr == nil {
				deleted += n
			}
		}
		for _, srv := range removed {
			res, err := tx.Exec(ctx, `DELETE FROM mediaserveritem WHERE server = ?`, srv)
			if err != nil {
				return err
			}
			if n, nerr := res.RowsAffected(); nerr == nil {
				deleted += n
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// ClearMediaServerItems 仅在用户显式删除或停用全部媒体服务器配置时清空本地 mediaserveritem 快照。
func (d *DB) ClearMediaServerItems(ctx context.Context) (int64, error) {
	if d == nil {
		return 0, nil
	}
	res, err := d.Exec(ctx, `DELETE FROM mediaserveritem`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func parseSeasonInfoJSON(raw string) map[int][]int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil
	}
	var m map[string][]int
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil
	}
	out := make(map[int][]int, len(m))
	for k, eps := range m {
		s, err := strconv.Atoi(strings.TrimSpace(k))
		if err != nil || s < 0 {
			continue
		}
		var clean []int
		for _, ep := range eps {
			if ep > 0 {
				clean = append(clean, ep)
			}
		}
		if len(clean) > 0 {
			sort.Ints(clean)
			out[s] = clean
		}
	}
	return out
}

func mergeIntSliceMap(dst, src map[int][]int) {
	if dst == nil || len(src) == 0 {
		return
	}
	for k, vals := range src {
		if len(vals) == 0 {
			continue
		}
		set := make(map[int]struct{}, len(dst[k])+len(vals))
		for _, v := range dst[k] {
			if v > 0 {
				set[v] = struct{}{}
			}
		}
		for _, v := range vals {
			if v > 0 {
				set[v] = struct{}{}
			}
		}
		merged := make([]int, 0, len(set))
		for v := range set {
			merged = append(merged, v)
		}
		sort.Ints(merged)
		dst[k] = merged
	}
}
