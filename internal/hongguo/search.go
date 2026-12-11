package hongguo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
)

const (
	appSearchPath      = "/reading/bookapi/search/tab/v"
	appSearchTabShort  = 11
	appSearchPageSize  = 20
	appSearchMinFirst  = 10
	publicCoverHost    = "https://p3-novel.byteimg.com/"
	publicCoverSuffix  = "~tplv-shrink:640:0.image"
	maxSearchCursorKey = 32
)

type searchCursor struct {
	offset   int
	passback string
	searchID string
}

var (
	searchDevMu    sync.Mutex
	searchDevice   *device
	searchCursorMu sync.Mutex
	searchCursors  = map[string]map[int]searchCursor{}

	novelPicURIPattern = regexp.MustCompile(`^novel-pic/[A-Za-z0-9_-]+$`)
	novelPicPathRegex  = regexp.MustCompile(`/(novel-pic/[A-Za-z0-9_-]+)(?:~|$)`)
)

func resetSearchState() {
	searchDevMu.Lock()
	searchDevice = nil
	searchDevMu.Unlock()
	searchCursorMu.Lock()
	searchCursors = map[string]map[int]searchCursor{}
	searchCursorMu.Unlock()
}

// Search queries dramas by keyword. The official website now gates
// /api/search/result behind bdms anti-bot enforcement (HTTP 444), so this
// prefers the signed App search endpoint, falling back to openhongguo and the
// legacy website endpoint only if needed.
func Search(ctx context.Context, keyword string, page int) (*Page, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("请输入搜索词")
	}
	if page < 1 {
		page = 1
	}

	var lastErr error
	if p, err := searchViaApp(ctx, keyword, page); err == nil {
		return p, nil
	} else {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("搜索失败：%w", ctx.Err())
		}
		lastErr = err
	}

	if isOpenhongguoBackupEnabled() {
		if p, err := searchViaOpenhongguo(ctx, keyword, page); err == nil {
			return p, nil
		} else {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("搜索失败：%w", ctx.Err())
			}
			lastErr = err
		}
	}

	if p, err := searchViaSite(ctx, keyword, page); err == nil {
		return p, nil
	} else {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("搜索失败：%w", ctx.Err())
		}
		if lastErr == nil {
			lastErr = err
		}
	}
	return nil, fmt.Errorf("搜索失败：%w", lastErr)
}

func getSearchDevice(ctx context.Context) (*device, error) {
	searchDevMu.Lock()
	dev := searchDevice
	searchDevMu.Unlock()
	if dev != nil {
		return dev, nil
	}
	fresh, err := registerDevice(ctx)
	if err != nil {
		return nil, err
	}
	searchDevMu.Lock()
	if searchDevice == nil {
		searchDevice = fresh
	}
	dev = searchDevice
	searchDevMu.Unlock()
	return dev, nil
}

func refreshSearchDevice(ctx context.Context, failed *device) (*device, error) {
	fresh, err := registerDevice(ctx)
	if err != nil {
		return nil, err
	}
	searchDevMu.Lock()
	if searchDevice == failed || searchDevice == nil {
		searchDevice = fresh
	}
	dev := searchDevice
	searchDevMu.Unlock()
	return dev, nil
}

func loadSearchCursor(keyword string, page int) searchCursor {
	if page <= 1 {
		return searchCursor{}
	}
	searchCursorMu.Lock()
	defer searchCursorMu.Unlock()
	if pages, ok := searchCursors[keyword]; ok {
		if cur, exists := pages[page]; exists {
			return cur
		}
	}
	offset := (page - 1) * appSearchPageSize
	return searchCursor{offset: offset, passback: strconv.Itoa(offset)}
}

func storeSearchCursor(keyword string, nextPage int, cur searchCursor) {
	if nextPage <= 1 || cur.offset <= 0 {
		return
	}
	searchCursorMu.Lock()
	defer searchCursorMu.Unlock()
	if len(searchCursors) >= maxSearchCursorKey {
		if _, exists := searchCursors[keyword]; !exists {
			searchCursors = map[string]map[int]searchCursor{}
		}
	}
	if nextPage == 2 {
		searchCursors[keyword] = map[int]searchCursor{2: cur}
		return
	}
	pages := searchCursors[keyword]
	if pages == nil {
		pages = map[int]searchCursor{}
		searchCursors[keyword] = pages
	}
	pages[nextPage] = cur
}

func clearSearchCursor(keyword string) {
	searchCursorMu.Lock()
	delete(searchCursors, keyword)
	searchCursorMu.Unlock()
}

type appSearchTabResult struct {
	items      []Series
	hasMore    bool
	nextOffset int
	passback   string
	searchID   string
}

func searchViaApp(ctx context.Context, keyword string, page int) (*Page, error) {
	if page == 1 {
		clearSearchCursor(keyword)
	}
	cur := loadSearchCursor(keyword, page)
	first, err := fetchAppSearchTab(ctx, keyword, cur)
	if err != nil {
		return nil, err
	}

	items := make([]Series, 0, len(first.items))
	seen := make(map[string]bool, len(first.items))
	appendUnique := func(batch []Series) {
		for _, s := range batch {
			if seen[s.ID] {
				continue
			}
			seen[s.ID] = true
			items = append(items, s)
		}
	}
	appendUnique(first.items)

	last := first
	lastOffset := cur.offset
	// The App search endpoint caps offset=0 at ~5-6 cards. Top up page 1 once
	// when more results are available so the desktop grid opens with a full page.
	if page == 1 && len(items) < appSearchMinFirst && first.hasMore && first.nextOffset > cur.offset {
		nextCur := nextSearchCursor(first, cur.searchID)
		if extra, extraErr := fetchAppSearchTab(ctx, keyword, nextCur); extraErr == nil {
			appendUnique(extra.items)
			last = extra
			lastOffset = nextCur.offset
		}
	}

	out := &Page{
		Items:      items,
		Page:       page,
		TotalPages: page,
	}
	if last.hasMore && last.nextOffset > lastOffset && len(items) > 0 {
		out.TotalPages = page + 1
		storeSearchCursor(keyword, page+1, nextSearchCursor(last, cur.searchID))
	}
	return out, nil
}

func nextSearchCursor(res *appSearchTabResult, fallbackSearchID string) searchCursor {
	pb := strings.TrimSpace(res.passback)
	if pb == "" && res.nextOffset > 0 {
		pb = strconv.Itoa(res.nextOffset)
	}
	sid := strings.TrimSpace(res.searchID)
	if sid == "" {
		sid = fallbackSearchID
	}
	return searchCursor{
		offset:   res.nextOffset,
		passback: pb,
		searchID: sid,
	}
}

func fetchAppSearchTab(ctx context.Context, keyword string, cur searchCursor) (*appSearchTabResult, error) {
	dev, err := getSearchDevice(ctx)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		body, err := doAppSearchRequest(ctx, keyword, cur, dev)
		if err == nil {
			parsed, parseErr := parseAppSearchTab(body, appSearchTabShort)
			if parseErr == nil {
				return parsed, nil
			}
			lastErr = parseErr
		} else {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
		}
		if attempt == 0 {
			fresh, regErr := refreshSearchDevice(ctx, dev)
			if regErr != nil {
				break
			}
			dev = fresh
		}
	}
	return nil, lastErr
}

func doAppSearchRequest(ctx context.Context, keyword string, cur searchCursor, dev *device) ([]byte, error) {
	params := url.Values{
		"query":                 {keyword},
		"tab_type":              {strconv.Itoa(appSearchTabShort)},
		"count":                 {strconv.Itoa(appSearchPageSize)},
		"offset":                {strconv.Itoa(max(0, cur.offset))},
		"use_correct":           {"true"},
		"bookshelf_search_plan": {"4"},
		"search_source":         {"1"},
		"tab_name":              {"feed"},
		"bookstore_tab":         {"16"},
		"user_is_login":         {"0"},
	}
	if cur.passback != "" {
		params.Set("passback", cur.passback)
	}
	if cur.searchID != "" {
		params.Set("search_id", cur.searchID)
	}
	api := activeProfile().raw.Playback.AppAPIBase + appSearchPath
	req, err := signedAPIRequest(ctx, http.MethodGet, api, params, nil, dev, time.Now())
	if err != nil {
		return nil, err
	}
	return doJSON(req)
}

type appSearchCard struct {
	SeriesIDStr    flexString `json:"series_id_str"`
	SeriesID       flexString `json:"series_id"`
	SeriesTitle    string     `json:"series_title"`
	SeriesName     string     `json:"series_name"`
	SeriesIntro    string     `json:"series_intro"`
	SeriesCover    string     `json:"series_cover"`
	SeriesCoverURI string     `json:"series_cover_uri"`
	EpisodeCnt     flexInt    `json:"episode_cnt"`
	RightText      string     `json:"episode_right_text"`
	CategorySchema string     `json:"category_schema"`
}

func parseAppSearchTab(body []byte, tabType int) (*appSearchTabResult, error) {
	var env struct {
		Code flexString `json:"code"`
		Tabs []struct {
			TabType    int        `json:"tab_type"`
			HasMore    bool       `json:"has_more"`
			NextOffset int        `json:"next_offset"`
			Passback   flexString `json:"passback"`
			SearchID   string     `json:"search_id"`
			Data       []struct {
				VideoData []struct {
					SeriesID       flexString `json:"series_id"`
					Title          string     `json:"title"`
					Cover          string     `json:"cover"`
					EpisodeCnt     flexInt    `json:"episode_cnt"`
					CategorySchema string     `json:"category_schema"`
					VideoDetail    struct {
						appSearchCard
						VideoDetailList []appSearchCard `json:"video_detail_list"`
					} `json:"video_detail"`
				} `json:"video_data"`
			} `json:"data"`
		} `json:"search_tabs"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, errors.New("搜索返回异常数据")
	}
	if env.Code != "" && env.Code != "0" {
		return nil, fmt.Errorf("搜索接口返回错误码 %s", env.Code)
	}
	for _, tab := range env.Tabs {
		if tab.TabType != tabType {
			continue
		}
		res := &appSearchTabResult{
			hasMore:    tab.HasMore,
			nextOffset: tab.NextOffset,
			passback:   strings.TrimSpace(string(tab.Passback)),
			searchID:   strings.TrimSpace(tab.SearchID),
		}
		seen := map[string]bool{}
		addCard := func(card appSearchCard, fallbackID, fallbackTitle, fallbackCover, fallbackSchema string, fallbackEp int) {
			id := firstNonEmpty(
				strings.TrimSpace(string(card.SeriesIDStr)),
				strings.TrimSpace(fallbackID),
				strings.TrimSpace(string(card.SeriesID)),
			)
			title := firstNonEmpty(
				strings.TrimSpace(card.SeriesTitle),
				strings.TrimSpace(card.SeriesName),
				strings.TrimSpace(fallbackTitle),
			)
			if !seriesIDPattern.MatchString(id) || title == "" || seen[id] {
				return
			}
			seen[id] = true
			epCount := int(card.EpisodeCnt)
			if epCount <= 0 {
				epCount = fallbackEp
			}
			label := strings.TrimSpace(card.RightText)
			if label == "" && epCount > 0 {
				label = fmt.Sprintf("全%d集", epCount)
			}
			tags := parseCategorySchemaTags(firstNonEmpty(card.CategorySchema, fallbackSchema))
			res.items = append(res.items, Series{
				ID:           id,
				Title:        title,
				Cover:        publicCoverURL(card.SeriesCoverURI, card.SeriesCover, fallbackCover),
				Intro:        strings.TrimSpace(card.SeriesIntro),
				Tags:         tags,
				EpisodeCount: epCount,
				EpisodeLabel: label,
			})
		}

		for _, row := range tab.Data {
			for _, vd := range row.VideoData {
				if strings.TrimSpace(vd.VideoDetail.SeriesTitle) != "" || strings.TrimSpace(vd.VideoDetail.SeriesName) != "" {
					addCard(
						vd.VideoDetail.appSearchCard,
						string(vd.SeriesID),
						vd.Title,
						vd.Cover,
						vd.CategorySchema,
						int(vd.EpisodeCnt),
					)
					continue
				}
				for _, nested := range vd.VideoDetail.VideoDetailList {
					addCard(nested, "", "", "", vd.CategorySchema, 0)
				}
			}
		}
		return res, nil
	}
	return nil, errors.New("搜索接口未返回短剧列表")
}

func parseCategorySchemaTags(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var entries []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(raw), &entries) != nil {
		return nil
	}
	var tags []string
	seen := map[string]bool{}
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		tags = append(tags, name)
		if len(tags) >= 4 {
			break
		}
	}
	return tags
}

// publicCoverURL converts Hongguo's series_cover_uri (e.g. "novel-pic/<hash>")
// into a stable, unsigned public image URL compatible with imagecache's WebP
// resizing, falling back to non-HEIC direct URLs or extracting the URI from
// signed HEIC URLs.
func publicCoverURL(uri string, fallbacks ...string) string {
	uri = strings.TrimLeft(strings.TrimSpace(uri), "/")
	if novelPicURIPattern.MatchString(uri) {
		return publicCoverHost + uri + publicCoverSuffix
	}
	for _, raw := range fallbacks {
		if safe := ohgSafeCoverURL(raw); safe != "" {
			return safe
		}
	}
	for _, raw := range fallbacks {
		if u, err := url.Parse(cleanURL(raw)); err == nil {
			if m := novelPicPathRegex.FindStringSubmatch(u.Path); len(m) == 2 {
				return publicCoverHost + m[1] + publicCoverSuffix
			}
		}
	}
	return ""
}

func searchViaOpenhongguo(ctx context.Context, keyword string, page int) (*Page, error) {
	c, err := getOpenhongguoClient()
	if err != nil {
		return nil, err
	}
	opts := sdk.SearchOptions{PageSize: appSearchPageSize}
	if page > 1 {
		opts.Cursor = strconv.Itoa((page - 1) * appSearchPageSize)
	}
	res, err := c.Search(ctx, keyword, opts)
	if err != nil {
		return nil, err
	}
	if res == nil || len(res.Items) == 0 {
		return nil, errors.New("openhongguo 未返回搜索结果")
	}
	out := &Page{Page: page, TotalPages: page}
	if res.HasMore && res.Cursor != "" {
		out.TotalPages = page + 1
	}
	seen := map[string]bool{}
	for _, it := range res.Items {
		if !seriesIDPattern.MatchString(it.ID) || strings.TrimSpace(it.Title) == "" || seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		label := ""
		if it.EpisodeCount > 0 {
			label = fmt.Sprintf("全%d集", it.EpisodeCount)
		}
		var tags []string
		if cat := strings.TrimSpace(it.Category); cat != "" {
			tags = []string{cat}
		}
		out.Items = append(out.Items, Series{
			ID:           it.ID,
			Title:        strings.TrimSpace(it.Title),
			Cover:        publicCoverURL("", it.CoverURL),
			Intro:        strings.TrimSpace(it.Description),
			Tags:         tags,
			EpisodeCount: it.EpisodeCount,
			EpisodeLabel: label,
		})
	}
	if len(out.Items) == 0 {
		return nil, errors.New("openhongguo 未返回有效短剧")
	}
	return out, nil
}

// searchViaSite queries the legacy official website search endpoint as a
// last-resort fallback.
func searchViaSite(ctx context.Context, keyword string, page int) (*Page, error) {
	q := url.Values{"aid": {"8662"}, "query": {keyword}, "page": {strconv.Itoa(page)}}
	body, err := get(ctx, SiteOrigin+"/api/search/result?"+q.Encode(), "application/json, text/plain, */*")
	if err != nil {
		return nil, err
	}
	var payload struct {
		SearchList []struct {
			Keyword   string          `json:"keyword"`
			Name      string          `json:"name"`
			VideoData json.RawMessage `json:"video_data"`
		} `json:"searchList"`
		TotalPages int  `json:"totalPages"`
		HasMore    bool `json:"hasMore"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, errors.New("搜索返回异常数据")
	}
	out := &Page{Page: page, TotalPages: payload.TotalPages}
	if payload.HasMore && out.TotalPages <= page {
		out.TotalPages = page + 1
	}
	seen := map[string]bool{}
	for _, item := range payload.SearchList {
		var r rawSeries
		_ = json.Unmarshal(item.VideoData, &r)
		if r.SeriesID == "" {
			r.SeriesID = item.Keyword
		}
		if r.SeriesName == "" && r.SeriesTitle == "" {
			r.SeriesName = item.Name
		}
		s := r.series()
		if !seriesIDPattern.MatchString(s.ID) || s.Title == "" || seen[s.ID] {
			continue
		}
		seen[s.ID] = true
		out.Items = append(out.Items, s)
	}
	return out, nil
}
