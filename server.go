package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"smovie/internal/hongguo"
)

var (
	vidPattern            = regexp.MustCompile(`^\d{1,30}$`)
	keyPattern            = regexp.MustCompile(`^\d{1,30}(_\d{1,5})?$`) // see mediaKey
	errPlayerAuthRequired = errors.New("player auth required")
	playerRedactURLRe     = regexp.MustCompile(`https?://[^\s"'<>]+`)
	playerRedactCookieRe  = regexp.MustCompile(`(?i)\b(sessionid_ss|sessionid|sid_tt|sid_guard|uid_tt_ss|uid_tt|odin_tt|passport_csrf_token|token)\s*=\s*[^;\s,'"&]+`)
	playerRedactHeaderRe  = regexp.MustCompile(`(?i)\b(cookie|authorization|x-tt-token|x-tt-passport-csrf-token)\s*:\s*[^\r\n]+`)
)

func redactPlayerError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = playerRedactURLRe.ReplaceAllString(msg, "[地址]")
	msg = playerRedactCookieRe.ReplaceAllString(msg, "$1=[已隐藏]")
	msg = playerRedactHeaderRe.ReplaceAllString(msg, "$1: [已隐藏]")
	msg = strings.NewReplacer("\r", " ", "\n", " ").Replace(msg)
	return strings.TrimSpace(msg)
}

func formatPlayerAuthError(err error) string {
	msg := redactPlayerError(err)
	prefix := errPlayerAuthRequired.Error()
	if strings.HasPrefix(msg, prefix) {
		msg = strings.TrimSpace(strings.TrimPrefix(msg, prefix))
		msg = strings.TrimSpace(strings.TrimLeft(msg, ":：-"))
	}
	if msg == "" {
		return "请先登录红果账号"
	}
	return msg
}

type playerAccountState struct {
	SignedIn bool   `json:"signedIn"`
	Nickname string `json:"nickname,omitempty"`
}

type playerDanmakuPost struct {
	SeriesID   string `json:"seriesId"`
	VID        string `json:"vid"`
	Text       string `json:"text"`
	OffsetMS   int64  `json:"offsetMs"`
	DurationMS int64  `json:"durationMs"`
}

// episodeInfo is the episode the player page shows.
type episodeInfo struct {
	VID string `json:"vid"`
	Key string `json:"key"` // of its media, of the quality chosen
	// SeriesID is the series', which the danmaku API asks for.
	SeriesID string  `json:"seriesId"`
	Ep       int     `json:"ep"`
	Total    int     `json:"total"`
	Title    string  `json:"title"`
	Poster   string  `json:"poster"`
	Start    float64 `json:"start,omitempty"` // seconds to pick up at
	// HoldLock is the setting: a held key locks 2x after 3 seconds.
	HoldLock bool `json:"holdLock,omitempty"`
	// AutoNext is the setting: an episode that ends goes on to the next.
	AutoNext bool `json:"autoNext,omitempty"`
}

// feedMeta is the current drama metadata shown in the top-right glass card
// when the video is paused in feed mode.
type feedMeta struct {
	Active    bool     `json:"active"`
	Channel   string   `json:"channel,omitempty"`
	Index     int      `json:"index"`
	Total     int      `json:"total"`
	SeriesID  string   `json:"seriesId,omitempty"`
	Title     string   `json:"title,omitempty"`
	Cover     string   `json:"cover,omitempty"`
	Intro     string   `json:"intro,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	EpLabel   string   `json:"epLabel,omitempty"`
	HasNextEp bool     `json:"hasNextEp,omitempty"`
	NextEpNum int      `json:"nextEpNum,omitempty"`
	InMyList  bool     `json:"inMyList,omitempty"`
	Pending   bool     `json:"pending,omitempty"`
	Err       string   `json:"err,omitempty"`
}

// playerEvents is what the player page tells the app.
type playerEvents struct {
	step  func(vid string, delta int, ended bool)
	retry func(vid string)
	meta  func(vid string, width, height int)
	// fullScreen asks for the player to fill the screen: "on", "off" or
	// "toggle"; or "panel" for the panel beside it.
	fullScreen func(to string)
	// progress tells where vid is, of its duration, and that it ended.
	progress func(vid string, pos, dur float64, ended bool)
	// quality chooses the resolution to play, px the shorter side, while
	// vid plays at pos.
	quality func(vid string, px int, pos float64)
	// feedStep switches to the previous (-1) or next (+1) drama in feed mode.
	feedStep func(delta int)
	// feedAction handles actions from the paused feed overlay card.
	feedAction func(action, value string)
	// accountStatus reports the current Hongguo account sign-in state.
	accountStatus func() playerAccountState
	// openLogin asks the host to open the QR login dialog.
	openLogin func()
	// postDanmaku posts a timeline danmaku comment through the host account.
	postDanmaku func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error)
}

// mediaServer serves the player page and the decrypted episodes to the
// web view on a loopback port: WebKit plays <video> from http with Range
// requests, which it does not ask of custom schemes reliably.
//
// The page loads once and stays: the app switches episodes inside it, so
// that the player keeps full screen, its volume and its speed.
type mediaServer struct {
	base   string
	lib    *library
	events playerEvents

	// hostFS is whether the app puts the player in full screen, rather
	// than the page itself: see app.hostFullScreen.
	hostFS atomic.Bool

	mu      sync.Mutex
	current episodeInfo
	feed    feedMeta
	danmaku map[string]*danmakuEntry // by vid
}

// danmakuEntry is an episode's danmaku, loaded once and kept a while.
type danmakuEntry struct {
	done  chan struct{}
	at    time.Time
	items []hongguo.Danmaku
	err   error
}

// fetchDanmaku is hongguo.FetchDanmaku; tests stand in for it.
var fetchDanmaku = hongguo.FetchDanmaku

const (
	danmakuKeep     = 10 * time.Minute
	danmakuKeepFail = 15 * time.Second
	danmakuKept     = 32 // episodes
)

// episodeDanmaku loads vid's danmaku, sharing one load between the
// requests that ask at once.
func (s *mediaServer) episodeDanmaku(seriesID, vid string) ([]hongguo.Danmaku, error) {
	s.mu.Lock()
	e := s.danmaku[vid]
	if e != nil {
		select {
		case <-e.done:
			keep := danmakuKeep
			if e.err != nil {
				keep = danmakuKeepFail
			}
			if time.Since(e.at) > keep {
				e = nil
			}
		default:
		}
	}
	if e == nil {
		e = &danmakuEntry{done: make(chan struct{})}
		if s.danmaku == nil || len(s.danmaku) >= danmakuKept {
			s.danmaku = map[string]*danmakuEntry{}
		}
		s.danmaku[vid] = e
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			e.items, e.err = fetchDanmaku(ctx, seriesID, vid)
			e.at = time.Now()
			close(e.done)
		}()
	}
	s.mu.Unlock()
	<-e.done
	s.mu.Lock()
	items := append([]hongguo.Danmaku(nil), e.items...)
	err := e.err
	s.mu.Unlock()
	return items, err
}

// appendDanmaku inserts a newly posted danmaku into the cached episode list
// in ascending Time order when the episode's danmaku has already finished loading.
func (s *mediaServer) appendDanmaku(vid string, item hongguo.Danmaku) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.danmaku[vid]
	if e == nil {
		return
	}
	select {
	case <-e.done:
	default:
		return
	}
	if e.err != nil {
		return
	}
	idx := sort.Search(len(e.items), func(i int) bool {
		return e.items[i].Time > item.Time
	})
	e.items = append(e.items, hongguo.Danmaku{})
	copy(e.items[idx+1:], e.items[idx:])
	e.items[idx] = item
}

func startMediaServer(lib *library, events playerEvents) (*mediaServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &mediaServer{base: "http://" + ln.Addr().String(), lib: lib, events: events}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /player", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		muted := "false"
		if os.Getenv("SMOVIE_MUTED") != "" {
			muted = "true" // for automated runs
		}
		_, _ = strings.NewReplacer("{{MUTED}}", muted,
			"{{HOST_FS}}", strconv.FormatBool(s.hostFS.Load()),
			"{{CUSTOM}}", strconv.FormatBool(customControls()),
			"{{HIGH_RATE_MSE}}", strconv.FormatBool(highRateMSE())).WriteString(w, playerHTML)
	})
	mux.HandleFunc("GET /media/{file}", s.media)
	mux.HandleFunc("GET /current", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		cur := s.current
		s.mu.Unlock()
		writeJSON(w, cur)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("v")
		if !keyPattern.MatchString(key) {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, s.lib.status(key))
	})
	mux.HandleFunc("GET /danmaku", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		sid, vid := q.Get("s"), q.Get("v")
		if !vidPattern.MatchString(sid) || !vidPattern.MatchString(vid) {
			http.NotFound(w, r)
			return
		}
		items, err := s.episodeDanmaku(sid, vid)
		res := struct {
			Items []hongguo.Danmaku `json:"items"`
			Error string            `json:"error,omitempty"`
		}{Items: items}
		if res.Items == nil {
			res.Items = []hongguo.Danmaku{}
		}
		if err != nil {
			res.Error = err.Error()
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("GET /account/status", func(w http.ResponseWriter, r *http.Request) {
		st := playerAccountState{}
		if s.events.accountStatus != nil {
			st = s.events.accountStatus()
		}
		writeJSON(w, st)
	})
	mux.HandleFunc("POST /account/login", func(w http.ResponseWriter, r *http.Request) {
		if s.events.openLogin != nil {
			s.events.openLogin()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /danmaku", func(w http.ResponseWriter, r *http.Request) {
		type danmakuPostResp struct {
			OK        bool             `json:"ok"`
			Code      string           `json:"code,omitempty"`
			Error     string           `json:"error,omitempty"`
			CommentID string           `json:"commentId,omitempty"`
			Item      *hongguo.Danmaku `json:"item,omitempty"`
		}
		const maxDanmakuBody = 8192
		body, err := io.ReadAll(io.LimitReader(r.Body, maxDanmakuBody+1))
		if err != nil || len(body) > maxDanmakuBody {
			writeJSONStatus(w, http.StatusBadRequest, danmakuPostResp{
				OK:    false,
				Code:  "INVALID",
				Error: "请求内容无效或过大",
			})
			return
		}
		var req playerDanmakuPost
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSONStatus(w, http.StatusBadRequest, danmakuPostResp{
				OK:    false,
				Code:  "INVALID",
				Error: "请求格式无效",
			})
			return
		}
		if !vidPattern.MatchString(req.SeriesID) || !vidPattern.MatchString(req.VID) {
			writeJSONStatus(w, http.StatusBadRequest, danmakuPostResp{
				OK:    false,
				Code:  "INVALID",
				Error: "当前剧集参数无效",
			})
			return
		}
		req.Text = strings.TrimSpace(req.Text)
		if req.Text == "" || utf8.RuneCountInString(req.Text) > 50 {
			writeJSONStatus(w, http.StatusBadRequest, danmakuPostResp{
				OK:    false,
				Code:  "INVALID",
				Error: "弹幕内容需为 1–50 个字",
			})
			return
		}
		for _, ch := range req.Text {
			if (ch < 0x20 && ch != '\n') || (ch >= 0x7f && ch <= 0x9f) {
				writeJSONStatus(w, http.StatusBadRequest, danmakuPostResp{
					OK:    false,
					Code:  "INVALID",
					Error: "弹幕内容包含不支持的控制字符",
				})
				return
			}
		}
		if req.OffsetMS < 0 {
			req.OffsetMS = 0
		}
		if s.events.postDanmaku == nil {
			writeJSONStatus(w, http.StatusUnauthorized, danmakuPostResp{
				OK:    false,
				Code:  "AUTH_REQUIRED",
				Error: "请先登录红果账号",
			})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		item, commentID, err := s.events.postDanmaku(ctx, req)
		if err != nil {
			if errors.Is(err, errPlayerAuthRequired) {
				writeJSONStatus(w, http.StatusUnauthorized, danmakuPostResp{
					OK:    false,
					Code:  "AUTH_REQUIRED",
					Error: formatPlayerAuthError(err),
				})
				return
			}
			msg := redactPlayerError(err)
			if msg == "" {
				msg = "弹幕发送失败"
			}
			writeJSONStatus(w, http.StatusBadGateway, danmakuPostResp{
				OK:    false,
				Code:  "ERROR",
				Error: msg,
			})
			return
		}
		if item.Text == "" {
			item.Text = req.Text
		}
		if item.Color == "" {
			item.Color = "#FFFFFF"
		}
		s.appendDanmaku(req.VID, item)
		writeJSONStatus(w, http.StatusOK, danmakuPostResp{
			OK:        true,
			CommentID: commentID,
			Item:      &item,
		})
	})
	mux.HandleFunc("GET /qualities", func(w http.ResponseWriter, r *http.Request) {
		vid := r.URL.Query().Get("v")
		if !vidPattern.MatchString(vid) {
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		writeJSON(w, s.lib.qualities(ctx, vid))
	})
	mux.HandleFunc("POST /quality", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		px, err1 := strconv.Atoi(q.Get("q"))
		pos, err2 := strconv.ParseFloat(q.Get("t"), 64)
		if vid := q.Get("v"); vidPattern.MatchString(vid) && err1 == nil && px >= 0 && px < 100000 && err2 == nil && pos >= 0 {
			s.events.quality(vid, px, pos)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /step", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if vid := q.Get("v"); vidPattern.MatchString(vid) {
			switch q.Get("to") {
			case "prev":
				s.events.step(vid, -1, false)
			case "next":
				s.events.step(vid, 1, false)
			case "ended":
				s.events.step(vid, 1, true)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /retry", func(w http.ResponseWriter, r *http.Request) {
		if vid := r.URL.Query().Get("v"); vidPattern.MatchString(vid) {
			s.events.retry(vid)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /meta", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		width, _ := strconv.Atoi(q.Get("w"))
		height, _ := strconv.Atoi(q.Get("h"))
		if vid := q.Get("v"); vidPattern.MatchString(vid) && width > 0 && height > 0 {
			s.events.meta(vid, width, height)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /fullscreen", func(w http.ResponseWriter, r *http.Request) {
		switch to := r.URL.Query().Get("to"); to {
		case "on", "off", "toggle", "panel":
			s.events.fullScreen(to)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /feed", func(w http.ResponseWriter, r *http.Request) {
		if s.events.feedStep != nil {
			switch r.URL.Query().Get("to") {
			case "prev":
				s.events.feedStep(-1)
			case "next":
				s.events.feedStep(1)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /feed/state", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		fm := s.feed
		s.mu.Unlock()
		writeJSON(w, fm)
	})
	mux.HandleFunc("POST /feed/action", func(w http.ResponseWriter, r *http.Request) {
		if s.events.feedAction != nil {
			q := r.URL.Query()
			s.events.feedAction(q.Get("a"), q.Get("v"))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /progress", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		pos, err1 := strconv.ParseFloat(q.Get("t"), 64)
		dur, err2 := strconv.ParseFloat(q.Get("d"), 64)
		if vid := q.Get("v"); vidPattern.MatchString(vid) && err1 == nil && err2 == nil && pos >= 0 && dur > 0 {
			s.events.progress(vid, min(pos, dur), dur, q.Get("ended") != "")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	go http.Serve(ln, mux)
	return s, nil
}

// customControls is whether the player draws its own controls, which it
// does everywhere; SMOVIE_NATIVE_CONTROLS=1 shows WebKit's on macOS.
func customControls() bool {
	return runtime.GOOS != "darwin" || os.Getenv("SMOVIE_NATIVE_CONTROLS") == ""
}

// highRateMSE reports whether the platform's WebView needs Media Source
// Extensions (fMP4) to play rates above 2x smoothly. On macOS, WKWebView's
// AVPlayer pipeline drops to keyframes only above 2.0x, whereas MSE uses
// AVSampleBufferDisplayLayer and renders all frames smoothly.
func highRateMSE() bool {
	return runtime.GOOS == "darwin"
}

func writeJSON(w http.ResponseWriter, v any) {
	writeJSONStatus(w, http.StatusOK, v)
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *mediaServer) playerURL() string { return s.base + "/player" }

// setCurrent records the episode the page should show, which it reads as
// it loads; the app also tells a loaded page at once.
func (s *mediaServer) setCurrent(info episodeInfo) {
	s.mu.Lock()
	s.current = info
	s.mu.Unlock()
}

// setFeedMeta records the feed overlay metadata for the player page.
func (s *mediaServer) setFeedMeta(fm feedMeta) {
	s.mu.Lock()
	s.feed = fm
	s.mu.Unlock()
}

// setPrefs changes the settings the page reads with the episode.
func (s *mediaServer) setPrefs(holdLock, autoNext bool) {
	s.mu.Lock()
	s.current.HoldLock, s.current.AutoNext = holdLock, autoNext
	s.mu.Unlock()
}

// currentKey is the media key of the episode the page shows.
func (s *mediaServer) currentKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current.Key
}

func (s *mediaServer) media(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	fmp4 := strings.HasSuffix(file, ".fmp4")
	var vid string
	if fmp4 {
		vid = strings.TrimSuffix(file, ".fmp4")
	} else {
		vid = strings.TrimSuffix(file, ".mp4")
	}
	if !keyPattern.MatchString(vid) {
		http.NotFound(w, r)
		return
	}
	if fmp4 {
		if s.lib.cached(vid) {
			writeFMP4Stream(w, r, s.lib.path(vid), nil)
			return
		}
		if j := s.lib.streaming(vid); j != nil {
			writeFMP4Stream(w, r, s.lib.path(vid), j)
			return
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	if s.lib.cached(vid) {
		http.ServeFile(w, r, s.lib.path(vid))
		return
	}
	if j := s.lib.streaming(vid); j != nil {
		serveGrowing(w, r, j, s.lib.path(vid))
		return
	}
	http.NotFound(w, r)
}

// serveGrowing serves a file that a job writes in place, of the size it
// will have, answering a range as its bytes come.
func serveGrowing(w http.ResponseWriter, r *http.Request, j *job, path string) {
	total := j.total.Load()
	start, end, ok := parseRange(r.Header.Get("Range"), total)
	if !ok {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(total, 10))
		http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(end-start, 10))
	if r.Header.Get("Range") != "" {
		h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end-1, 10)+"/"+strconv.FormatInt(total, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	buf := make([]byte, 256<<10)
	for at := start; at < end; {
		changed := j.changed()
		ready := j.ready.Load()
		if at >= ready {
			if j.Finished() {
				if j.err != nil || j.ready.Load() <= at {
					panic(http.ErrAbortHandler) // the player sees it fail
				}
				continue
			}
			select {
			case <-changed:
				continue
			case <-r.Context().Done():
				return
			}
		}
		n, err := f.ReadAt(buf[:min(int64(len(buf)), ready-at, end-at)], at)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			at += int64(n)
		}
		if err != nil && n == 0 {
			panic(http.ErrAbortHandler)
		}
	}
}

// parseRange reads a Range header of one range, returning the bytes it
// asks for, [start, end), and all of them for none.
func parseRange(v string, total int64) (start, end int64, ok bool) {
	if v == "" {
		return 0, total, true
	}
	spec, found := strings.CutPrefix(v, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	a, b, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, 0, false
	}
	if a == "" { // the last b bytes
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		return max(total-n, 0), total, true
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 || start >= total {
		return 0, 0, false
	}
	end = total
	if b != "" {
		last, err := strconv.ParseInt(b, 10, 64)
		if err != nil || last < start {
			return 0, 0, false
		}
		end = min(last+1, total)
	}
	return start, end, true
}

// playerHTML plays episodes with controls of its own, of frosted glass,
// laid out as video sites have them: the progress bar along the top, and
// below it play, volume and time at the left; danmaku, quality, speed and
// full screen at the right. Previous and next answer the media keys
// through Media Session; and full screen, which for a <video> would leave
// the controls behind, is the page's.
const playerHTML = `<!doctype html>
<html><head><meta charset="utf-8">
<style>
:root{--ease-out:cubic-bezier(0.23,1,0.32,1)}
*{box-sizing:border-box}
html,body{margin:0;height:100%;background:#000;overflow:hidden;color:#fff;
  font-family:-apple-system,"PingFang SC","Segoe UI","Microsoft YaHei",sans-serif;-webkit-user-select:none;user-select:none}
video{position:fixed;inset:0;width:100%;height:100%;object-fit:contain;background:#000;outline:none}
/* The two <video>s: one plays, the other holds the next episode, unseen.
   Their order stays, as moving a video's layer stalls it: the upper one
   only shows or doesn't. */
#v2{opacity:0;will-change:opacity;pointer-events:none}
#v2.shown{opacity:1;pointer-events:auto}
/* the last frame of an episode, held while the next one starts */
#freeze{position:fixed;inset:0;width:100%;height:100%;pointer-events:none;opacity:0;will-change:opacity}
#freeze.show{opacity:1}
button{font:inherit;color:inherit;border:0;cursor:pointer}
.side{position:fixed;top:50%;width:48px;height:72px;margin-top:-56px;border-radius:12px;
  background:rgba(0,0,0,.42);-webkit-backdrop-filter:blur(14px) saturate(1.4);display:flex;flex-direction:column;
  align-items:center;justify-content:center;gap:2px;opacity:0;transition:opacity .25s,background .15s,transform .15s;pointer-events:none}
body.active .side{opacity:1;pointer-events:auto}
.side:hover{background:rgba(229,9,20,.92)}
.side:active{transform:scale(.94)}
.side span{font-size:10px;opacity:.9}
.side[hidden]{display:none}
#prev{left:12px} #next{right:12px}
.center{position:fixed;inset:0;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:12px;
  background:rgba(0,0,0,.6);text-align:center;padding:24px}
.center[hidden]{display:none}
.center h2{margin:0;font-size:20px}
.center p{margin:0;font-size:13px;color:#bbb}
.spinner{width:36px;height:36px;border:3px solid rgba(255,255,255,.2);border-top-color:#e50914;border-radius:50%;animation:spin .8s linear infinite}
@keyframes spin{to{transform:rotate(360deg)}}
.progress{width:min(240px,60%);height:4px;border-radius:2px;background:rgba(255,255,255,.2);overflow:hidden}
.progress div{height:100%;width:0;background:#e50914;transition:width .2s}
.pill{display:inline-flex;align-items:center;gap:8px;padding:10px 22px;border-radius:6px;font-size:15px;font-weight:700;background:rgba(109,109,110,.7)}
.pill.primary{background:#fff;color:#000}
.pill[hidden]{display:none}
#hold{position:fixed;left:50%;top:18px;transform:translateX(-50%);display:flex;align-items:center;gap:6px;padding:7px 16px;border-radius:18px;
  background:rgba(0,0,0,.6);-webkit-backdrop-filter:blur(12px);font-size:14px;font-weight:700;opacity:0;transition:opacity .15s;pointer-events:none}
#hold.show{opacity:1}
#hold i{font-style:normal;letter-spacing:-3px;animation:pulse .8s ease-in-out infinite}
#hold svg{width:14px;height:14px;display:none}
#hold.locked svg{display:block}
#hold.locked i{animation:none}
@keyframes pulse{50%{opacity:.35}}
/* --- danmaku: comments floating right to left over the top of the picture --- */
#dm{position:fixed;left:0;right:0;top:0;height:46%;overflow:hidden;pointer-events:none;contain:strict}
body.nodm #dm{display:none}
#dm span{position:absolute;left:0;top:0;white-space:nowrap;font-weight:700;line-height:1;will-change:transform;
  text-shadow:0 0 1px #000,0 0 1px #000,0 1px 2px rgba(0,0,0,.8);opacity:.92}
#dm span.dm-mine{padding:2px 9px;border-radius:999px;border:1px solid rgba(255,255,255,.58);background:rgba(0,0,0,.32)}
#dm span b{font-weight:400;font-family:"Apple Color Emoji","Segoe UI Emoji","Noto Color Emoji",sans-serif;padding:0 .05em;text-shadow:none}
.dm-off,body.nodm .dm-on{display:none} body.nodm .dm-off{display:block}
#toast{position:fixed;left:50%;top:50%;transform:translate(-50%,-50%);padding:8px 16px;border-radius:10px;background:rgba(0,0,0,.75);
  font-size:13px;opacity:0;transition:opacity .25s;pointer-events:none}
#toast.show{opacity:1}
/* --- the custom controls (CUSTOM) --- */
#bar{display:none}
body.custom #bar{display:flex;flex-direction:column}
body.custom .side{display:none}
body.custom:not(.active):not(.paused):not(.dm-typing){cursor:none}
#bar{position:fixed;left:12px;right:12px;bottom:12px;padding:3px 8px;border-radius:12px;background:rgba(36,36,38,.58);
  -webkit-backdrop-filter:blur(24px) saturate(1.8);backdrop-filter:blur(24px) saturate(1.8);
  box-shadow:0 8px 30px rgba(0,0,0,.35),inset 0 0 0 .5px rgba(255,255,255,.12);
  opacity:0;transform:translateY(6px);pointer-events:none;
  transition:opacity .24s var(--ease-out),transform .24s var(--ease-out),padding .24s var(--ease-out),border-radius .24s var(--ease-out),background .24s var(--ease-out)}
body.paused #bar,body.active #bar,body.dm-typing #bar{opacity:1;transform:translateY(0);pointer-events:auto}
body.active #bar,body.dm-typing #bar{padding:4px 8px 6px;border-radius:20px;background:rgba(36,36,38,.62)}
#seek{display:flex;align-items:center;min-width:0;padding:0 8px}
#ctrls-wrap{height:0;overflow:hidden;pointer-events:none;transition:height .24s var(--ease-out)}
body.active #ctrls-wrap,body.dm-typing #ctrls-wrap{height:36px;pointer-events:auto}
#bar.menu-open #ctrls-wrap{overflow:visible}
#ctrls{display:flex;align-items:center;justify-content:space-between;column-gap:8px;height:36px;
  opacity:0;transform:translateY(6px);
  transition:opacity .12s var(--ease-out),transform .18s var(--ease-out)}
body.active #ctrls,body.dm-typing #ctrls{opacity:1;transform:translateY(0);
  transition:opacity .18s var(--ease-out) .05s,transform .24s var(--ease-out)}
.grp{display:flex;align-items:center;gap:4px;flex:none}
#dm-bar{display:flex;align-items:center;flex:none;height:28px;margin-right:2px;border-radius:14px;overflow:hidden;
  background:rgba(255,255,255,.075);box-shadow:inset 0 0 0 .5px rgba(255,255,255,.09);
  transition:background .18s var(--ease-out),box-shadow .18s var(--ease-out)}
#dm-bar:hover{background:rgba(255,255,255,.115);box-shadow:inset 0 0 0 .5px rgba(255,255,255,.15)}
#dm-bar:focus-within{background:rgba(255,255,255,.145);box-shadow:inset 0 0 0 .75px rgba(255,255,255,.24)}
#dm-bar #dmb{width:30px;height:28px;border-radius:14px 0 0 14px;color:rgba(255,255,255,.86)}
#dm-bar #dmb:hover{background:rgba(255,255,255,.09);color:#fff}
#dm-bar #dmb svg{width:16px;height:16px}
.dm-sep{width:1px;height:12px;flex:none;background:rgba(255,255,255,.14);pointer-events:none}
#dm-form{flex:none;width:188px;max-width:28vw;min-width:0;height:100%;display:flex;align-items:center;
  transition:width .22s var(--ease-out),opacity .15s}
#dm-form:focus-within,#dm-form.has-text{width:236px}
#dm-form.guest{cursor:pointer}
#dm-form.disabled{opacity:.45}
#dm-input{flex:1;min-width:0;height:100%;border:0;outline:none;background:transparent;padding:0 6px 0 9px;
  color:rgba(255,255,255,.94);caret-color:rgba(255,255,255,.88);font:inherit;font-size:12px;-webkit-user-select:text;user-select:text}
#dm-input::placeholder{color:rgba(255,255,255,.42)}
#dm-form.guest #dm-input{cursor:pointer;caret-color:transparent}
#dm-send{flex:none;width:22px;height:22px;margin-right:3px;padding:0;border-radius:50%;background:transparent;
  color:rgba(255,255,255,.36);display:flex;align-items:center;justify-content:center;
  transition:background .16s var(--ease-out),color .16s var(--ease-out),transform .12s var(--ease-out),opacity .15s}
#dm-send .dm-ico{width:13px;height:13px;display:block}
#dm-send .dm-lbl{display:none}
#dm-send:hover:not([disabled]){background:rgba(255,255,255,.12);color:rgba(255,255,255,.78)}
#dm-form.has-text #dm-send:not([disabled]){background:#e50914;color:#fff}
#dm-form.has-text #dm-send:hover:not([disabled]){background:#f41822;color:#fff}
#dm-send:active:not([disabled]){transform:scale(.92)}
#dm-send[disabled]{opacity:.38;cursor:default}
#dm-form.guest #dm-send{width:auto;padding:0 9px;height:22px;border-radius:11px;background:rgba(255,255,255,.1);
  font-size:11.5px;font-weight:600;color:rgba(255,255,255,.82)}
#dm-form.guest #dm-send .dm-ico{display:none}
#dm-form.guest #dm-send .dm-lbl{display:inline}
#dm-form.guest #dm-send:hover:not([disabled]){background:rgba(229,9,20,.88);color:#fff}
body.feed #dm-bar,body.feed #dm-bar:hover,body.feed #dm-bar:focus-within{background:none;box-shadow:none;height:auto;border-radius:0;margin-right:0;overflow:visible}
body.feed .dm-sep{display:none}
body.feed #dm-form{display:none}
body.feed #dm-bar #dmb{width:36px;height:36px;border-radius:18px;color:rgba(255,255,255,.92)}
body.feed #dm-bar #dmb:hover{background:rgba(255,255,255,.14);color:#fff}
body.feed #dm-bar #dmb svg{width:22px;height:22px}
.cb{position:relative;width:36px;height:36px;border-radius:18px;background:none;display:flex;align-items:center;justify-content:center;
  color:rgba(255,255,255,.92);transition:background .15s,transform .1s;flex:none}
.cb:hover{background:rgba(255,255,255,.14);color:#fff}
.cb:active{transform:scale(.9)}
.cb[disabled]{opacity:.32;pointer-events:none}
.cb svg{width:22px;height:22px}
svg{display:block}
.cb.big svg{width:26px;height:26px}
.time{font-size:13px;font-weight:600;font-variant-numeric:tabular-nums;color:rgba(255,255,255,.92);flex:none;margin-left:6px}
.track{position:relative;flex:1;min-width:40px;height:18px;cursor:pointer;touch-action:none}
.track .rail,.track .buf,.track .fill{position:absolute;left:0;top:50%;height:6px;margin-top:-3px;border-radius:3px;
  transition:height .22s var(--ease-out),margin-top .22s var(--ease-out),border-radius .22s var(--ease-out)}
body:not(.active) #prog .rail,body:not(.active) #prog .buf,body:not(.active) #prog .fill{height:4px;margin-top:-2px;border-radius:2px}
.track .rail{right:0;background:rgba(255,255,255,.22)}
.track .buf{background:rgba(255,255,255,.3);width:0}
.track .fill{background:#fff;width:0}
#prog .fill,#prog .knob{background:#ff0033}
.track .knob{position:absolute;top:50%;width:16px;height:16px;margin:-8px 0 0 -8px;border-radius:50%;background:#fff;
  box-shadow:0 1px 4px rgba(0,0,0,.4);transition:transform .22s var(--ease-out);left:0}
body:not(.active) #prog .knob{transform:scale(.75)}
.track.drag .knob{transform:scale(1.15);transition-duration:.12s}
.track.drag .rail,.track.drag .buf,.track.drag .fill{height:8px;margin-top:-4px;border-radius:4px}
@media (hover:hover) and (pointer:fine){
  body.active .track:hover .knob{transform:scale(1.15);transition-duration:.12s}
  body.active .track:hover .rail,body.active .track:hover .buf,body.active .track:hover .fill{height:8px;margin-top:-4px;border-radius:4px}
}
.tip{position:absolute;bottom:26px;padding:3px 8px;border-radius:6px;background:rgba(0,0,0,.78);font-size:12px;font-weight:600;
  font-variant-numeric:tabular-nums;transform:translateX(-50%);opacity:0;pointer-events:none;transition:opacity .12s;white-space:nowrap}
body.active .track:hover .tip,.track.drag .tip{opacity:1}
#vol{display:flex;align-items:center}
#vol .track{flex:none;width:0;min-width:0;overflow:hidden;transition:width .2s,margin .2s;margin:0}
#vol:hover .track,#vol .track.drag{width:72px;margin:0 8px 0 2px;overflow:visible}
#vol .knob{width:12px;height:12px;margin:-6px 0 0 -6px}
#spd{width:auto;min-width:44px;padding:0 8px;font-size:13px;font-weight:700;font-variant-numeric:tabular-nums}
#q{width:auto;min-width:44px;padding:0 10px;font-size:13px;font-weight:700;font-variant-numeric:tabular-nums}
#q sup{font-size:9px;font-weight:800;margin-left:1px;color:#ff5a62;vertical-align:5px}
.menu{position:absolute;bottom:46px;right:0;display:none;flex-direction:column;padding:6px;border-radius:14px;min-width:112px;
  background:rgba(36,36,38,.86);-webkit-backdrop-filter:blur(24px);backdrop-filter:blur(24px);
  box-shadow:0 10px 30px rgba(0,0,0,.45),inset 0 0 0 .5px rgba(255,255,255,.12)}
.menu.open{display:flex}
.menu button{background:none;text-align:left;padding:7px 12px 7px 28px;border-radius:8px;font-size:13px;font-weight:600;position:relative}
.menu button:hover{background:rgba(255,255,255,.14)}
.menu button.on::before{content:"";position:absolute;left:10px;top:50%;width:6px;height:6px;margin-top:-3px;border-radius:50%;background:#e50914}
.menu button,.menu .hint{white-space:nowrap}
.menu .lab{display:flex;align-items:center;gap:6px}
.menu .hint{padding:4px 12px 6px;font-size:11px;font-weight:600;color:rgba(255,255,255,.5)}
.wrap{position:relative}
.fs-exit,body.full .fs-enter{display:none} body.full .fs-exit{display:block}
.pl-pause,body.playing .pl-play{display:none} body.playing .pl-pause{display:block}
.vo-off,body.muted .vo-on{display:none} body.muted .vo-off{display:block}
/* --- the episode's title over the top left in full screen, with the
   controls; a click opens its panel beside the player --- */
#ftitle{position:fixed;left:16px;top:16px;max-width:calc(50% - 110px);display:none;padding:9px 16px;border-radius:12px;
  background:rgba(36,36,38,.62);-webkit-backdrop-filter:blur(24px) saturate(1.8);backdrop-filter:blur(24px) saturate(1.8);
  box-shadow:0 8px 30px rgba(0,0,0,.35),inset 0 0 0 .5px rgba(255,255,255,.12);
  font-size:20px;font-weight:700;line-height:1.35;text-align:left;white-space:pre;overflow:hidden;text-overflow:ellipsis;
  opacity:0;transition:opacity .24s var(--ease-out),background .15s;pointer-events:none}
body.full.hostfs #ftitle:not(:empty){display:block}
body.full.active #ftitle{opacity:1;pointer-events:auto}
body.feed #ftitle{display:none!important}
#ftitle:hover{background:rgba(64,64,66,.78)}
/* --- feed mode: full-bleed playback; info card appears top-right ONLY when paused --- */
#feed-card{position:fixed;top:16px;right:16px;width:min(344px,calc(100vw - 32px));padding:16px;border-radius:16px;
  background:rgba(20,20,24,.78);-webkit-backdrop-filter:blur(26px) saturate(1.8);backdrop-filter:blur(26px) saturate(1.8);
  box-shadow:0 16px 48px rgba(0,0,0,.55),inset 0 0 0 .5px rgba(255,255,255,.15);
  display:none;flex-direction:column;gap:11px;z-index:20;
  opacity:0;transform:translateY(-8px) scale(.98);pointer-events:none;
  transition:opacity .22s var(--ease-out),transform .22s var(--ease-out)}
body.feed #feed-card{display:flex}
body.feed.paused #feed-card{opacity:1;transform:translateY(0) scale(1);pointer-events:auto}
.fc-top{display:flex;align-items:center;justify-content:space-between;gap:8px}
.fc-chs{display:flex;align-items:center;gap:4px;flex-wrap:wrap}
.fc-ch{padding:4px 9px;border-radius:8px;font-size:12px;font-weight:600;background:rgba(255,255,255,.08);color:rgba(255,255,255,.78);transition:background .15s,color .15s}
.fc-ch:hover{background:rgba(255,255,255,.18);color:#fff}
.fc-ch.on{background:rgba(229,9,20,.28);color:#ff868c}
.fc-idx{font-size:11px;font-weight:600;color:rgba(255,255,255,.45);font-variant-numeric:tabular-nums;flex:none}
.fc-title{margin:0;font-size:18px;font-weight:800;line-height:1.28;display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden}
.fc-meta{font-size:12px;font-weight:600;color:rgba(255,176,180,.92);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.fc-intro{margin:0;font-size:12.5px;line-height:1.5;color:rgba(225,225,228,.85);display:-webkit-box;-webkit-line-clamp:3;-webkit-box-orient:vertical;overflow:hidden}
.fc-acts{display:flex;flex-direction:column;gap:8px;margin-top:2px}
.fc-primary{width:100%;height:38px;border-radius:10px;background:#e50914;color:#fff;font-size:13.5px;font-weight:700;display:flex;align-items:center;justify-content:center;gap:6px;transition:background .15s}
.fc-primary:hover{background:#f41822}
.fc-row{display:flex;gap:8px}
.fc-btn{flex:1;height:34px;border-radius:9px;background:rgba(255,255,255,.12);color:#fff;font-size:12.5px;font-weight:600;display:flex;align-items:center;justify-content:center;gap:5px;transition:background .15s}
.fc-btn:hover{background:rgba(255,255,255,.22)}
.fc-btn[disabled]{opacity:.35;pointer-events:none}
.fc-btn[hidden]{display:none}
.fc-hint{font-size:11px;color:rgba(255,255,255,.46);line-height:1.4}
#feed-cover{position:fixed;inset:0;display:none;flex-direction:column;align-items:center;justify-content:center;gap:12px;
  background:#0a0a0c;text-align:center;padding:28px;z-index:15}
#feed-cover.show{display:flex}
#feed-cover-bg{position:absolute;inset:-40px;background-size:cover;background-position:center;filter:blur(40px);opacity:.38;transform:scale(1.08);pointer-events:none}
#feed-cover-fg{position:relative;z-index:1;display:flex;flex-direction:column;align-items:center;gap:12px;max-width:460px}
#feed-cover h2{margin:0;font-size:20px;font-weight:800}
#feed-cover p{margin:0;font-size:13px;color:rgba(255,255,255,.72)}
@media (max-width:740px){
  #dm-bar,#dm-bar:hover,#dm-bar:focus-within{background:none;box-shadow:none;height:auto;border-radius:0;margin-right:0;overflow:visible}
  #dm-bar .dm-sep,#dm-form{display:none}
  #dm-bar #dmb{width:36px;height:36px;border-radius:18px;color:rgba(255,255,255,.92)}
  #dm-bar #dmb:hover{background:rgba(255,255,255,.14);color:#fff}
  #dm-bar #dmb svg{width:22px;height:22px}
}
@media (max-width:420px){ .time{display:none} }
@media (prefers-reduced-motion:reduce){
  #bar,#ctrls{transform:none}
  #bar,#ctrls-wrap,#ctrls,#dm-bar,#dm-form,.track .rail,.track .buf,.track .fill,.track .knob,#ftitle{transition-duration:.12s;transition-delay:0s}
}
</style></head>
<body>
<video id="v" controls playsinline preload="auto"></video>
<video id="v2" playsinline preload="auto"></video>
<canvas id="freeze"></canvas>
<button class="side" id="prev" title="上一集 (Shift+←)"><svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg><span>上一集</span></button>
<button class="side" id="next" title="下一集 (Shift+→)"><svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="m9 18 6-6-6-6"/></svg><span>下一集</span></button>
<div id="dm"></div>
<div class="center" id="loading" hidden>
  <div class="spinner"></div><h2 id="ltitle"></h2><p id="lsub"></p><div class="progress" id="lprog"><div></div></div>
</div>
<div class="center" id="error" hidden>
  <h2>播放失败</h2><p id="emsg"></p><button class="pill primary" id="retry">重试</button>
</div>
<div class="center" id="ended" hidden>
  <h2 id="endtitle">本集已播完</h2>
  <div style="display:flex;gap:12px"><button class="pill" id="replay">重播</button><button class="pill primary" id="endnext">下一集</button></div>
</div>
<div id="toast"></div>
<div id="feed-cover">
  <div id="feed-cover-bg"></div>
  <div id="feed-cover-fg">
    <div class="spinner" id="fc-spin"></div>
    <h2 id="fc-load-title"></h2>
    <p id="fc-load-sub"></p>
    <button class="pill primary" id="fc-retry" hidden>重试</button>
  </div>
</div>
<div id="feed-card">
  <div class="fc-top">
    <div class="fc-chs">
      <button class="fc-ch" data-ch="recommend">推荐</button>
      <button class="fc-ch" data-ch="real">真人剧</button>
      <button class="fc-ch" data-ch="comic">漫剧</button>
      <button class="fc-ch" id="fc-refresh" title="换一批">换一批</button>
    </div>
    <span class="fc-idx" id="fc-idx"></span>
  </div>
  <h3 class="fc-title" id="fc-title"></h3>
  <div class="fc-meta" id="fc-meta"></div>
  <p class="fc-intro" id="fc-intro"></p>
  <div class="fc-acts">
    <button class="fc-primary" id="fc-full">追全剧 · 选集观看 (Enter)</button>
    <div class="fc-row">
      <button class="fc-btn" id="fc-list">+ 加入片单</button>
      <button class="fc-btn" id="fc-details">剧集详情</button>
      <button class="fc-btn" id="fc-next-ep" hidden>下一集</button>
    </div>
    <div class="fc-row">
      <button class="fc-btn" id="fc-prev">↑ 上一部</button>
      <button class="fc-btn" id="fc-next">↓ 下一部</button>
    </div>
  </div>
  <div class="fc-hint">↑↓ / W S / 滚轮 切剧 · 空格 播放/暂停 · → 长按 2x · F 全屏</div>
</div>
<button id="ftitle" title="剧集信息与选集"></button>
<div id="bar">
  <div id="seek"><div class="track" id="prog"><div class="rail"></div><div class="buf"></div><div class="fill"></div><div class="knob"></div><div class="tip"></div></div></div>
  <div id="ctrls-wrap">
    <div id="ctrls">
      <div class="grp" id="bl">
        <button class="cb big" id="play" title="播放/暂停 (空格)"><svg viewBox="0 0 24 24" fill="currentColor" class="pl-play"><path d="M7 4.8v14.4a1 1 0 0 0 1.5.86l12-7.2a1 1 0 0 0 0-1.72l-12-7.2A1 1 0 0 0 7 4.8z"/></svg><svg viewBox="0 0 24 24" fill="currentColor" class="pl-pause"><rect x="6" y="4.5" width="4" height="15" rx="1.2"/><rect x="14" y="4.5" width="4" height="15" rx="1.2"/></svg></button>
        <div id="vol"><button class="cb" id="mute" title="静音 (M)"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="vo-on"><path d="M11 5 6 9H3v6h3l5 4z" fill="currentColor"/><path d="M15.5 8.5a5 5 0 0 1 0 7M18.5 5.5a9 9 0 0 1 0 13"/></svg><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="vo-off"><path d="M11 5 6 9H3v6h3l5 4z" fill="currentColor"/><path d="m16 9 6 6M22 9l-6 6"/></svg></button>
          <div class="track" id="volbar"><div class="rail"></div><div class="fill"></div><div class="knob"></div></div></div>
        <span class="time"><span id="tcur">0:00</span> / <span id="tdur">0:00</span></span>
      </div>
      <div class="grp" id="br">
        <div id="dm-bar">
          <button class="cb" id="dmb" title="弹幕 (D)"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="dm-on"><rect x="2.5" y="4.5" width="19" height="15" rx="3"/><path d="M6.5 9.5h6M9 13.5h8.5M6.5 13.5h.01M15.5 9.5h2"/></svg><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="dm-off"><rect x="2.5" y="4.5" width="19" height="15" rx="3" opacity=".55"/><path d="M6.5 9.5h6M9 13.5h8.5" opacity=".55"/><path d="m4 3 16 18"/></svg></button>
          <i class="dm-sep" aria-hidden="true"></i>
          <form id="dm-form" autocomplete="off"><input id="dm-input" type="text" maxlength="50" placeholder="登录后发弹幕…" readonly /><button type="submit" id="dm-send"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" class="dm-ico"><path d="M12 19V5M6 11l6-6 6 6"/></svg><span class="dm-lbl">登录</span></button></form>
        </div>
        <div class="wrap"><button class="cb" id="q" title="清晰度">清晰度</button><div class="menu" id="qmenu"></div></div>
        <div class="wrap"><button class="cb" id="spd" title="倍速 ([ / ])">1x</button><div class="menu" id="spdmenu"></div></div>
        <button class="cb" id="fs" title="全屏 (F)"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="fs-enter"><path d="M4 9V5a1 1 0 0 1 1-1h4M15 4h4a1 1 0 0 1 1 1v4M20 15v4a1 1 0 0 1-1 1h-4M9 20H5a1 1 0 0 1-1-1v-4"/></svg><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" class="fs-exit"><path d="M9 4v4a1 1 0 0 1-1 1H4M20 9h-4a1 1 0 0 1-1-1V4M15 20v-4a1 1 0 0 1 1-1h4M4 15h4a1 1 0 0 1 1 1v4"/></svg></button>
      </div>
    </div>
  </div>
</div>
<div id="hold">2x 快进中 <i>▶▶</i><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><rect x="5" y="11" width="14" height="10" rx="2" fill="currentColor"/><path d="M8 11V7a4 4 0 0 1 8 0v4"/></svg></div>
<script>
const $ = id => document.getElementById(id);
// v is the <video> that plays. The other holds the next episode, ready:
// see takeSpare. onV listens to whichever plays.
let v = $('v');
const onV = (type, fn) => { for (const el of [$('v'), $('v2')]) el.addEventListener(type, e => { if (e.target === v) fn(e); }); };
const MUTED = {{MUTED}}, CUSTOM = {{CUSTOM}}, HIGH_RATE_MSE = {{HIGH_RATE_MSE}};
let HOST_FS = {{HOST_FS}}; // the app puts the player in full screen, with its panel
const MS_CTOR = window.MediaSource || window.ManagedMediaSource;
const needsMSE = rate => HIGH_RATE_MSE && !!MS_CTOR && rate > 2.001;
const desiredRate = () => hold.on ? HOLD_RATE : store.get('speed', 1);
let cur = null, token = 0, sent = false;
let quals = [], switching = null; // the episode's resolutions; the quality being switched to
let rateSwitch = null, rateFreeze = false, rateFreezeTimer = 0; // active <video> upgrading to MSE for >2x
let lastReport = 0;

function clearVideo(el) {
  if (el._mse) {
    try { el._mse.abort.abort(); } catch (_) {}
    const url = el._mse.url;
    el._mse = null;
    el.pause(); el.removeAttribute('src'); el.load();
    if (url) setTimeout(() => { try { URL.revokeObjectURL(url); } catch (_) {} }, 0);
  } else {
    el.pause(); el.removeAttribute('src'); el.load();
  }
  el._mediaKey = '';
}
function setNativeMedia(el, key, autoPlay) {
  clearVideo(el);
  el._mediaKey = key;
  el.src = '/media/' + key + '.mp4';
  if (autoPlay) el.play().catch(() => { if (el === v) syncPaused(); });
  else el.load();
}
function isBufferedAt(el, t) {
  for (let i = 0; i < el.buffered.length; i++) {
    if (el.buffered.start(i) <= t + 0.15 && el.buffered.end(i) >= t - 0.15) return true;
  }
  return false;
}
function endRateFreeze() {
  clearTimeout(rateFreezeTimer); rateFreezeTimer = 0;
  if (!rateFreeze) return;
  rateFreeze = false;
  if (!advancing) freezeEl.classList.remove('show');
  syncPaused();
}
function finishRateSwitch(el) {
  if (el !== v || !rateSwitch) return;
  const rs = rateSwitch;
  rateSwitch = null;
  if (rs.play) {
    el.play().catch(() => syncPaused());
    if (el.requestVideoFrameCallback) el.requestVideoFrameCallback(endRateFreeze);
    else setTimeout(endRateFreeze, 80);
  } else {
    endRateFreeze();
  }
}
function attachMSE(el, key, opts) {
  opts = opts || {};
  clearVideo(el);
  if (!MS_CTOR) {
    if (opts.fallback !== false) setNativeMedia(el, key, !!opts.autoPlay);
    return;
  }
  const abort = new AbortController();
  const state = { abort, url: '', key, fallback: opts.fallback !== false, autoPlay: !!opts.autoPlay, failed: false };
  el._mse = state;
  el._mediaKey = key;
  const isActive = () => el._mse === state && !abort.signal.aborted;
  const fallbackNative = () => {
    if (!isActive() || state.failed) return;
    state.failed = true;
    if (!state.fallback) { clearVideo(el); return; }
    const keepT = (el === v && rateSwitch) ? rateSwitch.t : (el.currentTime || 0);
    const keepPlay = (el === v && rateSwitch) ? rateSwitch.play : (!el.paused || state.autoPlay);
    if (el === v && keepT > 0.2 && !rateSwitch) {
      rateSwitch = { key, t: keepT, rate: desiredRate(), play: keepPlay };
    }
    setNativeMedia(el, key, keepPlay);
  };
  state.fallbackNative = fallbackNative;
  (async () => {
    const resp = await fetch('/media/' + key + '.fmp4', { signal: abort.signal });
    if (!isActive()) return;
    if (!resp.ok || !resp.body) { fallbackNative(); return; }
    const mime = resp.headers.get('X-Media-Mime') || '';
    if (!mime || !MS_CTOR.isTypeSupported(mime)) { fallbackNative(); return; }
    const ms = new MS_CTOR();
    if (MS_CTOR !== window.MediaSource) el.disableRemotePlayback = true;
    const objURL = URL.createObjectURL(ms);
    state.url = objURL;
    const opened = new Promise((resolve, reject) => {
      ms.addEventListener('sourceopen', resolve, { once: true });
      abort.signal.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
    });
    el.src = objURL;
    await opened;
    if (!isActive()) return;
    const sb = ms.addSourceBuffer(mime);
    const waitUpdate = () => new Promise((resolve, reject) => {
      if (!sb.updating) { resolve(); return; }
      const onEnd = () => { sb.removeEventListener('error', onErr); resolve(); };
      const onErr = e => { sb.removeEventListener('updateend', onEnd); reject(e); };
      sb.addEventListener('updateend', onEnd, { once: true });
      sb.addEventListener('error', onErr, { once: true });
      abort.signal.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
    });
    const appendChunk = async chunk => {
      if (!chunk || !chunk.byteLength || !isActive()) return;
      await waitUpdate();
      if (!isActive() || ms.readyState !== 'open') return;
      try {
        sb.appendBuffer(chunk);
      } catch (err) {
        if (err && err.name === 'QuotaExceededError' && el.currentTime > 15) {
          await waitUpdate();
          sb.remove(0, Math.max(0, el.currentTime - 10));
          await waitUpdate();
          if (!isActive() || ms.readyState !== 'open') return;
          sb.appendBuffer(chunk);
        } else {
          throw err;
        }
      }
      await waitUpdate();
    };
    const reader = resp.body.getReader();
    let startedPlay = false;
    for (;;) {
      const { value, done } = await reader.read();
      if (!isActive()) { try { reader.cancel(); } catch (_) {} return; }
      if (done) break;
      await appendChunk(value);
      if (el === v && rateSwitch && rateSwitch.key === key && el.readyState >= 1) {
        const targetT = Math.min(rateSwitch.t, Math.max(0, (isFinite(el.duration) ? el.duration : rateSwitch.t) - 0.1));
        if (isBufferedAt(el, targetT)) {
          if (Math.abs(el.currentTime - targetT) > 0.25) el.currentTime = targetT;
          finishRateSwitch(el);
          startedPlay = true;
        }
      } else if (!startedPlay && state.autoPlay && !(el === v && rateSwitch) && el.readyState >= 2) {
        startedPlay = true;
        el.play().catch(() => { if (el === v) syncPaused(); });
      }
    }
    await waitUpdate();
    if (isActive() && ms.readyState === 'open') {
      try { ms.endOfStream(); } catch (_) {}
    }
    if (!isActive()) return;
    if (el === v && rateSwitch && rateSwitch.key === key) {
      const targetT = Math.min(rateSwitch.t, Math.max(0, (isFinite(el.duration) ? el.duration : rateSwitch.t) - 0.1));
      if (targetT > 0.1 && Math.abs(el.currentTime - targetT) > 0.25) el.currentTime = targetT;
      finishRateSwitch(el);
    } else if (state.autoPlay && !startedPlay && el.paused && !el.ended) {
      el.play().catch(() => { if (el === v) syncPaused(); });
    }
  })().catch(() => {
    if (isActive()) fallbackNative();
  });
}
function loadMedia(el, key, autoPlay) {
  if (needsMSE(desiredRate())) attachMSE(el, key, { autoPlay, fallback: true });
  else setNativeMedia(el, key, autoPlay);
}
function upgradeToMSE(rate) {
  if (!cur || !v._mediaKey || v._mediaKey !== cur.key || v._mse) return;
  const key = cur.key;
  const wasPlaying = !v.paused && !v.ended;
  const resumeAt = isFinite(v.currentTime) ? v.currentTime : 0;
  if (freeze()) {
    rateFreeze = true;
    clearTimeout(rateFreezeTimer);
    rateFreezeTimer = setTimeout(endRateFreeze, 1500);
  }
  rateSwitch = { key, t: resumeAt, rate, play: wasPlaying };
  paintSpeed();
  attachMSE(v, key, { autoPlay: false, fallback: true });
  // If next episode was prerolled as native MP4, refresh it as MSE too.
  if (spare.info && !spare.el._mse) {
    const si = spare.info;
    dropSpare();
    preroll(si);
  }
}
function applyRate(r, persist) {
  if (persist) {
    if (hold.on) holdReset();
    store.set('speed', r);
  }
  if (rateSwitch) {
    rateSwitch.rate = r;
    paintSpeed();
    return;
  }
  if (needsMSE(r) && cur && v._mediaKey === cur.key && !v._mse) {
    upgradeToMSE(r);
    return;
  }
  v.playbackRate = r;
  paintSpeed();
}
// report tells the app where the episode is, for the history.
function report(ended) {
  if (!cur || !v.getAttribute('src') || !isFinite(v.duration) || !v.duration) return;
  lastReport = Date.now();
  post('/progress?v=' + cur.vid + '&t=' + v.currentTime.toFixed(1) + '&d=' + v.duration.toFixed(1) + (ended ? '&ended=1' : ''));
}
const clock = s => { s = Math.floor(s); return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0'); };
const post = path => fetch(path, {method: 'POST'}).catch(() => {});
const show = (id, on) => { $(id).hidden = !on; syncPaused(); };
function toast(msg) { const t = $('toast'); t.textContent = msg; t.classList.add('show'); clearTimeout(toast.t); toast.t = setTimeout(() => t.classList.remove('show'), 1400); }
const store = {
  get(k, d) { try { const x = localStorage.getItem('smovie.' + k); return x === null ? d : JSON.parse(x); } catch (_) { return d; } },
  set(k, x) { try { localStorage.setItem('smovie.' + k, JSON.stringify(x)); } catch (_) {} },
};

// --- episodes ---
const hasPrev = () => cur && cur.ep > 1;
const hasNext = () => cur && (!cur.total || cur.ep < cur.total);
let refreshNav = function () {
  $('ftitle').textContent = cur ? (cur.title ? cur.title + '  ' : '') + '第 ' + cur.ep + ' 集' : '';
  $('prev').hidden = !hasPrev(); $('next').hidden = !hasNext(); $('endnext').hidden = !hasNext();
  syncDanmakuInput();
  if ('mediaSession' in navigator) {
    try {
      navigator.mediaSession.setActionHandler('previoustrack', hasPrev() ? () => step('prev') : null);
      navigator.mediaSession.setActionHandler('nexttrack', hasNext() ? () => step('next') : null);
    } catch (_) {}
  }
}
function setMetadata(info) {
  if (!('mediaSession' in navigator) || !window.MediaMetadata) return;
  try {
    navigator.mediaSession.metadata = new MediaMetadata({
      title: info.title || '', artist: '第 ' + info.ep + ' 集' + (info.total ? ' / 共 ' + info.total + ' 集' : ''),
      album: '红果短剧', artwork: info.poster ? [{src: info.poster, sizes: '640x853'}] : [],
    });
  } catch (_) {}
}
function load(info) {
  if (!info || !info.vid) return;
  info.key = info.key || info.vid;
  hold.lockable = !!info.holdLock;
  if (cur && cur.key === info.key && v.getAttribute('src') && !v.error && $('error').hidden) {
    cur = info;
    feedPlayErr = '';
    feedLoadSub = '';
    refreshNav();
    if (v.paused && !v.ended) v.play().catch(() => syncPaused());
    paintFeed();
    return;
  }
  if (lift) lift();
  if (retire) retire();
  rateSwitch = null; endRateFreeze();
  queued = null;
  if (spareFits(info)) { takeSpare(info); return; }
  dropSpare();
  if (!cur || cur.vid !== info.vid) { quals = []; switching = null; dmLoad(info); }
  // Going on from the episode that ended: its last frame stays until this
  // one's first, with no controls, and the loading screen only if it is
  // slow to come.
  const seamless = advancing && cur && info.ep === cur.ep + 1;
  if (!seamless) unfreeze();
  cur = info; sent = false; const my = ++token;
  feedPlayErr = '';
  feedLoadSub = '正在加载第 ' + info.ep + ' 集…';
  $('ltitle').textContent = '第 ' + info.ep + ' 集';
  $('lsub').textContent = switching ? '正在切换至 ' + switching.label + '…' : '正在获取片源…';
  $('lprog').hidden = true;
  show('error', false); show('ended', false);
  refreshNav(); setMetadata(info);
  clearTimeout(loadingTimer);
  const go = () => {
    if (my !== token) return;
    clearVideo(v);
    if (seamless) loadingTimer = setTimeout(() => { if (my === token && !v.getAttribute('src')) { unfreeze(); show('loading', true); } }, 600);
    else show('loading', true);
    poll(my);
  };
  // The frozen frame must be on the screen before the video lets go of
  // its own, or its black shows between them.
  if (seamless) frozen.then(go); else go();
}
// --- going on to the next episode without a seam ---
let advancing = false, loadingTimer = 0, frozen = Promise.resolve();
const frames = n => new Promise(r => { const f = () => (--n <= 0 ? r() : requestAnimationFrame(f)); requestAnimationFrame(f); });
const freezeEl = $('freeze');
// freeze draws the frame showing over the video, as the video shows it.
function freeze() {
  if (!v.videoWidth) return false;
  const dpr = devicePixelRatio || 1, W = innerWidth, H = innerHeight;
  freezeEl.width = Math.round(W * dpr); freezeEl.height = Math.round(H * dpr);
  const g = freezeEl.getContext('2d');
  g.fillStyle = '#000'; g.fillRect(0, 0, freezeEl.width, freezeEl.height);
  const s = Math.min(W / v.videoWidth, H / v.videoHeight), w = v.videoWidth * s, h = v.videoHeight * s;
  try { g.drawImage(v, (W - w) / 2 * dpr, (H - h) / 2 * dpr, w * dpr, h * dpr); } catch (_) { return false; }
  freezeEl.classList.add('show');
  frozen = frames(3);
  return true;
}
function unfreeze() { advancing = false; rateFreeze = false; clearTimeout(rateFreezeTimer); rateFreezeTimer = 0; freezeEl.classList.remove('show'); clearTimeout(loadingTimer); syncPaused(); }
// The next episode takes the frozen frame's place once it shows. WebKit
// tells of a frame a frame before the screen has the new video's layer,
// which would show its black for that frame: wait for a few.
const SHOWN_AFTER = 3;
function firstFrame() {
  if (!advancing) return;
  if (!v.requestVideoFrameCallback) { setTimeout(unfreeze, 150); return; }
  let n = 0;
  const tick = () => { if (!advancing) return; if (++n >= SHOWN_AFTER) unfreeze(); else v.requestVideoFrameCallback(tick); };
  v.requestVideoFrameCallback(tick);
}
onV('playing', firstFrame);
addEventListener('resize', () => { if (advancing) unfreeze(); });
// --- the next episode, ready before it is needed ---
// A <video> takes a quarter of a second to open a file, however near the
// file is. So the next episode opens ahead of time in a second <video>,
// under the first, and going on to it only starts it.
const spare = {el: $('v2'), info: null};
let lift = null, retire = null, queued = null;
function preroll(info) {
  if (lift || retire) { queued = info; return; }
  if (!info || !info.key || (cur && cur.key === info.key) || (spare.info && spare.info.key === info.key)) return;
  dropSpare();
  if (info.start > 3) return; // it picks up mid-episode: a seek is no faster than a load
  spare.info = info;
  loadMedia(spare.el, info.key, false);
  if (info.seriesId && info.vid) fetch('/danmaku?s=' + info.seriesId + '&v=' + info.vid).catch(() => {});
}
function dropSpare() {
  spare.info = null;
  if (!spare.el.getAttribute('src') && !spare.el._mse) return;
  clearVideo(spare.el);
}
// A <video> alone in the system's full screen, or in picture in picture,
// can't hand that over to the other.
const spareFits = info => spare.info && spare.info.key === info.key && spare.el.readyState >= 3
  && (!needsMSE(desiredRate()) || !!spare.el._mse)
  && !document.pictureInPictureElement && fsEl() !== v;
// takeSpare makes the spare the <video> that plays. The old one shows until
// the spare has a frame, and plays on, unseen: stopping a <video> stalls
// one that is starting, by some 300 ms in WebKit. When ending, it is heard
// to its end; otherwise it falls silent now.
function takeSpare(info, ending) {
  const old = v, next = spare.el;
  next.muted = old.muted; next.volume = old.volume;
  next.playbackRate = hold.on ? HOLD_RATE : store.get('speed', 1);
  if (!CUSTOM) { old.controls = false; next.controls = true; }
  if (!ending) old.volume = 0;
  v = next; spare.el = old; spare.info = null;
  clearTimeout(loadingTimer);
  quals = []; switching = null;
  cur = info; sent = false; token++;
  feedPlayErr = ''; feedLoadSub = '';
  advancing = true; // no controls until it shows: firstFrame
  syncPaused();
  show('loading', false); show('error', false); show('ended', false);
  dmLoad(info); refreshNav(); setMetadata(info);
  v.dispatchEvent(new Event('loadedmetadata')); // it had that as the spare: its rate, size and controls
  v.play().catch(() => { unfreeze(); syncPaused(); });
  let timer = 0;
  lift = () => {
    lift = null; clearTimeout(timer);
    $('v2').classList.toggle('shown', next === $('v2'));
    const later = setTimeout(() => retire && retire(), 1000);
    retire = () => {
      retire = null; clearTimeout(later);
      clearVideo(old);
      if (queued) { const q = queued; queued = null; preroll(q); }
    };
  };
  const mine = lift, done = () => { if (lift === mine) lift(); };
  timer = setTimeout(done, 800);
  if (next.requestVideoFrameCallback) next.requestVideoFrameCallback(done);
}
// Even a ready <video> shows its first frame, and has its sound, some 340 ms
// after play(). So the next episode starts that much before this one ends,
// and takes over from this one's last frame.
const LEAD = 0.34;
const nextReady = () => { const n = spare.info; return n && n.ep === cur.ep + 1 && goesOn() && spareFits(n) ? n : null; };
function goOn(next, ending) {
  report(true);
  document.body.classList.remove('active'); clearTimeout(idleTimer); syncPaused();
  post('/step?v=' + cur.vid + '&to=ended'); // the app follows
  takeSpare(next, ending);
}
const secondsLeft = () => (v.duration - v.currentTime) / v.playbackRate;
let leadTimer = 0;
onV('timeupdate', () => {
  if (leadTimer || v.paused || !v.duration || !cur || secondsLeft() > LEAD + 0.35 || !nextReady()) return;
  leadTimer = setTimeout(() => {
    leadTimer = 0;
    const next = nextReady();
    if (next && !v.paused && !v.seeking && secondsLeft() < LEAD + 0.1) goOn(next, true);
  }, Math.max(0, secondsLeft() - LEAD) * 1000);
});
async function poll(my) {
  if (my !== token) return;
  let st;
  try { st = await (await fetch('/status?v=' + cur.key)).json(); } catch (_) { st = {phase: 'resolving'}; }
  if (my !== token) return;
  if (st.qualities && st.qualities.length) quals = st.qualities;
  if (st.phase === 'ready' || st.stream) {
    feedPlayErr = '';
    feedLoadSub = '';
    show('loading', false);
    loadMedia(v, cur.key, true);
    return;
  }
  if (st.phase === 'error') {
    const errMsg = st.error || '未知错误';
    feedPlayErr = errMsg;
    feedLoadSub = '';
    show('loading', false);
    $('emsg').textContent = errMsg;
    show('error', true);
    return;
  }
  const mb = n => (n / 1048576).toFixed(1);
  const sub = switching ? '正在切换至 ' + switching.label + '…' : st.phase === 'downloading' ? ('正在缓冲 ' + (st.quality || '') + (st.total ? '  ' + mb(st.received) + ' / ' + mb(st.total) + ' MB' : ''))
    : st.phase === 'decrypting' ? '正在解密…' : '正在获取片源…';
  $('lsub').textContent = sub;
  feedLoadSub = '第 ' + cur.ep + ' 集 · ' + sub;
  if (feedMode) paintFeed();
  $('lprog').hidden = !(st.phase === 'downloading' && st.total);
  if (st.total) $('lprog').firstElementChild.style.width = (100 * st.received / st.total) + '%';
  setTimeout(() => poll(my), 250);
}
function step(to) {
  if (!cur || sent) return;
  if (to === 'prev' && !hasPrev()) return toast('已经是第一集');
  if (to !== 'prev' && !hasNext()) return toast('已经是最后一集');
  sent = true; post('/step?v=' + cur.vid + '&to=' + to);
}

// --- full screen: the whole page, not the <video> ---
// With HOST_FS (always on Windows and Linux, on macOS by the experimental
// setting) the app fills the screen with the player, so that it can open
// the episode's panel beside it: elsewhere a page's full screen only fills
// its web view, which sits small in the window. The episode's title then
// shows at the top left with the controls, and opens the panel.
// Otherwise (macOS) the page goes full screen in WKWebView's window of
// its own. WebKit's controls put the <video> alone in full screen, which
// leaves the episode buttons behind, and a page cannot move that full
// screen to itself: entering it took the click's user activation, which
// another request needs. Double-click and F put the page in full screen
// instead, which keeps the controls and the buttons over it.
const fsEl = () => document.fullscreenElement || document.webkitFullscreenElement;
const root = document.documentElement;
function exitFS() {
  try { if (fsEl()) (document.exitFullscreen || document.webkitExitFullscreen).call(document); } catch (_) {}
}
function toggleFS() {
  if (HOST_FS || feedMode) return post('/fullscreen?to=toggle');
  try {
    if (fsEl()) (document.exitFullscreen || document.webkitExitFullscreen).call(document);
    else (root.requestFullscreen || root.webkitRequestFullscreen).call(root);
  } catch (_) {}
}
// The <video>'s own full screen button: the app follows it.
function fsChanged() {
  if (HOST_FS) post('/fullscreen?to=' + (fsEl() ? 'on' : 'off'));
  else document.body.classList.toggle('full', !!fsEl());
  if (document.body.classList.contains('active')) resetIdle();
}
function setHostFS(on) {
  HOST_FS = !!on;
  document.body.classList.toggle('hostfs', HOST_FS);
}
setHostFS(HOST_FS);
document.addEventListener('fullscreenchange', fsChanged);
document.addEventListener('webkitfullscreenchange', fsChanged);

// --- danmaku ---
// The episode's comments, by time, each floating once as the video passes
// it: in lanes over the top of the picture, a comment taking a lane only
// once the one before it has wholly come in and will be gone before it
// can be caught up; with no lane free it is left out. They move with the
// video: paused, at its speed, and from where it seeks to.
const DM_SECONDS = 8; // of video, to cross the picture
const dm = { vid: '', items: [], next: 0, lastTime: 0, on: store.get('danmaku', true), token: 0, live: new Set(), lanes: [], recent: new Map() };
const dmLayer = $('dm');
function dmVideoReady() {
  return !!(cur && dm.vid === cur.vid && v.readyState >= 1 && v._mediaKey === cur.key);
}
function dmClear() { for (const a of dm.live) a.cancel(); dm.live.clear(); dmLayer.textContent = ''; dm.lanes = []; dm.recent.clear(); }
function dmSeek() {
  dmClear();
  for (const it of dm.items) if (it && it._skipOnce) delete it._skipOnce;
  const t = dmVideoReady() ? v.currentTime : 0;
  dm.lastTime = t;
  let lo = 0, hi = dm.items.length;
  while (lo < hi) { const mid = (lo + hi) >> 1; if (dm.items[mid].time < t) lo = mid + 1; else hi = mid; }
  dm.next = lo;
}
async function dmLoad(info) {
  const my = ++dm.token;
  dm.vid = info.vid || ''; dm.items = []; dmSeek();
  if (!info.seriesId) return;
  try {
    const r = await (await fetch('/danmaku?s=' + info.seriesId + '&v=' + info.vid)).json();
    if (my !== dm.token) return;
    dm.vid = info.vid || '';
    dm.items = r.items || []; dmSeek();
    $('dmb').title = r.error && !dm.items.length ? '弹幕暂不可用 (D)' : '弹幕 (D)';
  } catch (_) {}
}
// The app's emoticons come as text, "[捂脸]", with no picture: each known
// one shows as the emoji nearest it, and the rest stay as written.
const DM_EMOJI = {
  爱慕: '🥰', 偷笑: '🤭', 爽: '😆', 笑哭: '😂', 鼓掌: '👏', 哭: '😢', 大哭: '😭', 流泪: '😢', 泣不成声: '😭',
  捂脸: '🤦', 没看够: '🥺', 送花: '💐', 玫瑰: '🌹', 笑: '😄', 大笑: '😁', 呲牙: '😁', 憨笑: '😊', 微笑: '🙂',
  舔屏: '🤤', 快哭了: '🥹', 委屈: '🥺', 可怜: '🥺', 求爆更: '🙏', 抱拳: '🙏', 飞吻: '😘', 亲亲: '😚',
  送心: '💖', 爱心: '❤️', 比心: '🫶', 心碎: '💔', 尬笑: '😅', 擦汗: '😓', 汗: '😓', 赞: '👍', 强: '💪', 加油: '💪',
  吃瓜: '🍉', 什么: '😳', 惊讶: '😮', 震惊: '😱', 惊恐: '😱', 石化: '🗿', 做鬼脸: '😜', 鬼脸: '😜', 调皮: '😛',
  吐舌: '😛', 色: '😍', 害羞: '☺️', 坏笑: '😏', 奸笑: '😏', 得意: '😏', 酷拽: '😎', 机智: '🤓', 思考: '🤔',
  疑问: '❓', 白眼: '🙄', 鄙视: '😒', 无语: '😑', 发呆: '😶', 撇嘴: '😕', 难过: '😞', 衰: '😓', 晕: '😵',
  生气: '😠', 发怒: '😡', 吐: '🤮', 睡: '😴', 困: '🥱', 哈欠: '🥱', 闭嘴: '🤐', 嘘: '🤫', 抱抱: '🤗',
  胜利: '✌️', OK: '👌', 握手: '🤝', 拳头: '👊', 再见: '👋', 庆祝: '🎉', 礼物: '🎁', 红包: '🧧', 火: '🔥',
  骷髅: '💀', 灵机一动: '💡', 不看: '🙈', 打脸: '🤕',
};
function dmFill(el, text) {
  let last = 0;
  for (const m of text.matchAll(/\[([^\[\]]{1,6})\]/g)) {
    const e = DM_EMOJI[m[1]];
    if (!e) continue;
    if (m.index > last) el.append(text.slice(last, m.index));
    const b = document.createElement('b'); b.textContent = e; el.append(b);
    last = m.index + m[0].length;
  }
  if (last < text.length) el.append(text.slice(last));
}
function dmSize() { const h = innerHeight; return Math.round(Math.max(14, Math.min(26, h / 26))); }
function dmShoot(item, mine) {
  // The API repeats a comment at nearly the same time: show it once.
  if (!mine) {
    const seen = dm.recent.get(item.text);
    if (seen !== undefined && Math.abs(item.time - seen) < 3) return;
  }
  dm.recent.set(item.text, item.time);
  if (dm.recent.size > 300) dm.recent.clear();
  const size = dmSize(), laneH = Math.round(size * 1.45), W = dmLayer.clientWidth;
  const lanes = Math.max(1, Math.floor(dmLayer.clientHeight / laneH));
  if (!mine && dm.live.size >= 80) return;
  const el = document.createElement('span');
  if (mine) el.className = 'dm-mine';
  dmFill(el, item.text); el.style.fontSize = size + 'px'; el.style.color = item.color || '#fff';
  dmLayer.appendChild(el);
  const w = el.offsetWidth, now = v.currentTime, speed = (W + w) / DM_SECONDS;
  let lane = -1;
  for (let i = 0; i < lanes; i++) {
    const p = dm.lanes[i];
    // The one before has wholly come in, and leaves before this reaches the left.
    if (!p || (now >= p.t + p.w / p.speed && now + W / speed >= p.t + (W + p.w) / p.speed)) { lane = i; break; }
  }
  if (lane < 0) {
    if (!mine) { el.remove(); return; }
    lane = 0;
  }
  dm.lanes[lane] = { t: now, w, speed };
  el.style.top = (lane * laneH + 6) + 'px';
  const a = el.animate([{ transform: 'translateX(' + W + 'px)' }, { transform: 'translateX(' + (-w) + 'px)' }],
    { duration: DM_SECONDS * 1000, easing: 'linear' });
  a.playbackRate = v.playbackRate;
  if (v.paused) a.pause();
  dm.live.add(a);
  a.onfinish = a.oncancel = () => { dm.live.delete(a); el.remove(); };
}
function dmTick() {
  requestAnimationFrame(dmTick);
  if (!dm.on || v.paused || v.seeking || !dm.items.length || !dmVideoReady()) return;
  const t = v.currentTime;
  if (t < dm.lastTime - 0.5) dmSeek();
  dm.lastTime = t;
  // Those just passed; those left far behind, as after a stall, are skipped.
  while (dm.next < dm.items.length && dm.items[dm.next].time <= t) {
    const it = dm.items[dm.next++];
    if (it._skipOnce) { delete it._skipOnce; continue; }
    if (t - it.time < 1) dmShoot(it, !!it._mine);
  }
}
requestAnimationFrame(dmTick);
onV('seeking', dmSeek);
onV('seeked', dmSeek);
onV('emptied', () => { dmClear(); dm.next = 0; dm.lastTime = 0; syncPaused(); });
onV('pause', () => { for (const a of dm.live) a.pause(); });
onV('play', () => { for (const a of dm.live) a.play(); });
onV('ratechange', () => { for (const a of dm.live) a.playbackRate = v.playbackRate; });
addEventListener('resize', dmSeek);
function dmToggle() {
  dm.on = !dm.on; store.set('danmaku', dm.on);
  document.body.classList.toggle('nodm', !dm.on);
  if (!dm.on) dmClear(); else dmSeek();
  toast(dm.on ? '弹幕已开启' : '弹幕已关闭');
}
document.body.classList.toggle('nodm', !dm.on);
$('dmb').onclick = dmToggle;

// --- danmaku compose & account sync ---
const dmBar = $('dm-bar'), dmForm = $('dm-form'), dmInput = $('dm-input'), dmSend = $('dm-send');
const DM_ID_RE = /^\d{1,30}$/;
let account = { signedIn: false, nickname: '' };
let dmSending = false, dmCooldownUntil = 0, dmCooldownTimer = 0;
let dmComposing = false, dmCompAt = 0, dmBlockSubmit = false, lastLoginReq = 0;
const dmTyping = () => document.activeElement === dmInput;
const dmCanPost = () => !!(cur && DM_ID_RE.test(cur.seriesId || '') && DM_ID_RE.test(cur.vid || ''));
function syncDanmakuText() {
  if (!dmForm || !dmInput) return;
  dmForm.classList.toggle('has-text', account.signedIn && dmInput.value.trim().length > 0);
}
function syncDanmakuInput() {
  if (!dmForm || !dmInput || !dmSend) return;
  if (!account.signedIn) {
    dmForm.classList.add('guest');
    dmForm.classList.remove('disabled', 'has-text');
    dmInput.readOnly = true;
    dmInput.disabled = false;
    dmInput.placeholder = '登录后发弹幕…';
    dmSend.disabled = false;
    dmSend.title = '登录红果账号';
    dmSend.setAttribute('aria-label', '登录红果账号');
    return;
  }
  dmForm.classList.remove('guest');
  const ready = dmCanPost();
  dmForm.classList.toggle('disabled', !ready);
  dmInput.readOnly = false;
  dmInput.disabled = !ready || dmSending;
  dmInput.placeholder = ready ? '发一条弹幕…' : '当前视频暂不支持弹幕';
  syncDanmakuText();
  const left = Math.ceil((dmCooldownUntil - Date.now()) / 1000);
  if (dmSending) {
    dmSend.disabled = true;
    dmSend.title = '发送中…';
    dmSend.setAttribute('aria-label', '发送中');
  } else if (left > 0) {
    dmSend.disabled = true;
    dmSend.title = '冷却中，请 ' + left + ' 秒后再试';
    dmSend.setAttribute('aria-label', '冷却中，请 ' + left + ' 秒后再试');
  } else {
    dmSend.disabled = !ready;
    dmSend.title = ready ? '发送弹幕 (Enter)' : '当前视频暂不支持弹幕';
    dmSend.setAttribute('aria-label', ready ? '发送弹幕' : '当前视频暂不支持弹幕');
  }
}
function applyAccount(st) {
  account = { signedIn: !!(st && st.signedIn), nickname: (st && st.nickname) || '' };
  if (!account.signedIn && dmTyping()) dmInput.blur();
  syncDanmakuInput();
}
function requestLogin() {
  const now = Date.now();
  if (now - lastLoginReq < 600) return;
  lastLoginReq = now;
  post('/account/login');
  toast('请扫码登录红果账号');
}
function dmInsertAndShoot(targetVid, item) {
  if (dm.vid !== targetVid) {
    toast('弹幕已发送');
    return;
  }
  const entry = Object.assign({ time: 0, text: '', color: '#FFFFFF' }, item, { _mine: true });
  let idx = 0;
  while (idx < dm.items.length && dm.items[idx].time <= entry.time) idx++;
  dm.items.splice(idx, 0, entry);
  if (dm.on) {
    if (idx <= dm.next) dm.next++;
    else entry._skipOnce = true;
    dmShoot(entry, true);
    toast('弹幕已发送');
  } else {
    if (idx <= dm.next) dm.next++;
    toast('弹幕已发送（弹幕显示已关闭）');
  }
}
async function dmSubmit() {
  if (!account.signedIn) { requestLogin(); return; }
  if (dmSending) return;
  const left = Math.ceil((dmCooldownUntil - Date.now()) / 1000);
  if (left > 0) { toast('发太快了，请 ' + left + ' 秒后再试'); return; }
  if (!dmCanPost()) { toast('当前视频暂不支持发弹幕'); return; }
  const text = dmInput.value.trim();
  if (!text) { toast('请输入弹幕内容'); return; }
  if (Array.from(text).length > 50) { toast('弹幕最多 50 个字'); return; }
  const curSec = isFinite(v.currentTime) && v.currentTime > 0 ? v.currentTime : 0;
  const durSec = isFinite(v.duration) && v.duration > 0 ? v.duration : 0;
  const targetVid = cur.vid, targetSeriesId = cur.seriesId;
  dmSending = true;
  syncDanmakuInput();
  try {
    const resp = await fetch('/danmaku', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        seriesId: targetSeriesId,
        vid: targetVid,
        text,
        offsetMs: Math.round(curSec * 1000),
        durationMs: Math.round(durSec * 1000),
      }),
    });
    let res = null;
    try { res = await resp.json(); } catch (_) {}
    if (!resp.ok || !res || !res.ok) {
      if (res && res.code === 'AUTH_REQUIRED') {
        applyAccount({ signedIn: false });
        toast(res.error || '登录已过期，请重新扫码登录');
      } else {
        toast((res && res.error) || '弹幕发送失败');
      }
      return;
    }
    dmInput.value = '';
    if (dmTyping()) dmInput.blur();
    dmCooldownUntil = Date.now() + 3000;
    clearInterval(dmCooldownTimer);
    dmCooldownTimer = setInterval(() => {
      if (Date.now() >= dmCooldownUntil) { clearInterval(dmCooldownTimer); dmCooldownTimer = 0; }
      syncDanmakuInput();
    }, 250);
    dmInsertAndShoot(targetVid, res.item || { time: curSec, text, color: '#FFFFFF' });
  } catch (_) {
    toast('弹幕发送失败，请稍后重试');
  } finally {
    dmSending = false;
    syncDanmakuInput();
  }
}
for (const evName of ['click', 'dblclick']) {
  if (dmBar) dmBar.addEventListener(evName, e => e.stopPropagation());
  dmForm.addEventListener(evName, e => e.stopPropagation());
}
dmForm.addEventListener('click', e => {
  if (!account.signedIn && e.target === dmForm) { e.preventDefault(); requestLogin(); }
});
dmInput.addEventListener('input', syncDanmakuText);
dmInput.addEventListener('compositionstart', () => { dmComposing = true; });
dmInput.addEventListener('compositionend', () => { dmComposing = false; dmCompAt = Date.now(); syncDanmakuText(); });
dmInput.addEventListener('keydown', e => {
  if (e.key !== 'Enter') return;
  if (dmComposing || e.isComposing || e.keyCode === 229) {
    dmBlockSubmit = true;
    setTimeout(() => { dmBlockSubmit = false; }, 100);
    return;
  }
  if (Date.now() - dmCompAt < 80) {
    e.preventDefault();
    dmBlockSubmit = true;
    setTimeout(() => { dmBlockSubmit = false; }, 100);
    return;
  }
  e.preventDefault();
  dmSubmit();
});
dmInput.addEventListener('focus', () => {
  if (!account.signedIn) { dmInput.blur(); requestLogin(); return; }
  document.body.classList.add('dm-typing');
  wake();
  clearTimeout(idleTimer);
});
dmInput.addEventListener('blur', () => {
  document.body.classList.remove('dm-typing');
  if (document.body.classList.contains('active')) resetIdle();
  syncPaused();
});
dmInput.addEventListener('click', e => {
  e.stopPropagation();
  if (!account.signedIn) { e.preventDefault(); dmInput.blur(); requestLogin(); }
});
dmForm.addEventListener('submit', e => {
  e.preventDefault();
  e.stopPropagation();
  if (!account.signedIn) { requestLogin(); return; }
  if (dmComposing || dmBlockSubmit || Date.now() - dmCompAt < 80) return;
  dmSubmit();
});

let feedMode = false;
let feedData = null;
let feedPlayErr = '';
let feedLoadSub = '';
let lastFeedWheel = 0;
function paintFeed() {
  document.body.classList.toggle('feed', feedMode);
  if (feedMode) {
    if (dmTyping()) dmInput.blur();
    document.body.classList.remove('dm-typing');
  }
  const coverEl = $('feed-cover');
  if (!feedMode || !feedData || !feedData.active) {
    coverEl.classList.remove('show');
    return;
  }
  const f = feedData;
  for (const b of document.querySelectorAll('.fc-ch[data-ch]')) {
    b.classList.toggle('on', b.dataset.ch === f.channel);
  }
  $('fc-idx').textContent = f.total > 0 ? (f.index + 1) + ' / ' + f.total : '';
  $('fc-title').textContent = f.title || '';
  const metaParts = [];
  if (f.epLabel) metaParts.push(f.epLabel);
  if (f.tags && f.tags.length) metaParts.push(f.tags.slice(0, 3).join(' · '));
  $('fc-meta').textContent = metaParts.join('  ·  ');
  $('fc-meta').hidden = !metaParts.length;
  $('fc-intro').textContent = f.intro || '';
  $('fc-intro').hidden = !f.intro;
  $('fc-list').textContent = f.inMyList ? '✓ 已在片单' : '+ 加入片单';
  $('fc-next-ep').hidden = !f.hasNextEp;
  if (f.hasNextEp) $('fc-next-ep').textContent = '第 ' + f.nextEpNum + ' 集';
  $('fc-prev').disabled = f.index <= 0;

  const sameCur = !!(cur && f.seriesId && cur.seriesId === f.seriesId);
  const errMsg = f.err || (sameCur ? feedPlayErr : '');
  const sameSeriesPlaying = !!(sameCur && (v.getAttribute('src') || rateSwitch) && !f.pending && !errMsg);
  if (sameSeriesPlaying) {
    coverEl.classList.remove('show');
  } else {
    $('feed-cover-bg').style.backgroundImage = f.cover ? 'url("' + f.cover.replace(/"/g, '') + '")' : '';
    $('fc-load-title').textContent = f.title || '正在准备推荐短剧…';
    if (errMsg) {
      $('fc-spin').hidden = true;
      $('fc-load-sub').textContent = errMsg;
      $('fc-retry').hidden = false;
    } else {
      $('fc-spin').hidden = false;
      $('fc-load-sub').textContent = f.pending ? '松手即将播放…' : (sameCur && feedLoadSub ? feedLoadSub : (f.title ? '正在加载第 1 集…' : '正在加载推荐流…'));
      $('fc-retry').hidden = true;
    }
    coverEl.classList.add('show');
  }
}
window.smovie = { load, pause: () => { hold.paused = false; holdEnd(true); v.pause(); },
  resume: () => { if (cur && v.getAttribute('src') && v.paused && !v.ended && $('error').hidden) v.play().catch(() => syncPaused()); paintFeed(); },
  exitFullScreen: exitFS,
  fullScreen: on => document.body.classList.toggle('full', !!on),
  feedMode: on => { feedMode = !!on; paintFeed(); },
  feedMeta: m => {
    const prevID = feedData && feedData.seriesId;
    feedData = m;
    if (m && typeof m.active === 'boolean') feedMode = !!m.active;
    if (!m || !m.active || (m.seriesId && m.seriesId !== prevID)) { feedPlayErr = ''; feedLoadSub = ''; }
    paintFeed();
  },
  panel: on => { document.body.classList.toggle('panel', !!on); if (document.body.classList.contains('active')) resetIdle(); },
  account: st => applyAccount(st),
  hostFS: setHostFS };
const feedCard = $('feed-card');
for (const evName of ['click', 'dblclick', 'mousedown', 'pointerdown']) {
  feedCard.addEventListener(evName, e => e.stopPropagation());
}
feedCard.addEventListener('mouseenter', () => { overBar = true; });
feedCard.addEventListener('mouseleave', () => { overBar = false; if (document.body.classList.contains('active')) resetIdle(); });
for (const b of document.querySelectorAll('.fc-ch[data-ch]')) {
  b.onclick = () => post('/feed/action?a=channel&v=' + encodeURIComponent(b.dataset.ch));
}
$('fc-refresh').onclick = () => post('/feed/action?a=refresh');
$('fc-full').onclick = () => post('/feed/action?a=open_full');
$('fc-list').onclick = () => post('/feed/action?a=toggle_list');
$('fc-details').onclick = () => post('/feed/action?a=details');
$('fc-next-ep').onclick = () => post('/feed/action?a=next_ep');
$('fc-prev').onclick = () => post('/feed?to=prev');
$('fc-next').onclick = () => post('/feed?to=next');
$('fc-retry').onclick = () => {
  feedPlayErr = '';
  feedLoadSub = '正在重新加载…';
  if (feedData) feedData = Object.assign({}, feedData, {err: ''});
  rateSwitch = null; endRateFreeze();
  clearVideo(v);
  cur = null;
  show('error', false);
  paintFeed();
  post('/feed/action?a=retry');
};
document.addEventListener('wheel', e => {
  if (!feedMode || Math.abs(e.deltaY) < 20) return;
  const now = Date.now();
  if (now - lastFeedWheel < 450) { e.preventDefault(); return; }
  lastFeedWheel = now;
  e.preventDefault();
  post('/feed?to=' + (e.deltaY > 0 ? 'next' : 'prev'));
}, { passive: false });

// The title opens the panel, and keeps the controls while the pointer is on it.
$('ftitle').onclick = () => post('/fullscreen?to=panel');
$('ftitle').addEventListener('mousedown', e => e.preventDefault());
$('ftitle').addEventListener('mouseenter', e => {
  if (!document.body.classList.contains('active') && !pointerMoved(e)) return;
  notePointer(e); overBar = true; wake();
});
$('ftitle').addEventListener('mouseleave', () => { overBar = false; if (document.body.classList.contains('active')) resetIdle(); });

// --- playback ---
onV('play', () => { feedPlayErr = ''; show('ended', false); syncPaused(); paintFeed(); if (document.body.classList.contains('active')) resetIdle(); });
onV('loadeddata', () => { paintFeed(); });
onV('canplay', () => { paintFeed(); });
onV('volumechange', () => { if (!MUTED) { store.set('volume', v.volume); store.set('muted', v.muted); } });
onV('ratechange', () => { if (v.readyState && !hold.on && !rateSwitch) store.set('speed', v.playbackRate); });
onV('loadedmetadata', () => {
  if (rateSwitch && cur && rateSwitch.key === cur.key) {
    v.playbackRate = hold.on ? HOLD_RATE : rateSwitch.rate;
    const targetT = Math.min(rateSwitch.t, Math.max(0, (isFinite(v.duration) ? v.duration : rateSwitch.t) - 0.1));
    if (targetT > 0.1) v.currentTime = targetT;
    dmSeek();
    if (!v._mse || isBufferedAt(v, targetT)) finishRateSwitch(v);
    syncPaused();
    return;
  }
  v.playbackRate = hold.on ? HOLD_RATE : store.get('speed', 1);
  if (switching) { v.currentTime = Math.min(switching.t, Math.max(0, v.duration - 1)); toast('已切换至 ' + switching.label); switching = null; }
  else if (cur && cur.start > 3 && cur.start < v.duration - 5) { v.currentTime = cur.start; toast('从 ' + clock(cur.start) + ' 继续播放'); }
  dmSeek();
  syncPaused();
  if (cur && v.videoWidth) post('/meta?v=' + cur.vid + '&w=' + v.videoWidth + '&h=' + v.videoHeight);
});
onV('timeupdate', () => { if (!v.paused && Date.now() - lastReport > 5000) report(false); });
const goesOn = () => cur && cur.autoNext && hasNext();
onV('ended', () => {
  const next = nextReady();
  if (next) return goOn(next, true);
  report(true);
  if (goesOn()) {
    document.body.classList.remove('active'); clearTimeout(idleTimer);
    // On to the next with no screen between: the app plays it, and the
    // page holds this frame until it shows.
    advancing = freeze();
    syncPaused();
    post('/step?v=' + cur.vid + '&to=ended');
    // Should the app not go on, as when the setting just changed, say so.
    const my = token;
    setTimeout(() => { if (my === token) { unfreeze(); endScreen(); } }, 3000);
    return;
  }
  endScreen();
  if (hasNext()) post('/step?v=' + cur.vid + '&to=ended');
});
function endScreen() {
  $('endtitle').textContent = hasNext() ? '第 ' + cur.ep + ' 集已播完' : '全剧终';
  show('ended', true);
}
onV('error', () => {
  if (v._mse && v._mse.fallbackNative && !v._mse.failed) { v._mse.fallbackNative(); return; }
  if (v.getAttribute('src')) { rateSwitch = null; unfreeze(); feedPlayErr = '视频无法解码或片源已失效，请重试'; $('emsg').textContent = '视频无法解码，请重试'; show('error', true); }
});
onV('dblclick', e => { e.preventDefault(); toggleFS(); });

$('prev').onclick = () => step('prev');
$('next').onclick = $('endnext').onclick = () => step('next');
$('replay').onclick = () => { v.currentTime = 0; v.play(); };
$('retry').onclick = () => { show('error', false); if (cur) { post('/retry?v=' + cur.vid); const c = cur; cur = null; load(c); } };

// Full controls show only while the pointer moves or interacts with them;
// when paused and idle, the bar collapses smoothly to the progress bar alone.
let idleTimer, lastX = null, lastY = null;
const pointerMoved = e => lastX !== e.clientX || lastY !== e.clientY;
const notePointer = e => { lastX = e.clientX; lastY = e.clientY; };
function sleep() {
  clearTimeout(idleTimer);
  if (!busy()) document.body.classList.remove('active');
}
function resetIdle() {
  clearTimeout(idleTimer);
  if (dmTyping()) return;
  idleTimer = setTimeout(sleep, 2000);
}
function wake() {
  document.body.classList.add('active');
  resetIdle();
}
function syncPaused() {
  const shown = !!(v && v.paused && v.getAttribute('src') && !advancing && !rateSwitch && !rateFreeze && !(v.ended && goesOn())
    && $('loading').hidden && $('error').hidden && $('ended').hidden);
  document.body.classList.toggle('paused', shown);
  if (dmTyping()) {
    document.body.classList.add('active');
    clearTimeout(idleTimer);
  }
  paintFeed();
}
// The controls stay while the pointer is on them, typing, drags or a menu is open.
let overBar = false;
const busy = () => overBar || dmTyping() || document.querySelector('.track.drag') || document.querySelector('.menu.open');
document.addEventListener('mousemove', e => {
  if (!pointerMoved(e)) return;
  notePointer(e);
  const bar = $('bar'), ftitle = $('ftitle');
  overBar = (bar && bar.matches(':hover')) || (ftitle && ftitle.matches(':hover'));
  wake();
});
document.addEventListener('mouseleave', () => {
  lastX = lastY = null;
  overBar = false;
  if (!busy()) sleep();
});
onV('pause', () => {
  if (rateSwitch || rateFreeze) return;
  if (!v.ended) report(false);
  if (advancing || (v.ended && goesOn())) return; // going on: no controls
  syncPaused();
});

// --- keys, from the page, or from the app while its own UI has the focus ---
const SPEEDS = [0.75, 1, 1.25, 1.5, 2, 3];
function seek(d) {
  if (!v.duration) return;
  v.currentTime = Math.max(0, Math.min(v.duration - 0.1, v.currentTime + d));
  toast((d < 0 ? '快退 ' : '快进 ') + Math.abs(d) + ' 秒');
}
function volume(d) {
  v.muted = false; v.volume = Math.max(0, Math.min(1, Math.round((v.volume + d) * 10) / 10));
  toast('音量 ' + Math.round(v.volume * 100) + '%');
}
function speed(d) {
  const curRate = rateSwitch ? rateSwitch.rate : v.playbackRate;
  let i = SPEEDS.findIndex(x => x >= curRate - 0.01); if (i < 0) i = 1;
  i = Math.max(0, Math.min(SPEEDS.length - 1, i + d));
  applyRate(SPEEDS[i], true);
  toast(SPEEDS[i] + 'x 倍速');
}
function key(k, shift) {
  if (feedMode && !shift && (k === 'ArrowUp' || k === 'w' || k === 'W' || k === 'k' || k === 'K')) { post('/feed?to=prev'); return true; }
  if (feedMode && !shift && (k === 'ArrowDown' || k === 's' || k === 'S' || k === 'j' || k === 'J')) { post('/feed?to=next'); return true; }
  if (feedMode && !shift && k === 'Enter') { post('/feed/action?a=open_full'); return true; }
  if (shift && k === 'ArrowRight') step('next');
  else if (shift && k === 'ArrowLeft') step('prev');
  else if (k === ' ') { if (v.paused) { v.play(); toast('播放'); } else { v.pause(); toast('暂停'); } }
  else if (k === 'ArrowLeft') seek(-5);
  else if (k === 'ArrowRight') seek(5);
  else if (k === 'ArrowUp') volume(0.1);
  else if (k === 'ArrowDown') volume(-0.1);
  else if (k === 'm' || k === 'M') { v.muted = !v.muted; toast(v.muted ? '已静音' : '取消静音'); }
  else if (k === '[' || k === '-') speed(-1);
  else if (k === ']' || k === '=') speed(1);
  else if (k === '\\') { applyRate(1, true); toast('1x 倍速'); }
  else if (k === 'f' || k === 'F') toggleFS();
  else if (k === 'd' || k === 'D') dmToggle();
  else if (k === 'Escape' && (HOST_FS || feedMode)) post('/fullscreen?to=off');
  else return false;
  if (document.body.classList.contains('active')) resetIdle();
  return true;
}
// Holding → or space plays at 2x until it is let go, as video apps have
// it, and leaves playback as it was: a paused video plays while held and
// pauses again. A tap still skips 5 seconds, or plays and pauses, once
// let go. With the setting on, held 3 seconds it locks: 2x stays once
// let go, until any key is pressed.
//
// Keys come from the page, or from the app while its own UI has the
// keyboard: the app sees no release, so one of its presses waits for the
// page's release (the page has the keyboard from then on), or for its
// own repeats, which while they come mean the key is still held.
const HOLD_RATE = 2, HOLD_DELAY = 300, LOCK_AFTER = 3000;
const APP_TAP = 700;   // ms with no release nor repeat: the app's press was a tap
const APP_GONE = 250;  // ms with no repeat from the app: let go
const hold = { on: false, locked: false, lockable: false, key: '', timer: 0, lockTimer: 0, since: 0,
  rate: 1, paused: false, app: false, appTimer: 0, appLast: 0 };
const HOLD_KEYS = { ArrowRight: () => seek(5), ' ': () => key(' ', false) };
function holdStart() {
  clearTimeout(hold.timer); hold.timer = 0;
  if (hold.on || !v.getAttribute('src')) return;
  hold.on = true; hold.rate = v.playbackRate; hold.paused = v.paused;
  v.playbackRate = HOLD_RATE;
  if (v.paused) v.play().catch(() => {});
  $('hold').classList.add('show');
  if (hold.lockable) hold.lockTimer = setTimeout(holdLock, Math.max(0, LOCK_AFTER - (Date.now() - hold.since)));
}
function holdLock() {
  hold.lockTimer = 0;
  if (!hold.on || hold.locked) return;
  hold.locked = true;
  $('hold').classList.add('locked');
  toast('已锁定 2x 倍速，按任意键退出');
}
function holdReset() {
  clearTimeout(hold.timer); clearTimeout(hold.lockTimer); clearTimeout(hold.appTimer);
  hold.timer = hold.lockTimer = hold.appTimer = 0;
  hold.on = false; hold.locked = false; hold.key = ''; hold.app = false;
  $('hold').classList.remove('show', 'locked');
}
// holdEnd stops it; a locked one only when forced.
function holdEnd(force) {
  clearTimeout(hold.timer); hold.timer = 0;
  if (!hold.on) { if (!hold.locked) hold.key = ''; return; }
  if (hold.locked && !force) return;
  const wasLocked = hold.locked;
  holdReset();
  applyRate(store.get('speed', hold.rate), false);
  if (hold.paused && !wasLocked) v.pause();
}
// A speed chosen meanwhile, as from the menu, ends it where it is.
onV('ratechange', () => {
  if (!hold.on || rateSwitch || !v.readyState || v.playbackRate === HOLD_RATE) return; // a new episode's load resets it
  holdReset();
  store.set('speed', v.playbackRate);
});
// unlock takes the key that ends a lock, so that it does nothing else.
function unlock() {
  if (!hold.locked) return false;
  holdEnd(true); toast('已退出倍速锁定');
  return true;
}
// press is a hold key going down, from the page or (app) the app.
function press(k, repeat, app) {
  if (hold.on) {
    if (k === hold.key && app && hold.app) appHeld();
    return;
  }
  const pending = hold.timer && k === hold.key;
  if (app) {
    if (pending && hold.app) { hold.app = true; holdStart(); appHeld(); return; } // the app's repeat: held
    clearTimeout(hold.timer);
    hold.key = k; hold.app = true; hold.since = Date.now();
    hold.timer = setTimeout(() => { hold.timer = 0; hold.key = ''; hold.app = false; HOLD_KEYS[k](); }, APP_TAP);
    return;
  }
  if (!repeat) {
    if (pending) return;
    hold.key = k; hold.app = false; hold.since = Date.now();
    hold.timer = setTimeout(holdStart, HOLD_DELAY);
    return;
  }
  // A repeat: held, as after a press the app took, whose release the page sees.
  if (!pending) { hold.key = k; hold.since = Date.now() - HOLD_DELAY; }
  hold.app = false;
  holdStart();
}
// appHeld notes the app's repeat: with none for a while, the key is up.
function appHeld() {
  hold.appLast = Date.now();
  clearTimeout(hold.appTimer);
  hold.appTimer = setTimeout(() => { hold.appTimer = 0; if (hold.app) holdEnd(); }, APP_GONE);
}
function release(k) {
  if (k !== hold.key) return;
  if (hold.timer) { clearTimeout(hold.timer); hold.timer = 0; hold.key = ''; hold.app = false; HOLD_KEYS[k](); }
  else holdEnd();
}
// In the capture phase, so that the <video>'s own keys don't act twice.
document.addEventListener('keydown', e => {
  if (dmTyping()) {
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      dmInput.blur();
    }
    return;
  }
  if (hold.locked) {
    if (e.repeat && e.key === hold.key) { e.preventDefault(); e.stopPropagation(); return; } // still held from before
    unlock();
    if (!(e.metaKey || e.ctrlKey || e.altKey)) { e.preventDefault(); e.stopPropagation(); }
    return;
  }
  if (e.metaKey || e.ctrlKey || e.altKey) return;
  if (HOLD_KEYS[e.key] && !e.shiftKey) {
    e.preventDefault(); e.stopPropagation();
    press(e.key, e.repeat, false);
    return;
  }
  if (key(e.key, e.shiftKey)) { e.preventDefault(); e.stopPropagation(); }
}, true);
document.addEventListener('keyup', e => {
  if (dmTyping()) return;
  if (!HOLD_KEYS[e.key]) return;
  e.preventDefault(); e.stopPropagation();
  if (hold.locked) { if (e.key === hold.key) hold.key = ''; return; }
  release(e.key);
}, true);
window.addEventListener('blur', () => holdEnd());
document.addEventListener('visibilitychange', () => holdEnd());
// The setting, as it changes: off ends a lock now.
window.smovie.autoNext = on => { if (cur) cur.autoNext = !!on; };
window.smovie.preroll = preroll;
window.smovie.holdLock = on => { hold.lockable = !!on; if (!on) holdEnd(true); };
window.smovie.key = k => {
  if (dmTyping()) return false;
  if (hold.locked) {
    // The held key's own repeats, still coming from the app, don't end it.
    if (k === hold.key && hold.app && Date.now() - hold.appLast < APP_GONE) { hold.appLast = Date.now(); return true; }
    return unlock();
  }
  if (HOLD_KEYS[k]) { press(k, false, true); return true; }
  return k.startsWith('Shift+') ? key(k.slice(6), true) : key(k, false);
};

// --- the custom controls ---
const pad2 = n => String(n).padStart(2, '0');
function hms(s) {
  s = Math.max(0, Math.floor(s || 0));
  const h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60;
  return (h ? h + ':' + pad2(m) : m) + ':' + pad2(s % 60);
}
// slider makes el a horizontal slider: set(frac) as it is dragged or
// clicked, done() once let go, tip(frac) the text over the pointer.
function slider(el, set, done, tip) {
  const frac = e => { const r = el.getBoundingClientRect(); return Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)); };
  const tipEl = el.querySelector('.tip');
  el.addEventListener('pointermove', e => {
    if (!tipEl || !tip) return;
    const f = frac(e); tipEl.textContent = tip(f); tipEl.style.left = (f * 100) + '%';
  });
  el.addEventListener('pointerdown', e => {
    if (e.button !== 0) return;
    e.preventDefault(); el.setPointerCapture(e.pointerId); el.classList.add('drag'); wake(); set(frac(e));
  });
  el.addEventListener('pointermove', e => { if (el.classList.contains('drag')) set(frac(e)); });
  const end = e => { if (!el.classList.contains('drag')) return; el.classList.remove('drag'); if (done) done(frac(e)); wake(); };
  el.addEventListener('pointerup', end); el.addEventListener('pointercancel', end);
}
const setBar = (el, f) => {
  f = Math.max(0, Math.min(1, f || 0)) * 100 + '%';
  el.querySelector('.fill').style.width = f; el.querySelector('.knob').style.left = f;
};
let scrub = -1; // the time being dragged to
function paintTime() {
  const d = isFinite(v.duration) ? v.duration : 0, t = scrub >= 0 ? scrub : v.currentTime;
  $('tcur').textContent = hms(t); $('tdur').textContent = hms(d);
  setBar($('prog'), d ? t / d : 0);
  let b = 0;
  for (let i = 0; i < v.buffered.length; i++) if (v.buffered.start(i) <= t + 0.5) b = Math.max(b, v.buffered.end(i));
  $('prog').querySelector('.buf').style.width = (d ? 100 * b / d : 0) + '%';
}
function paintVolume() {
  document.body.classList.toggle('muted', v.muted || v.volume === 0);
  setBar($('volbar'), v.muted ? 0 : v.volume);
}
function paintSpeed() {
  const r = rateSwitch ? rateSwitch.rate : v.playbackRate;
  $('spd').textContent = (Math.round(r * 100) / 100) + 'x';
  for (const b of $('spdmenu').children) b.classList.toggle('on', Math.abs(+b.dataset.r - r) < 0.01);
}
function togglePlay() { if (!v.getAttribute('src')) return; if (v.paused) v.play().catch(() => {}); else v.pause(); }
function syncMenus() {
  const open = !!document.querySelector('.menu.open');
  $('bar').classList.toggle('menu-open', open);
  if (!open && document.body.classList.contains('active')) resetIdle();
}
function setupControls() {
  document.body.classList.add('custom');
  v.controls = false;
  const bar = $('bar');
  bar.addEventListener('mouseenter', e => {
    if (!document.body.classList.contains('active') && !pointerMoved(e)) return;
    notePointer(e); overBar = true; wake();
  });
  bar.addEventListener('mouseleave', () => { overBar = false; if (document.body.classList.contains('active')) resetIdle(); });
  // Buttons take no focus, so that Space and the arrows stay the player's.
  bar.addEventListener('mousedown', e => { if (e.target.closest('button')) e.preventDefault(); });
  bar.addEventListener('dblclick', e => e.stopPropagation());
  $('play').onclick = togglePlay;
  $('fs').onclick = toggleFS;
  $('mute').onclick = () => { if (v.muted || v.volume === 0) { v.muted = false; if (!v.volume) v.volume = 0.5; } else v.muted = true; };
  const menu = $('spdmenu');
  for (const r of SPEEDS.slice().reverse()) {
    const b = document.createElement('button');
    b.dataset.r = r; b.textContent = r + 'x';
    b.onclick = () => { applyRate(r, true); menu.classList.remove('open'); syncMenus(); toast(r + 'x 倍速'); };
    menu.appendChild(b);
  }
  $('spd').onclick = e => { e.stopPropagation(); $('qmenu').classList.remove('open'); menu.classList.toggle('open'); syncMenus(); paintSpeed(); };
  $('q').onclick = e => {
    e.stopPropagation(); menu.classList.remove('open');
    if ($('qmenu').classList.toggle('open')) openQMenu();
    syncMenus();
  };
  document.addEventListener('pointerdown', e => {
    const w = e.target.closest('.wrap');
    let closed = false;
    for (const m of document.querySelectorAll('.menu.open')) if (!w || !w.contains(m)) { m.classList.remove('open'); closed = true; }
    if (closed) syncMenus();
  });
  slider($('prog'), f => { if (v.duration) { scrub = f * v.duration; paintTime(); } },
    f => { if (v.duration) v.currentTime = Math.min(v.duration - 0.1, f * v.duration); scrub = -1; paintTime(); },
    f => hms(f * (v.duration || 0)));
  slider($('volbar'), f => { v.muted = false; v.volume = Math.round(f * 100) / 100; });
  // A click on the picture plays or pauses; a double click is full screen.
  onV('click', togglePlay);
  ['timeupdate', 'durationchange', 'progress', 'seeked', 'emptied', 'loadedmetadata'].forEach(e => onV(e, paintTime));
  onV('volumechange', paintVolume);
  onV('ratechange', paintSpeed);
  onV('loadedmetadata', paintQuality);
  onV('emptied', paintQuality);
  const playing = () => { if (rateSwitch) return; document.body.classList.toggle('playing', !v.paused); };
  onV('play', playing); onV('pause', playing);
  paintTime(); paintVolume(); paintSpeed(); paintQuality();
}

// --- quality ---
const qlabel = px => px + 'P';
// playingPx is the resolution that plays, the shorter side, as the API
// counts it.
const playingPx = () => v.videoWidth ? Math.min(v.videoWidth, v.videoHeight) : 0;
function paintQuality() {
  const px = playingPx();
  $('q').innerHTML = px ? qlabel(px) + (px >= 720 ? '<sup>HD</sup>' : '') : '清晰度';
}
function paintQMenu() {
  const m = $('qmenu'), px = playingPx();
  m.innerHTML = '';
  if (!quals.length) {
    const h = document.createElement('div'); h.className = 'hint'; h.textContent = '正在获取清晰度…'; m.appendChild(h);
    return;
  }
  quals.forEach((q, i) => {
    const b = document.createElement('button');
    b.innerHTML = '<span class="lab">' + qlabel(q) + (q >= 1080 ? ' 超清' : q >= 720 ? ' 高清' : ' 标清') + '</span>';
    b.classList.toggle('on', q === px);
    b.onclick = () => {
      m.classList.remove('open');
      syncMenus();
      if (!cur || q === px) return;
      switching = {t: v.currentTime, label: qlabel(q)};
      post('/quality?v=' + cur.vid + '&q=' + (i === 0 ? 0 : q) + '&t=' + v.currentTime.toFixed(1));
    };
    m.appendChild(b);
  });
}
async function openQMenu() {
  paintQMenu();
  if (quals.length || !cur) return;
  const vid = cur.vid;
  try {
    const q = await (await fetch('/qualities?v=' + vid)).json();
    if (cur && cur.vid === vid && Array.isArray(q)) { quals = q; if ($('qmenu').classList.contains('open')) paintQMenu(); }
  } catch (_) {}
}
v.volume = store.get('volume', 1); v.muted = MUTED || store.get('muted', false);
if (CUSTOM) setupControls();
refreshNav();
fetch('/current').then(r => r.json()).then(load).catch(() => {});
fetch('/feed/state').then(r => r.json()).then(m => { if (m && m.active) window.smovie.feedMeta(m); }).catch(() => {});
fetch('/account/status').then(r => r.json()).then(applyAccount).catch(() => {});
</script>
</body></html>`
