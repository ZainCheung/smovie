package hongguo

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Review is a public comment on a series or an episode.
type Review struct {
	Author  string
	Avatar  string
	Content string
	Time    time.Time
	Likes   int
	Rating  float64 // out of 10, 0 when not rated
}

// Reviews is the public preview of a list of comments: the site shows a
// few, of Total.
type Reviews struct {
	Total int
	Items []Review
}

// Celebrity is a member of a series' cast.
type Celebrity struct {
	Name   string
	Avatar string
	Role   string // "饰 宴矜"
}

// SeriesInfo is what a series' public page tells of it beyond its
// episodes: its standing and the comments on it.
type SeriesInfo struct {
	Rating        float64 // out of 10, 0 when unknown
	RatingCount   int
	Likes         int
	Favorites     int
	Heat          string // "3892万热度"
	FirstShown    time.Time
	Tags          []string
	Cast          []Celebrity
	Reviews       Reviews
	EpisodeTokens []string // website's v1_ player tokens for the leading public episodes
}

// EpisodeInfo is what an episode's public page tells of it.
type EpisodeInfo struct {
	Likes   int
	Reviews Reviews
}

// ErrLocked tells that the site shows nothing of an episode, past those
// it lets anyone watch.
var ErrLocked = errors.New("官网未开放本集评论")

var (
	episodeTokenPattern = regexp.MustCompile(`^(?:\d{1,30}|v1_[A-Za-z0-9_-]{8,128})$`)

	socialCacheMu    sync.RWMutex
	seriesVIDCache   = map[string][]string{}
	seriesTokenCache = map[string][]string{}
)

const maxSocialCacheEntries = 256

func isObfuscatedEpisodeToken(s string) bool {
	return strings.HasPrefix(s, "v1_") && episodeTokenPattern.MatchString(s)
}

func rememberSeriesVIDs(seriesID string, vids []string) {
	if seriesID == "" || len(vids) == 0 {
		return
	}
	cp := append([]string(nil), vids...)
	socialCacheMu.Lock()
	if len(seriesVIDCache) >= maxSocialCacheEntries {
		clear(seriesVIDCache)
	}
	seriesVIDCache[seriesID] = cp
	socialCacheMu.Unlock()
}

func lookupSeriesVIDIndex(seriesID, vid string) int {
	socialCacheMu.RLock()
	vids := seriesVIDCache[seriesID]
	socialCacheMu.RUnlock()
	for i, v := range vids {
		if v == vid {
			return i
		}
	}
	return -1
}

func rememberSeriesTokens(seriesID string, tokens []string) {
	if seriesID == "" {
		return
	}
	cp := append([]string(nil), tokens...)
	socialCacheMu.Lock()
	if len(seriesTokenCache) >= maxSocialCacheEntries {
		clear(seriesTokenCache)
	}
	seriesTokenCache[seriesID] = cp
	socialCacheMu.Unlock()
}

func lookupSeriesTokens(seriesID string) ([]string, bool) {
	socialCacheMu.RLock()
	tokens, ok := seriesTokenCache[seriesID]
	socialCacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	return append([]string(nil), tokens...), true
}

func resetSocialCaches() {
	socialCacheMu.Lock()
	clear(seriesVIDCache)
	clear(seriesTokenCache)
	socialCacheMu.Unlock()
}

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	n, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	if err != nil {
		n = 0
	}
	*f = flexFloat(n)
	return nil
}

type rawReviews struct {
	TotalCount flexInt `json:"total_count"`
	Reviews    []struct {
		CreateTime flexInt   `json:"create_time"`
		DiggCount  flexInt   `json:"digg_count"`
		Rating     flexFloat `json:"rating"`
		UserName   string    `json:"user_name"`
		UserAvatar string    `json:"user_avatar"`
		Content    string    `json:"content"`
	} `json:"reviews"`
}

func (r rawReviews) reviews() Reviews {
	out := Reviews{Total: int(r.TotalCount)}
	for _, x := range r.Reviews {
		content := emojiCodes.Replace(strings.TrimSpace(x.Content))
		if content == "" {
			continue
		}
		rv := Review{Author: strings.TrimSpace(x.UserName), Avatar: imageURL(x.UserAvatar), Content: content,
			Likes: int(x.DiggCount), Rating: float64(x.Rating)}
		if x.CreateTime > 0 {
			rv.Time = time.Unix(int64(x.CreateTime), 0)
		}
		out.Items = append(out.Items, rv)
	}
	out.Total = max(out.Total, len(out.Items))
	return out
}

// emojiCodes are the app's stickers that comments write as [名字], as the
// emoji closest to them; others stay as written.
var emojiCodes = strings.NewReplacer(
	"[爱慕]", "🥰", "[爽]", "😆", "[舔屏]", "🤤", "[飞吻]", "😘", "[鼓掌]", "👏", "[探究]", "🧐",
	"[奸笑]", "😏", "[捂脸]", "🤦", "[大笑]", "😄", "[微笑]", "🙂", "[流泪]", "😢", "[大哭]", "😭",
	"[哭哭]", "😢", "[泪奔]", "😭", "[害羞]", "😊", "[色]", "😍", "[比心]", "🫶", "[爱心]", "❤️",
	"[心碎]", "💔", "[生气]", "😠", "[发怒]", "😡", "[震惊]", "😱", "[惊讶]", "😮", "[疑问]", "❓",
	"[思考]", "🤔", "[赞]", "👍", "[点赞]", "👍", "[强]", "💪", "[OK]", "👌", "[可怜]", "🥺",
	"[委屈]", "🥺", "[呲牙]", "😁", "[笑哭]", "😂", "[捂嘴笑]", "🤭", "[憨笑]", "😄", "[吃瓜]", "🍉",
	"[玫瑰]", "🌹", "[666]", "6️⃣6️⃣6️⃣", "[酷拽]", "😎", "[白眼]", "🙄", "[尴尬]", "😅", "[晕]", "😵",
	"[再见]", "👋", "[抱抱]", "🤗", "[顶帖]", "🔝", "[星星眼]", "🤩", "[送心]", "💝", "[调皮]", "😜",
)

// imageURL keeps a picture's URL when it is the web's, over https.
func imageURL(s string) string {
	s = cleanURL(s)
	if rest, ok := strings.CutPrefix(s, "http://"); ok {
		s = "https://" + rest
	}
	if !strings.HasPrefix(s, "https://") {
		return ""
	}
	return s
}

// Info loads a series' standing, cast and comments from its public page.
func Info(ctx context.Context, seriesID string) (*SeriesInfo, error) {
	if !seriesIDPattern.MatchString(seriesID) {
		return nil, errors.New("剧集编号无效")
	}
	html, err := get(ctx, SiteOrigin+"/detail?series_id="+seriesID, "text/html")
	if err != nil {
		if isHTTPNotFound(err) {
			return nil, errors.New("官网暂未收录该剧评论")
		}
		return nil, err
	}
	var router struct {
		LoaderData struct {
			Page *struct {
				SeriesDetail struct {
					SeriesID    string   `json:"series_id"`
					Tags        []string `json:"tags"`
					VIDList     []string `json:"vid_list"`
					FirstShown  flexInt  `json:"first_visible_time"`
					Celebrities []struct {
						Nickname string `json:"nickname"`
						Avatar   string `json:"avatar"`
						SubTitle string `json:"sub_title"`
					} `json:"celebrities"`
				} `json:"seriesDetail"`
				Social struct {
					Rating      flexFloat             `json:"rating"`
					RatingCount flexInt               `json:"rating_count"`
					Likes       flexInt               `json:"series_like_count"`
					Favorites   flexInt               `json:"series_favorite_count"`
					Heat        struct{ Text string } `json:"hot_score_data"`
					Reviews     rawReviews            `json:"reviews"`
				} `json:"seriesSocialInfo"`
			} `json:"detail_page"`
		} `json:"loaderData"`
	}
	if err := readRouterData(html, &router); err != nil {
		return nil, err
	}
	p := router.LoaderData.Page
	if p == nil || p.SeriesDetail.SeriesID != seriesID {
		return nil, errors.New("页面未找到剧集信息")
	}
	var tokens []string
	for _, rawToken := range p.SeriesDetail.VIDList {
		tok := strings.TrimSpace(rawToken)
		if episodeTokenPattern.MatchString(tok) {
			tokens = append(tokens, tok)
		}
	}
	rememberSeriesTokens(seriesID, tokens)
	s := p.Social
	info := &SeriesInfo{Rating: float64(s.Rating), RatingCount: int(s.RatingCount), Likes: int(s.Likes),
		Favorites: int(s.Favorites), Heat: strings.TrimSpace(s.Heat.Text), Tags: p.SeriesDetail.Tags,
		Reviews: s.Reviews.reviews(), EpisodeTokens: tokens}
	if t := int64(p.SeriesDetail.FirstShown); t > 0 {
		info.FirstShown = time.Unix(t, 0)
	}
	for _, c := range p.SeriesDetail.Celebrities {
		if name := strings.TrimSpace(c.Nickname); name != "" {
			info.Cast = append(info.Cast, Celebrity{Name: name, Avatar: imageURL(c.Avatar), Role: strings.TrimSpace(c.SubTitle)})
		}
	}
	return info, nil
}

// Episode loads an episode's likes and comments from its public page. It
// returns ErrLocked for the episodes the site does not show.
func Episode(ctx context.Context, seriesID, vid string) (*EpisodeInfo, error) {
	return EpisodeAt(ctx, seriesID, -1, vid)
}

// EpisodeAt loads an episode's likes and comments from its public page using
// the website's obfuscated v1_ player token for episodeIndex (0-based) when
// available, falling back to vid directly. Episodes beyond the site's preview
// window return ErrLocked instead of surfacing HTTP 404.
func EpisodeAt(ctx context.Context, seriesID string, episodeIndex int, vid string) (*EpisodeInfo, error) {
	if !seriesIDPattern.MatchString(seriesID) {
		return nil, errors.New("剧集编号无效")
	}
	vid = strings.TrimSpace(vid)
	if vid != "" && !episodeTokenPattern.MatchString(vid) {
		return nil, errors.New("剧集编号无效")
	}
	if vid == "" && episodeIndex < 0 {
		return nil, errors.New("剧集编号无效")
	}
	if isObfuscatedEpisodeToken(vid) {
		return fetchEpisodePage(ctx, seriesID, vid)
	}

	idx := episodeIndex
	if idx < 0 && vid != "" {
		idx = lookupSeriesVIDIndex(seriesID, vid)
	}
	if idx >= 0 {
		tokens, ok := lookupSeriesTokens(seriesID)
		if !ok {
			if info, err := Info(ctx, seriesID); err == nil {
				tokens, ok = info.EpisodeTokens, true
			}
		}
		if ok && len(tokens) > 0 {
			if idx >= len(tokens) {
				return nil, ErrLocked
			}
			return fetchEpisodePage(ctx, seriesID, tokens[idx])
		}
	}

	if vid == "" {
		return nil, ErrLocked
	}
	return fetchEpisodePage(ctx, seriesID, vid)
}

func fetchEpisodePage(ctx context.Context, seriesID, token string) (*EpisodeInfo, error) {
	html, err := get(ctx, SiteOrigin+"/player/"+seriesID+"/"+token, "text/html")
	if err != nil {
		if isHTTPNotFound(err) {
			return nil, ErrLocked
		}
		return nil, err
	}
	var router struct {
		LoaderData map[string]json.RawMessage `json:"loaderData"`
	}
	if err := readRouterData(html, &router); err != nil {
		return nil, err
	}
	var data struct {
		SeriesID string `json:"series_id"`
		VID      string `json:"vid"`
		Social   *struct {
			Likes   flexInt    `json:"episode_like_count"`
			Reviews rawReviews `json:"reviews"`
		} `json:"episodeSocialInfo"`
	}
	raw, ok := router.LoaderData["player_(series_id)/(vid)/page"]
	if !ok {
		// The website migrated player episode URLs to obfuscated v1_ tokens;
		// numeric App VIDs now render only the layout shell without page data.
		if _, hasLayout := router.LoaderData["player_(series_id)/(vid)/layout"]; hasLayout {
			return nil, ErrLocked
		}
		if _, hasLayout := router.LoaderData["player_layout"]; hasLayout {
			return nil, ErrLocked
		}
		return nil, errors.New("页面未找到分集信息")
	}
	if json.Unmarshal(raw, &data) != nil || data.SeriesID != seriesID {
		return nil, errors.New("页面未找到分集信息")
	}
	// A locked episode sends to the first one, with pc_locked_episode.
	if data.VID != token || data.Social == nil {
		return nil, ErrLocked
	}
	return &EpisodeInfo{Likes: int(data.Social.Likes), Reviews: data.Social.Reviews.reviews()}, nil
}
