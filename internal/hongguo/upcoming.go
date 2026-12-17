package hongguo

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	Position int    `json:"position"`
	Expect   string `json:"expect,omitempty"` // e.g. "2665万期待"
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
	res, err := c.ShortRank(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("预约榜加载失败：%w", err)
	}
	if res == nil {
		return nil, errors.New("预约榜暂不可用")
	}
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
		out.Items = append(out.Items, SubscribeRankItem{
			Series: Series{
				ID:           id,
				Title:        title,
				Cover:        publicCoverURL("", it.CoverURL),
				Intro:        strings.TrimSpace(it.Intro),
				EpisodeCount: it.EpisodeCount,
				EpisodeLabel: label,
				Heat:         expect,
			},
			Position: pos,
			Expect:   expect,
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
