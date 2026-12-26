// smovie is a native player for Hongguo short dramas, laid out as a
// streaming service: a featured banner and rows of posters, category and
// search pages, and a player with the episode list. The interface is
// MyGo's native UI; only the <video> plays in a web view, as native UI has
// no codecs or sound.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

const navHeight = 64

// feed is a list of series loaded page by page.
type feed struct {
	items      []hongguo.Series
	page       int
	totalPages int
	loading    bool
	err        string
	seq        int
	loadedAt   time.Time       // of the first page, to refresh it once old
	genres     []hongguo.Genre // a category's, to narrow it to
}

// Feeds are keyed by what they list: a category ("real-drama"), one of
// its genres ("real-drama/clan"), a chart ("rank/hot-drama") or "search".
func rankKey(slug string) string { return "rank/" + slug }

func (f *feed) more() bool { return !f.loading && f.page < f.totalPages }

type app struct {
	win    *mygo.Window
	winCtl *windowControls
	player *mygo.WebView
	server *mediaServer
	lib    *library
	theme  *ui.Theme

	page     string // "home", a category slug, "search" or "watch"
	backTo   string // the page "watch" returns to
	query    string
	searched string

	feeds   map[string]*feed // by category slug, and "search"
	scrolls map[string]*ui.ScrollState
	hero    int // which featured series the home banner shows
	heroAt  time.Time

	images *imageCache

	history      []watched
	feedHistory  []watched
	continueTab  string // "mylist" (default), "all", "feed"
	historyTab   string // "normal" (default), "feed"
	confirmClear bool   // asking whether to empty the history

	myList       []listed
	episodeCache map[string]*hongguo.Detail // by series ID

	// The details dialog.
	detailsOpen        bool
	detailsOf          hongguo.Series
	details            *hongguo.Detail
	detailsErr         string
	detailsSeq         int
	detailsRange       int
	detailsUpcoming    bool
	detailsPublishAt   time.Time
	detailsReleaseNote string
	detailsReserveHeat string

	// Local reservations & release monitor (account-free).
	reservations          []reservation
	reserveChecking       bool
	reserveMonitorStarted bool
	pendingNotice         *toastNotice
	reserveCalOpen        bool
	reserveCalMonth       time.Time
	reserveCalSelected    string

	// Upcoming page (release calendar & official reservation charts).
	upcomingMode         string
	calendarDates        []string
	calendarDate         string
	calendarFeeds        map[string]*calendarFeed
	calendarBootstrapped bool
	calendarBootLoading  bool
	subscribeBoard       string
	subscribeFeeds       map[string]*subscribeRankFeed

	// Vertical short-drama feed mode.
	feedChannel       string
	discoverStreams   map[string]*discoverStream
	feedPlaySeq       int
	feedPendingPlay   bool
	feedDebounceTimer *time.Timer
	feedPrefetchTimer *time.Timer
	feedWheelAt       time.Time

	// uiTestMu serializes headless test callbacks when a.win is nil.
	uiTestMu sync.Mutex

	// playerEvalMu serializes page.Eval calls issued by tellPlayer in FIFO order
	// so rapid pause/feedMeta/load sequences cannot race in the WebView.
	playerEvalMu      sync.Mutex
	playerEvalQueue   []string
	playerEvalRunning bool
	playerEvalHook    func(script string)

	saved      settings // as last saved
	videoCache int      // index of videoCacheSizes
	quality    int      // the highest resolution to play; 0 for any
	usage      usage

	// What plays.
	series    *hongguo.Series
	detail    *hongguo.Detail
	detailErr string
	detailSeq int
	current   int // episode index
	job       *job
	playSeq   int
	aspects   map[string]float32 // width over height, by episode
	autoNext  bool
	holdLock  bool
	epRange   int // which block of 50 episodes the list shows

	// What the site tells of series and episodes, by ID, for the watch
	// page; which comments it shows, and whether the description is open.
	infos     map[string]*loaded[hongguo.SeriesInfo]
	epInfos   map[string]*loaded[hongguo.EpisodeInfo]
	seriesTab bool
	// The seasons of collections, by album; those the user follows; and
	// whether the episode panel shows the seasons rather than episodes.
	seasons      map[string]*loaded[[]hongguo.Season]
	seasonDisk   map[string][]hongguo.Season // the seasons found before, on disk
	albums       []followed
	panelSeasons bool

	// The genre each category shows ("" for all of it), and the chart the
	// home page and the charts page show.
	genre    map[string]string
	board    string
	descOpen bool

	// The player fills the screen; the window was not in full screen
	// before, so it leaves it after.
	playerFull     bool
	windowedBefore bool
	// fullPanel shows the episode's panel beside the player in full screen.
	fullPanel bool
	// panelFull is the setting: on macOS, the app fills the screen with
	// the player, as hostFullScreen says.
	panelFull bool

	// updates is whether the updater runs, which it does not in tests;
	// autoUpdate whether it checks in the background, and newVersion the
	// newer version its last check found.
	updates           bool
	autoUpdate        bool
	newVersion        string
	pendingUpdate     *appUpdate
	updateDownloading bool
	updateProgress    float32
	pendingToast      string

	// Hot-updatable protocol policy status and optional remote signer inputs.
	protocolStatus   hongguo.ProtocolStatus
	protocolChecking bool
	pendingProtocol  *protocolUpdate
	protocolUpdating bool
	signerURL        string
	signerToken      string

	// Hongguo account session & native QR login dialog state.
	// accountMu protects accountSnapshot for concurrent mediaServer HTTP reads.
	accountMu         sync.RWMutex
	accountSnapshot   *hongguo.AccountSession
	account           *hongguo.AccountSession
	accountGen        int
	accountDialogOpen bool
	loginGen          int
	loginCancel       context.CancelFunc
	qrLoading         bool
	qrChallenge       *hongguo.QRLoginChallenge
	qrBitmap          *ui.Bitmap
	qrStatus          hongguo.QRPollStatus
	qrErr             string

	// Remote related recommendations (by series ID), trending search queries,
	// and live search page state.
	recommends          map[string]*loaded[[]hongguo.Series]
	hotSearch           *loaded[[]hongguo.HotQuery]
	searchInput         ui.Handle
	searchSuggestions   []string
	suggestSeq          int
	suggestQuery        string
	searchDebounceAt    time.Time
	searchDebounceQuery string
}

func newApp() *app {
	st := loadSettings()
	a := &app{
		page:           "home",
		backTo:         "home",
		feeds:          map[string]*feed{},
		aspects:        map[string]float32{},
		scrolls:        map[string]*ui.ScrollState{},
		lib:            newLibrary(),
		theme:          netflixTheme(),
		history:         loadHistory(),
		feedHistory:     loadFeedHistory(),
		continueTab:     "mylist",
		historyTab:      "normal",
		myList:          loadMyList(),
		reservations:   loadReservations(),
		albums:         loadAlbums(),
		genre:          map[string]string{},
		board:          hongguo.Rankings[0].Slug,
		upcomingMode:   "calendar",
		subscribeBoard: hongguo.SubscribeBoards[0].Content,
		calendarFeeds:  map[string]*calendarFeed{},
		subscribeFeeds: map[string]*subscribeRankFeed{},
		feedChannel:    hongguo.FeedChannels[0].Slug,
		discoverStreams: map[string]*discoverStream{},
		seasons:        map[string]*loaded[[]hongguo.Season]{},
		episodeCache:   map[string]*hongguo.Detail{},
		infos:          map[string]*loaded[hongguo.SeriesInfo]{},
		epInfos:        map[string]*loaded[hongguo.EpisodeInfo]{},
		recommends:     map[string]*loaded[[]hongguo.Series]{},
		autoNext:       st.AutoNext,
		holdLock:       st.HoldLock,
		panelFull:      st.PanelFullScreen,
		signerURL:      st.SignerURL,
		signerToken:    st.SignerToken,
		protocolStatus: hongguo.CurrentProtocolStatus(),
		saved:          st,
		videoCache:     st.VideoCache,
		quality:        st.Quality,
		current:        -1,
		heroAt:         time.Now(),
	}
	a.lib.limit.Store(videoCacheSizes[st.VideoCache])
	go a.lib.prune()
	return a
}

func (a *app) feed(key string) *feed {
	f, ok := a.feeds[key]
	if !ok {
		f = &feed{}
		a.feeds[key] = f
	}
	return f
}

func (a *app) scroll(key string) *ui.ScrollState {
	s, ok := a.scrolls[key]
	if !ok {
		s = &ui.ScrollState{}
		a.scrolls[key] = s
	}
	return s
}

// loadFeed loads page of a feed; a page after the first is added to it.
func (a *app) loadFeed(key string, page int) {
	f := a.feed(key)
	f.seq++
	seq := f.seq
	f.loading, f.err = true, ""
	query := a.searched
	win := a.win
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var p *hongguo.Page
		var err error
		switch cat, genre, narrowed := strings.Cut(key, "/"); {
		case key == "search":
			p, err = hongguo.Search(ctx, query, page)
		case cat == "rank":
			p, err = hongguo.Rank(ctx, genre, page)
		case narrowed:
			p, err = hongguo.BrowseGenre(ctx, cat, genre, page)
		default:
			p, err = hongguo.Browse(ctx, key, page)
		}
		if win == nil {
			return
		}
		win.Update(func() {
			if seq != f.seq {
				return
			}
			f.loading = false
			if err != nil {
				if page <= 1 && len(f.items) > 0 {
					// Keeps what showed, from the disk or before, as its first
					// page, and tries again in a minute.
					f.page = max(f.page, 1)
					f.loadedAt = time.Now().Add(time.Minute - catalogTTL)
					return
				}
				f.err = err.Error()
				return
			}
			if page <= 1 {
				f.loadedAt = time.Now()
				if key != "search" {
					saveCatalog(key, p)
				}
			}
			if page <= 1 {
				f.items = nil
			}
			if len(p.Genres) > 0 {
				f.genres = p.Genres
			}
			seen := map[string]bool{}
			for _, s := range f.items {
				seen[s.ID] = true
			}
			for _, s := range p.Items {
				if !seen[s.ID] {
					f.items = append(f.items, s)
				}
			}
			f.page, f.totalPages = p.Page, p.TotalPages
		})
	}()
}

// ensureFeed loads the first page of a feed once.
// A category shows at once what the disk kept of it, while it loads.
func (a *app) ensureFeed(key string) *feed {
	f := a.feed(key)
	if f.page == 0 && !f.loading && f.err == "" {
		if key != "search" && len(f.items) == 0 {
			if p, ok := loadCatalog(key); ok {
				f.items, f.page, f.totalPages, f.genres = p.Items, 1, p.TotalPages, p.Genres
				f.page = 0 // still loads it afresh below
			}
		}
		a.loadFeed(key, 1)
	}
	return f
}

// refreshFeeds loads again the first page of the lists that loaded long
// ago and showed no more of it, as the catalog and charts change.
func (a *app) refreshFeeds() {
	for key, f := range a.feeds {
		if key != "search" && f.page == 1 && !f.loading && time.Since(f.loadedAt) > catalogTTL {
			a.loadFeed(key, 1)
		}
	}
}

func (a *app) openSearch(c *ui.Context) {
	a.go_("search")
	a.scroll("search").Y = 0
	if c != nil {
		a.searchInput.Focus(c)
	}
}

func (a *app) search(q string) {
	q = strings.TrimSpace(q)
	a.searchDebounceQuery = ""
	a.searchDebounceAt = time.Time{}
	if q == "" {
		a.searched = ""
		f := a.feed("search")
		f.seq++
		f.items = nil
		f.loading = false
		f.err = ""
		f.page, f.totalPages = 0, 0
		return
	}
	a.searched = q
	a.feed("search").items = nil
	a.loadFeed("search", 1)
	a.go_("search")
	a.scroll("search").Y = 0
}

// go_ shows a page.
func (a *app) go_(page string) {
	if a.page == "feed" && page != "feed" {
		a.leaveFeed(page == "watch")
	} else if a.page == "watch" && page != "watch" && page != "feed" {
		a.tellPlayer("smovie.pause", nil) // as streaming apps do on leaving the player
	}
	if page != "watch" {
		a.backTo = page
	}
	if page == "settings" && a.page != "settings" {
		a.measureUsage()
	}
	prev := a.page
	a.page = page
	if page == "feed" && prev != "feed" {
		a.enterFeed()
	}
}

// watchOf returns the history of the series, if it was played.
func (a *app) watchOf(id string) (watched, bool) {
	for _, w := range a.history {
		if w.Series.ID == id {
			return w, true
		}
	}
	return watched{}, false
}

// feedWatchOf returns the feed-mode watch record of the series, if any.
func (a *app) feedWatchOf(id string) (watched, bool) {
	for _, w := range a.feedHistory {
		if w.Series.ID == id {
			return w, true
		}
	}
	return watched{}, false
}

// lastEpisode is the episode index a series picks up at: where it was
// left, or the first again once it was watched to its end.
func (a *app) lastEpisode(id string) (int, bool) {
	w, ok := a.watchOf(id)
	if !ok || w.Finished {
		return 0, ok
	}
	return w.Episode, true
}

func (a *app) lastFeedEpisode(id string) (int, bool) {
	if ep, ok := a.lastEpisode(id); ok {
		return ep, true
	}
	w, ok := a.feedWatchOf(id)
	if !ok || w.Finished {
		return 0, ok
	}
	return w.Episode, true
}

// --- playback ---

// open shows a series and plays it from where the user left it.
func (a *app) open(s hongguo.Series) { a.openAt(s, -1) }

// openAt shows a series and plays its episode index ep, or, for -1,
// where the user left it.
func (a *app) openAt(s hongguo.Series, ep int) {
	a.detailsOpen = false
	if a.page == "feed" {
		a.leaveFeed(false)
	}
	if a.page != "watch" {
		a.backTo = a.page
	}
	a.page = "watch"
	if a.player != nil {
		a.player.Focus() // the player takes the keys, as streaming apps' do
	}
	if a.series != nil && a.series.ID == s.ID {
		if ep >= 0 && a.detail != nil && ep != a.current {
			a.play(min(ep, len(a.detail.VIDs)-1))
		}
		return
	}
	start := ep
	if start < 0 {
		start, _ = a.lastEpisode(s.ID)
	}
	a.series = &s
	a.detail, a.detailErr = nil, ""
	a.seriesTab, a.descOpen, a.panelSeasons = false, false, false
	a.current, a.job = -1, nil
	a.epRange = start / epBlock
	a.tellPlayer("smovie.pause", nil)
	a.scroll("watch").Y = 0
	a.detailSeq++
	seq := a.detailSeq
	a.episodes(s, func(d *hongguo.Detail, err error) {
		if seq != a.detailSeq {
			return
		}
		if err != nil {
			a.detailErr = err.Error()
			return
		}
		a.detail = d
		a.play(min(start, len(d.VIDs)-1))
	})
}

// fetchEpisodes is hongguo.Episodes; tests stand in for it.
var fetchEpisodes = hongguo.Episodes

// episodes loads the episodes of a series, once, and gives them to done
// on the main thread.
func (a *app) episodes(s hongguo.Series, done func(*hongguo.Detail, error)) {
	if d, ok := a.episodeCache[s.ID]; ok {
		done(d, nil)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		d, err := fetchEpisodes(ctx, s.ID)
		a.runOnUI(func() {
			if err == nil {
				if d.Intro == "" {
					d.Intro = s.Intro
				}
				if len(d.Tags) == 0 {
					d.Tags = s.Tags
				}
				if d.Cover == "" {
					d.Cover = s.Cover
				}
				a.episodeCache[s.ID] = d
			}
			done(d, err)
		})
	}()
}

// mediaKey is the key of vid's media at the quality chosen: the highest
// there is when that is no higher than the choice.
func (a *app) mediaKey(vid string) string {
	px := a.quality
	if q := a.lib.knownQualities(vid); len(q) > 0 && px >= q[0] {
		px = 0
	}
	return mediaKey(vid, px)
}

func (a *app) play(index int) { a.playAt(index, -1) }

// playAt plays the episode index from start seconds, or, for -1, where
// the user left it.
func (a *app) playAt(index int, start float64) {
	if a.detail == nil || index < 0 || index >= len(a.detail.VIDs) {
		return
	}
	a.current = index
	a.epRange = index / epBlock
	vid := a.detail.VIDs[index]
	key := a.mediaKey(vid)
	if start < 0 {
		start = a.resumeAt(index)
	}
	if a.page == "feed" {
		a.feedHistory = recordWatch(a.feedHistory, a.detail.Series, index, len(a.detail.VIDs))
		saveFeedHistory(append([]watched(nil), a.feedHistory...))
	} else {
		a.history = recordWatch(a.history, a.detail.Series, index, len(a.detail.VIDs))
		saveHistory(append([]watched(nil), a.history...))
	}
	a.lib.cancelOtherResolving(key)
	j := a.lib.ensure(key)
	a.job = j
	info := a.episode(index, start)
	a.lib.setPlaying(key)
	a.server.setCurrent(info)
	a.tellPlayer("smovie.load", info)
	if a.page == "feed" {
		a.syncFeedMeta()
	}
	a.playSeq++
	seq := a.playSeq
	go func() {
		<-j.done
		a.runOnUI(func() {
			if seq != a.playSeq {
				return
			}
			if j.err != nil {
				if a.page == "feed" {
					a.syncFeedMeta()
				}
				return
			}
			// Prefetch the next episode so continuous play does not wait,
			// and have the player open it.
			next := index + 1
			if a.detail == nil || next >= len(a.detail.VIDs) {
				return
			}
			n := a.lib.ensure(a.mediaKey(a.detail.VIDs[next]))
			go func() {
				<-n.done
				a.runOnUI(func() {
					if seq == a.playSeq && n.err == nil && a.detail != nil {
						a.tellPlayer("smovie.preroll", a.episode(next, a.resumeAt(next)))
					}
				})
			}()
		})
	}()
}

// resumeAt is where the user left the episode index.
func (a *app) resumeAt(index int) float64 {
	if w, ok := a.watchOf(a.detail.ID); ok && !w.Finished {
		return w.resumeAt(index)
	}
	if a.page == "feed" {
		if w, ok := a.feedWatchOf(a.detail.ID); ok && !w.Finished {
			return w.resumeAt(index)
		}
	}
	return 0
}

// episode tells the player about the episode index, to play from start.
func (a *app) episode(index int, start float64) episodeInfo {
	vid := a.detail.VIDs[index]
	return episodeInfo{VID: vid, Key: a.mediaKey(vid), SeriesID: a.detail.ID, Ep: index + 1, Total: len(a.detail.VIDs), Title: a.detail.Title, Poster: a.detail.Cover, Start: start, HoldLock: a.holdLock, AutoNext: a.autoNext}
}

// tellPlayer calls a function of the player page with a JSON argument in strict
// FIFO order. A page still loading misses it, and reads the state from /current
// and /feed/state.
func (a *app) tellPlayer(fn string, arg any) {
	if a.player == nil && a.playerEvalHook == nil {
		return // not made yet, or in tests
	}
	data, _ := json.Marshal(arg)
	script := fmt.Sprintf("window.smovie && %s(%s)", fn, data)
	var eval func(string)
	if a.playerEvalHook != nil {
		eval = a.playerEvalHook
	} else {
		page := a.player.Page()
		eval = func(s string) { _, _ = page.Eval(s) }
	}
	a.playerEvalMu.Lock()
	a.playerEvalQueue = append(a.playerEvalQueue, script)
	if a.playerEvalRunning {
		a.playerEvalMu.Unlock()
		return
	}
	a.playerEvalRunning = true
	a.playerEvalMu.Unlock()
	go func() {
		for {
			a.playerEvalMu.Lock()
			if len(a.playerEvalQueue) == 0 {
				a.playerEvalRunning = false
				a.playerEvalMu.Unlock()
				return
			}
			next := a.playerEvalQueue[0]
			a.playerEvalQueue = a.playerEvalQueue[1:]
			a.playerEvalMu.Unlock()
			eval(next)
		}
	}()
}

// step plays the episode before (-1) or after (+1) vid, when vid still
// plays: from the player's buttons and when an episode ends.
func (a *app) step(vid string, delta int, ended bool) {
	a.win.Update(func() {
		if !a.isCurrent(vid) || (ended && !a.autoNext) {
			return
		}
		a.play(a.current + delta)
	})
}

// setQuality plays vid, which plays at pos, at the quality px from now on.
func (a *app) setQuality(vid string, px int, pos float64) {
	a.win.Update(func() {
		a.quality = px
		a.syncSettings()
		if a.isCurrent(vid) && a.mediaKey(vid) != a.server.currentKey() {
			a.playAt(a.current, pos)
		}
	})
}

func (a *app) retry(vid string) {
	a.runOnUI(func() {
		if a.isCurrent(vid) {
			a.lib.invalidate(a.mediaKey(vid))
			a.play(a.current)
		}
	})
}

func (a *app) progress(vid string, pos, dur float64, ended bool) {
	a.runOnUI(func() {
		if !a.isCurrent(vid) {
			return
		}
		if a.page == "feed" {
			if recordProgress(a.feedHistory, a.detail.ID, a.current, pos, dur, ended) {
				saveFeedHistory(append([]watched(nil), a.feedHistory...))
			}
			return
		}
		if recordProgress(a.history, a.detail.ID, a.current, pos, dur, ended) {
			saveHistory(append([]watched(nil), a.history...))
		}
	})
}

// forget takes a series out of the history, offering to put it back.
func (a *app) forget(c *ui.Context, id string) {
	list, w, at := removeWatch(a.history, id)
	if at < 0 {
		return
	}
	a.history = list
	saveHistory(append([]watched(nil), a.history...))
	c.ToastAction("已从观看记录中移除《"+w.Series.Title+"》", "撤销", func() {
		a.history = restoreWatch(a.history, w, at)
		saveHistory(append([]watched(nil), a.history...))
	})
}

// forgetFeed removes a series from the separate vertical feed watch history.
func (a *app) forgetFeed(c *ui.Context, id string) {
	list, w, at := removeWatch(a.feedHistory, id)
	if at < 0 {
		return
	}
	a.feedHistory = list
	saveFeedHistory(append([]watched(nil), a.feedHistory...))
	c.ToastAction("已从刷剧记录中移除《"+w.Series.Title+"》", "撤销", func() {
		a.feedHistory = restoreWatch(a.feedHistory, w, at)
		saveFeedHistory(append([]watched(nil), a.feedHistory...))
	})
}

// forgetAll empties the history.
func (a *app) forgetAll() {
	a.history = nil
	saveHistory(nil)
}

// forgetAllFeed empties the separate feed history.
func (a *app) forgetAllFeed() {
	a.feedHistory = nil
	saveFeedHistory(nil)
}

// hostFullScreen is whether the app, rather than the web view, puts the
// player in full screen, which leaves room for the episode's panel beside
// it. WebView2 (Windows) and WebKitGTK only fill the web view with a
// page's full screen, which stays at its size in the window, so there it
// always does. WKWebView (macOS) shows a page's full screen in a window of
// its own, which stays the way unless the experimental setting is on.
func (a *app) hostFullScreen() bool { return runtime.GOOS != "darwin" || a.panelFull }

// fullScreen is the player page's request: "on", "off" or "toggle", or
// "panel" to open or close the panel beside it. "off" closes the panel
// first, as Escape does.
func (a *app) fullScreen(to string) {
	a.runOnUI(func() {
		if !a.hostFullScreen() && a.page != "feed" {
			return
		}
		switch to {
		case "on":
			a.setPlayerFull(true)
		case "off":
			if a.fullPanel {
				a.setFullPanel(false)
			} else {
				a.setPlayerFull(false)
			}
		case "toggle":
			a.setPlayerFull(!a.playerFull)
		case "panel":
			a.setFullPanel(!a.fullPanel)
		}
	})
}

// setFullPanel opens or closes the panel beside the player in full screen.
func (a *app) setFullPanel(on bool) {
	if on && !a.playerFull || on == a.fullPanel {
		return
	}
	a.fullPanel = on
	a.tellPlayer("smovie.panel", on)
	if a.win != nil {
		a.win.Invalidate()
	}
}

// setPlayerFull shows the player alone over the whole screen, or leaves
// that. It runs on the main thread.
func (a *app) setPlayerFull(on bool) {
	if on == a.playerFull || on && a.page != "watch" && a.page != "feed" {
		return
	}
	a.playerFull = on
	a.setFullPanel(false)
	a.tellPlayer("smovie.fullScreen", on)
	if on {
		if a.win != nil {
			a.windowedBefore = !a.win.IsFullScreen()
			if a.windowedBefore {
				a.win.SetFullScreen(true)
			}
		}
	} else {
		if a.windowedBefore && a.win != nil {
			a.win.SetFullScreen(false)
		}
		// The <video>'s own full screen button put the page in full screen.
		a.tellPlayer("smovie.exitFullScreen", nil)
	}
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *app) meta(vid string, w, h int) {
	a.win.Update(func() { a.aspects[vid] = float32(w) / float32(h) })
}

func (a *app) isCurrent(vid string) bool {
	return a.detail != nil && a.current >= 0 && a.current < len(a.detail.VIDs) && a.detail.VIDs[a.current] == vid
}

// aspect is the width over the height of the episode that plays, 16:9
// until known.
func (a *app) aspect() float32 {
	if a.detail == nil || a.current < 0 || a.current >= len(a.detail.VIDs) {
		return 16.0 / 9
	}
	vid := a.detail.VIDs[a.current]
	if r, ok := a.aspects[vid]; ok {
		return r
	}
	if w, h := a.lib.size(a.mediaKey(vid)); w > 0 && h > 0 {
		return float32(w) / float32(h)
	}
	// Episodes of a series share a shape: use another's.
	for _, v := range a.detail.VIDs {
		if r, ok := a.aspects[v]; ok {
			return r
		}
	}
	return 16.0 / 9
}

// onReady, when set, runs once the window and the player exist.
var onReady func(*app)

func main() {
	// The danmaku API hands each anonymous identity its own subset: keep one.
	hongguo.DanmakuIdentityFile = filepath.Join(configDir(), "danmaku-device.json")
	hongguo.SetOpenhongguoProfileFile(filepath.Join(configDir(), "openhongguo-device.json"))
	var a *app
	hongguo.InitProtocol(hongguo.ProtocolOptions{
		CacheDir:   configDir(),
		AppVersion: mygo.App.Version(),
		OnUpdate: func(st hongguo.ProtocolStatus) {
			if a != nil && a.win != nil {
				a.win.Update(func() {
					a.protocolStatus = st
					if a.pendingProtocol != nil && a.pendingProtocol.Version == st.Version {
						a.pendingProtocol = nil
					}
				})
			}
		},
	})
	a = newApp()
	if a.signerURL != "" {
		_ = hongguo.SetSignerConfig(a.signerURL, a.signerToken)
	}
	srv, err := startMediaServer(a.lib, playerEvents{
		step:          a.step,
		retry:         a.retry,
		meta:          a.meta,
		progress:      a.progress,
		fullScreen:    a.fullScreen,
		quality:       a.setQuality,
		feedStep:      a.feedStepFromPlayer,
		feedAction:    a.feedActionFromPlayer,
		accountStatus: a.playerAccountStatus,
		openLogin:     a.openLoginFromPlayer,
		postDanmaku:   a.postDanmakuFromPlayer,
	})
	if err != nil {
		log.Fatal(err)
	}
	a.server = srv
	srv.hostFS.Store(a.hostFullScreen())
	a.useUpdates()
	// The app uses a fixed dark streaming UI; lock the native appearance to dark
	// so Windows title bars/borders, menus, and embedded web views match it even
	// when the OS is in light mode.
	mygo.Theme.SetSource(mygo.ThemeDark)
	mygo.App.OnNotificationClick(func(id string) {
		a.handleNotificationClick(id)
	})
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:             "红果短剧",
			Width:             1280,
			Height:            820,
			MinWidth:          900,
			MinHeight:         600,
			StateKey:          "main",
			TitleBarStyle:     mygo.TitleBarHiddenInset,
			TitleBarHeight:    navHeight,
			HideWindowButtons: useCustomWindowControls(),
			BackgroundColor:   "#141414",
			Content:           ui.View(a.view),
		})
		win := a.win
		win.SetWindowButtonsTheme(mygo.ThemeDark)
		win.OnMaximize(func() { win.Invalidate() })
		win.OnUnmaximize(func() { win.Invalidate() })
		win.OnEnterFullScreen(func() { win.Invalidate() })
		// Leaving full screen by the system's means, such as F11, leaves the player's too.
		win.OnLeaveFullScreen(func() {
			win.Update(func() {
				a.setPlayerFull(false)
				win.Invalidate()
			})
		})
		a.images = newImageCache(win.Invalidate)
		a.player, err = a.win.NewWebView(mygo.WebViewOptions{
			BackgroundColor: "#000000",
			Page: mygo.PageOptions{
				Autoplay:         mygo.AutoplayAllow,
				PictureInPicture: true,
			},
		})
		if err != nil {
			log.Fatal(err)
		}
		_ = a.player.Page().LoadURL(a.server.playerURL())
		for _, cat := range hongguo.Categories {
			a.ensureFeed(cat.Slug)
		}
		a.watchUpdates()
		a.startReservationMonitor()
		a.restoreAccount()
		a.checkForUpdateOnLaunch()
		a.checkForProtocolUpdateOnLaunch()
		if onReady != nil {
			onReady(a)
		}
		a.win.Invalidate()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
