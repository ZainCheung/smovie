package hongguo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
)

// NewReleaseItem is one entry on Hongguo's public release calendar: either
// already online or scheduled to launch at PublishAt.
type NewReleaseItem struct {
	Series
	Online      bool      `json:"online"`
	PublishAt   time.Time `json:"publishAt,omitempty"`
	ReserveHeat string    `json:"reserveHeat,omitempty"` // e.g. "634.7万人预约" or "351万热度"
	Note        string    `json:"note,omitempty"`        // e.g. "预计12月19日上线"
}

// NewReleasePage is one page of Hongguo's release calendar for Date (YYYYMMDD).
type NewReleasePage struct {
	Date    string           `json:"date"`
	Dates   []string         `json:"dates,omitempty"`
	Items   []NewReleaseItem `json:"items"`
	HasMore bool             `json:"hasMore"`
	Cursor  string           `json:"cursor,omitempty"`
}

// SubscribeBoard identifies one of Hongguo's official upcoming/reservation charts.
type SubscribeBoard struct {
	Content string
	Board   string
	Label   string
}

// SubscribeBoards lists the available official reservation rankings.
var SubscribeBoards = []SubscribeBoard{
	{Content: "all", Board: "ranklist_subscribe", Label: "总预约榜"},
	{Content: "human", Board: "human_subscribe", Label: "真人剧预约"},
	{Content: "comic_series_rank", Board: "comic_series_subscribe", Label: "漫剧预约"},
	{Content: "ai_playlet", Board: "ai_playlet_subscribe", Label: "AI 剧预约"},
}

// SubscribeRankItem is one ranked upcoming drama from the reservation chart.
type SubscribeRankItem struct {
	Series
	Position    int    `json:"position"`
	Expect      string `json:"expect,omitempty"`      // e.g. "2665万期待"
	ReleaseNote string `json:"releaseNote,omitempty"` // e.g. "预计12月26日上线"
	ReserveHeat string `json:"reserveHeat,omitempty"` // e.g. "231.7万人预约"
}

// SubscribeRankPage is one page of an official reservation chart.
type SubscribeRankPage struct {
	Content string              `json:"content"`
	Board   string              `json:"board"`
	Items   []SubscribeRankItem `json:"items"`
	HasMore bool                `json:"hasMore"`
	Cursor  string              `json:"cursor,omitempty"`
}

// NewReleases fetches one page of Hongguo's public release calendar via
// openhongguo. An empty date loads today's calendar and returns available dates
// (typically ±7 days around today).
func NewReleases(ctx context.Context, date, cursor string) (*NewReleasePage, error) {
	c, err := getOpenhongguoClient()
	if err != nil {
		return nil, err
	}
	res, err := c.NewReleases(ctx, sdk.NewReleaseQuery{
		Date:   strings.TrimSpace(date),
		Cursor: strings.TrimSpace(cursor),
	})
	if err != nil {
		return nil, fmt.Errorf("上新日历加载失败：%w", err)
	}
	if res == nil {
		return nil, errors.New("上新日历暂不可用")
	}
	out := &NewReleasePage{
		Date:    strings.TrimSpace(res.Date),
		Dates:   append([]string(nil), res.Dates...),
		HasMore: res.HasMore,
		Cursor:  strings.TrimSpace(res.Cursor),
	}
	seen := make(map[string]bool, len(res.Items))
	for _, it := range res.Items {
		id := strings.TrimSpace(it.SeriesID)
		title := strings.TrimSpace(it.Title)
		if !seriesIDPattern.MatchString(id) || title == "" || seen[id] {
			continue
		}
		seen[id] = true
		label := ""
		if it.EpisodeCount > 0 {
			label = fmt.Sprintf("全%d集", it.EpisodeCount)
		}
		out.Items = append(out.Items, NewReleaseItem{
			Series: Series{
				ID:           id,
				Title:        title,
				Cover:        publicCoverURL("", it.CoverURL),
				Intro:        strings.TrimSpace(it.Description),
				Tags:         firstTags(it.Categories),
				EpisodeCount: it.EpisodeCount,
				EpisodeLabel: label,
				Heat:         strings.TrimSpace(it.Heat),
			},
			Online:      it.Online,
			PublishAt:   it.PublishAt,
			ReserveHeat: strings.TrimSpace(it.Heat),
			Note:        strings.TrimSpace(it.Note),
		})
	}
	return out, nil
}

// SubscribeRank fetches one page of an official reservation chart via openhongguo.
func SubscribeRank(ctx context.Context, content, cursor string) (*SubscribeRankPage, error) {
	board := SubscribeBoards[0]
	for _, b := range SubscribeBoards {
		if b.Content == content {
			board = b
			break
		}
	}
	c, err := getOpenhongguoClient()
	if err != nil {
		return nil, err
	}
	q := sdk.ShortRankQuery{
		Content: board.Content,
		Board:   board.Board,
		Cursor:  strings.TrimSpace(cursor),
	}
	if q.Cursor != "" {
		// Cursor carries the board selection in openhongguo.
		q.Content, q.Board = "", ""
	}
	var rankMetaMu sync.Mutex
	rankMeta := map[string]rawUpcomingMeta{}
	obsCtx := withRawBodyObserver(ctx, func(rawURL string, body []byte) {
		if !strings.Contains(rawURL, "cell/change") {
			return
		}
		parsed := parseShortRankMeta(body)
		if len(parsed) == 0 {
			return
		}
		rankMetaMu.Lock()
		for id, m := range parsed {
			rankMeta[id] = m
		}
		rankMetaMu.Unlock()
	})
	res, err := c.ShortRank(obsCtx, q)
	if err != nil {
		return nil, fmt.Errorf("预约榜加载失败：%w", err)
	}
	if res == nil {
		return nil, errors.New("预约榜暂不可用")
	}
	rankMetaMu.Lock()
	metaCopy := rankMeta
	rankMetaMu.Unlock()
	out := &SubscribeRankPage{
		Content: board.Content,
		Board:   board.Board,
		HasMore: res.HasMore,
		Cursor:  strings.TrimSpace(res.Cursor),
	}
	seen := make(map[string]bool, len(res.Items))
	for i, it := range res.Items {
		id := strings.TrimSpace(it.SeriesID)
		title := strings.TrimSpace(it.Title)
		if !seriesIDPattern.MatchString(id) || title == "" || seen[id] {
			continue
		}
		seen[id] = true
		pos := it.Position
		if pos <= 0 {
			pos = i + 1
		}
		label := ""
		if it.EpisodeCount > 0 {
			label = fmt.Sprintf("全%d集", it.EpisodeCount)
		}
		expect := strings.TrimSpace(it.Score)
		extra := metaCopy[id]
		intro := strings.TrimSpace(it.Intro)
		if intro == "" {
			intro = extra.Intro
		}
		out.Items = append(out.Items, SubscribeRankItem{
			Series: Series{
				ID:           id,
				Title:        title,
				Cover:        publicCoverURL("", it.CoverURL),
				Intro:        intro,
				EpisodeCount: it.EpisodeCount,
				EpisodeLabel: label,
				Heat:         expect,
			},
			Position:    pos,
			Expect:      expect,
			ReleaseNote: extra.ReleaseNote,
			ReserveHeat: extra.ReserveHeat,
		})
	}
	return out, nil
}

// CheckSeriesRelease checks whether an upcoming/reserved drama now has playable
// episodes. It returns (detail, true, nil) once released, (nil, false, nil)
// while still unreleased, or an error on network/upstream failure.
func CheckSeriesRelease(ctx context.Context, seriesID string) (*Detail, bool, error) {
	d, err := Episodes(ctx, seriesID)
	if err == nil && d != nil && len(d.VIDs) > 0 {
		return d, true, nil
	}
	if errors.Is(err, ErrNotReleased) {
		return nil, false, nil
	}
	return nil, false, err
}

// ReservationProbe carries schedule metadata and replacement-ID release
// detection discovered for a reserved drama via Hongguo's search API.
type ReservationProbe struct {
	Released    bool
	Detail      *Detail
	PublishAt   time.Time
	ReleaseNote string
	ReserveHeat string
	Intro       string
}

// ProbeReservation searches Hongguo for a reserved drama by title to:
//  1. detect launches where Hongguo retired the placeholder reservation ID
//     (code 101001) and published the live episodes under a brand-new series ID;
//  2. enrich missing schedule metadata (exact schedule_publish_time, release
//     note such as "预计12月26日上线", reservation count, and intro) from the
//     search response's subscribe_items payload.
func ProbeReservation(ctx context.Context, seriesID, title string) (*ReservationProbe, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, nil
	}
	c, err := getOpenhongguoClient()
	if err != nil {
		return nil, err
	}
	var rawBodiesMu sync.Mutex
	var rawBodies [][]byte
	obsCtx := withRawBodyObserver(ctx, func(rawURL string, body []byte) {
		if !strings.Contains(rawURL, "search") {
			return
		}
		rawBodiesMu.Lock()
		rawBodies = append(rawBodies, append([]byte(nil), body...))
		rawBodiesMu.Unlock()
	})
	res, err := c.Search(obsCtx, title, sdk.SearchOptions{PageSize: 10})
	if err != nil && !errors.Is(err, sdk.ErrAnonymousLimited) {
		return nil, err
	}

	// 1. Check whether an exact-title playable series has launched under a new ID.
	if res != nil {
		tried := map[string]bool{}
		for _, it := range res.Items {
			candID := strings.TrimSpace(it.ID)
			if !seriesIDPattern.MatchString(candID) || tried[candID] || it.EpisodeCount <= 0 {
				continue
			}
			if !IsSeriesTitleMatch(it.Title, title) {
				continue
			}
			tried[candID] = true
			if d, epErr := Episodes(ctx, candID); epErr == nil && d != nil && len(d.VIDs) > 0 {
				return &ReservationProbe{
					Released: true,
					Detail:   d,
				}, nil
			}
		}
	}

	// 2. Extract exact schedule metadata from search subscribe_items.
	rawBodiesMu.Lock()
	bodies := rawBodies
	rawBodiesMu.Unlock()
	for _, body := range bodies {
		if meta, ok := parseSearchSubscribeMeta(body, seriesID, title); ok {
			return &ReservationProbe{
				PublishAt:   meta.PublishAt,
				ReleaseNote: meta.ReleaseNote,
				ReserveHeat: meta.ReserveHeat,
				Intro:       meta.Intro,
			}, nil
		}
	}
	return &ReservationProbe{}, nil
}

type rawUpcomingMeta struct {
	PublishAt   time.Time
	ReleaseNote string
	ReserveHeat string
	Intro       string
}

type rawTextContent struct {
	Content string `json:"content"`
}

func extractNoteAndHeat(items []rawTextContent) (note, heat string) {
	for _, it := range items {
		t := strings.TrimSpace(it.Content)
		if t == "" {
			continue
		}
		if note == "" && strings.Contains(t, "上线") {
			note = t
		} else if heat == "" && strings.Contains(t, "预约") {
			heat = t
		}
	}
	return note, heat
}

func parseUnixTimestamp(v flexString) time.Time {
	s := strings.TrimSpace(string(v))
	if s == "" || s == "0" {
		return time.Time{}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

func parseSeasonPlanMeta(raw []byte) map[string]rawUpcomingMeta {
	var env struct {
		Data []struct {
			ShowType int `json:"show_type"`
			Rows     []struct {
				SeriesID            flexString       `json:"series_id"`
				VideoDesc           string           `json:"video_desc"`
				SubTitleList        []rawTextContent `json:"sub_title_list"`
				SecondaryInfoList   []rawTextContent `json:"secondary_info_list"`
				RecommendReasonList string           `json:"recommend_reason_list"`
				SubscribeItem       *struct {
					ItemID       flexString       `json:"item_id"`
					SubInfo      string           `json:"sub_info"`
					ItemDesc     string           `json:"item_desc"`
					SubTitleList []rawTextContent `json:"sub_title_list"`
					Schedule     flexString       `json:"schedule_publish_time"`
					Expected     flexString       `json:"expected_publish_time"`
				} `json:"subscribe_item"`
			} `json:"video_data"`
		} `json:"data"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil
	}
	out := map[string]rawUpcomingMeta{}
	for _, cell := range env.Data {
		if cell.ShowType != 547 {
			continue
		}
		for _, r := range cell.Rows {
			id := strings.TrimSpace(string(r.SeriesID))
			if id == "" {
				continue
			}
			var m rawUpcomingMeta
			m.Intro = strings.TrimSpace(r.VideoDesc)
			m.ReleaseNote, m.ReserveHeat = extractNoteAndHeat(r.SubTitleList)
			if r.SubscribeItem != nil {
				if m.PublishAt.IsZero() {
					m.PublishAt = parseUnixTimestamp(r.SubscribeItem.Schedule)
				}
				if m.PublishAt.IsZero() {
					m.PublishAt = parseUnixTimestamp(r.SubscribeItem.Expected)
				}
				if m.ReleaseNote == "" {
					m.ReleaseNote = strings.TrimSpace(r.SubscribeItem.SubInfo)
				}
				sn, sh := extractNoteAndHeat(r.SubscribeItem.SubTitleList)
				if m.ReleaseNote == "" {
					m.ReleaseNote = sn
				}
				if m.ReserveHeat == "" {
					m.ReserveHeat = sh
				}
				if m.Intro == "" {
					m.Intro = strings.TrimSpace(r.SubscribeItem.ItemDesc)
				}
			}
			if (m.ReleaseNote == "" || m.ReserveHeat == "") && strings.TrimSpace(r.RecommendReasonList) != "" {
				var rr struct {
					SubTitleList      []rawTextContent `json:"sub_title_list"`
					SecondaryInfoList []rawTextContent `json:"secondary_info_list"`
				}
				if json.Unmarshal([]byte(r.RecommendReasonList), &rr) == nil {
					rn, rh := extractNoteAndHeat(rr.SubTitleList)
					if m.ReleaseNote == "" {
						m.ReleaseNote = rn
					}
					if m.ReserveHeat == "" {
						m.ReserveHeat = rh
					}
					sn, sh := extractNoteAndHeat(rr.SecondaryInfoList)
					if m.ReleaseNote == "" {
						m.ReleaseNote = sn
					}
					if m.ReserveHeat == "" {
						m.ReserveHeat = sh
					}
				}
			}
			if m.ReleaseNote == "" || m.ReserveHeat == "" {
				sn, sh := extractNoteAndHeat(r.SecondaryInfoList)
				if m.ReleaseNote == "" {
					m.ReleaseNote = sn
				}
				if m.ReserveHeat == "" {
					m.ReserveHeat = sh
				}
			}
			if !m.PublishAt.IsZero() || m.ReleaseNote != "" || m.ReserveHeat != "" || m.Intro != "" {
				out[id] = m
			}
		}
	}
	return out
}

func parseShortRankMeta(raw []byte) map[string]rawUpcomingMeta {
	var env struct {
		Data struct {
			CellView struct {
				CellData []struct {
					VideoData []struct {
						SeriesID          flexString       `json:"series_id"`
						VideoDesc         string           `json:"video_desc"`
						SecondaryInfoList []rawTextContent `json:"secondary_info_list"`
						SubTitleList      []rawTextContent `json:"sub_title_list"`
					} `json:"video_data"`
				} `json:"cell_data"`
			} `json:"cell_view"`
		} `json:"data"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil
	}
	out := map[string]rawUpcomingMeta{}
	for _, cell := range env.Data.CellView.CellData {
		for _, v := range cell.VideoData {
			id := strings.TrimSpace(string(v.SeriesID))
			if id == "" {
				continue
			}
			note, heat := extractNoteAndHeat(v.SecondaryInfoList)
			if note == "" || heat == "" {
				sn, sh := extractNoteAndHeat(v.SubTitleList)
				if note == "" {
					note = sn
				}
				if heat == "" {
					heat = sh
				}
			}
			intro := strings.TrimSpace(v.VideoDesc)
			if note != "" || heat != "" || intro != "" {
				out[id] = rawUpcomingMeta{
					ReleaseNote: note,
					ReserveHeat: heat,
					Intro:       intro,
				}
			}
		}
	}
	return out
}

func parseSearchSubscribeMeta(raw []byte, seriesID, title string) (rawUpcomingMeta, bool) {
	var env struct {
		SearchTabs []struct {
			Data []struct {
				SubscribeItems []struct {
					ItemID       flexString       `json:"item_id"`
					ItemIDStr    flexString       `json:"item_id_str"`
					Name         string           `json:"name"`
					SubInfo      string           `json:"sub_info"`
					ItemDesc     string           `json:"item_desc"`
					SubTitleList []rawTextContent `json:"sub_title_list"`
					Schedule     flexString       `json:"schedule_publish_time"`
					Expected     flexString       `json:"expected_publish_time"`
				} `json:"subscribe_items"`
			} `json:"data"`
		} `json:"search_tabs"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return rawUpcomingMeta{}, false
	}
	var fallback rawUpcomingMeta
	hasFallback := false
	for _, tab := range env.SearchTabs {
		for _, cell := range tab.Data {
			for _, it := range cell.SubscribeItems {
				id := strings.TrimSpace(string(it.ItemIDStr))
				if id == "" {
					id = strings.TrimSpace(string(it.ItemID))
				}
				idMatch := seriesID != "" && id == seriesID
				titleMatch := title != "" && IsSeriesTitleMatch(it.Name, title)
				if !idMatch && !titleMatch {
					continue
				}
				pubAt := parseUnixTimestamp(it.Schedule)
				if pubAt.IsZero() {
					pubAt = parseUnixTimestamp(it.Expected)
				}
				note := strings.TrimSpace(it.SubInfo)
				sn, heat := extractNoteAndHeat(it.SubTitleList)
				if note == "" {
					note = sn
				}
				meta := rawUpcomingMeta{
					PublishAt:   pubAt,
					ReleaseNote: note,
					ReserveHeat: heat,
					Intro:       strings.TrimSpace(it.ItemDesc),
				}
				if idMatch {
					return meta, true
				}
				if !hasFallback {
					fallback = meta
					hasFallback = true
				}
			}
		}
	}
	return fallback, hasFallback
}

// FeedChannel is one of Hongguo's continuous discovery streams for the
// vertical feed player.
type FeedChannel struct {
	Slug  string
	Label string
	Name  string // openhongguo channel name
}

// FeedChannels lists the discovery streams supported in feed mode.
var FeedChannels = []FeedChannel{
	{Slug: "recommend", Label: "推荐", Name: "推荐"},
	{Slug: "real", Label: "真人剧", Name: "真人剧"},
	{Slug: "comic", Label: "漫剧", Name: "漫剧"},
}

// DiscoverPage is one page of a continuous discovery stream.
type DiscoverPage struct {
	Channel string   `json:"channel"`
	Items   []Series `json:"items"`
	HasMore bool     `json:"hasMore"`
	Cursor  string   `json:"cursor,omitempty"`
}

// Discover loads one page of a Hongguo recommendation feed via openhongguo.
func Discover(ctx context.Context, channelSlug, cursor string) (*DiscoverPage, error) {
	ch := FeedChannels[0]
	for _, cand := range FeedChannels {
		if cand.Slug == channelSlug || cand.Name == channelSlug {
			ch = cand
			break
		}
	}
	c, err := getOpenhongguoClient()
	if err != nil {
		return nil, err
	}
	res, err := c.Discover(ctx, sdk.DiscoverOptions{
		Channel: ch.Name,
		Cursor:  strings.TrimSpace(cursor),
	})
	if err != nil {
		return nil, fmt.Errorf("推荐流加载失败：%w", err)
	}
	if res == nil {
		return nil, errors.New("推荐流暂不可用")
	}
	out := &DiscoverPage{
		Channel: ch.Slug,
		HasMore: res.HasMore,
		Cursor:  strings.TrimSpace(res.Cursor),
	}
	seen := make(map[string]bool, len(res.Items))
	for _, it := range res.Items {
		id := strings.TrimSpace(it.ID)
		title := strings.TrimSpace(it.Title)
		if !seriesIDPattern.MatchString(id) || title == "" || seen[id] {
			continue
		}
		seen[id] = true
		label := ""
		if it.EpisodeCount > 0 {
			label = fmt.Sprintf("全%d集", it.EpisodeCount)
		}
		var tags []string
		if cat := strings.TrimSpace(it.Category); cat != "" {
			tags = []string{cat}
		}
		out.Items = append(out.Items, Series{
			ID:           id,
			Title:        title,
			Cover:        publicCoverURL("", it.CoverURL),
			Intro:        strings.TrimSpace(it.Description),
			Tags:         tags,
			EpisodeCount: it.EpisodeCount,
			EpisodeLabel: label,
		})
	}
	return out, nil
}
