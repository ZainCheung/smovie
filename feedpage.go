package main

import (
	"context"
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

const (
	feedDebounceDelay = 280 * time.Millisecond
	feedPrefetchDelay = 1500 * time.Millisecond
	feedWheelCooldown = 450 * time.Millisecond
)

type discoverStream struct {
	channel string
	items   []hongguo.Series
	seen    map[string]bool
	index   int
	cursor  string
	hasMore bool
	loading bool
	err     string
	seq     int
}

func (a *app) discoverStreamOf(channel string) *discoverStream {
	if channel == "" {
		channel = hongguo.FeedChannels[0].Slug
	}
	if a.discoverStreams == nil {
		a.discoverStreams = map[string]*discoverStream{}
	}
	st, ok := a.discoverStreams[channel]
	if !ok {
		st = &discoverStream{
			channel: channel,
			seen:    map[string]bool{},
			hasMore: true,
		}
		a.discoverStreams[channel] = st
	}
	return st
}

func (a *app) currentFeedStream() *discoverStream {
	if a.feedChannel == "" {
		a.feedChannel = hongguo.FeedChannels[0].Slug
	}
	return a.discoverStreamOf(a.feedChannel)
}

func (a *app) currentFeedItem() (hongguo.Series, bool) {
	st := a.currentFeedStream()
	if st.index < 0 || st.index >= len(st.items) {
		return hongguo.Series{}, false
	}
	return st.items[st.index], true
}

// buildFeedMeta constructs the metadata shown in the player's top-right card
// when playback is paused in feed mode.
func (a *app) buildFeedMeta() feedMeta {
	if a.page != "feed" {
		return feedMeta{Active: false}
	}
	st := a.currentFeedStream()
	fm := feedMeta{
		Active:  true,
		Channel: st.channel,
		Index:   st.index,
		Total:   len(st.items),
		Pending: a.feedPendingPlay,
		Err:     a.detailErr,
	}
	if fm.Err == "" && len(st.items) == 0 && st.err != "" {
		fm.Err = st.err
	}
	if s, ok := a.currentFeedItem(); ok {
		display := s
		sameDetail := a.detail != nil && (a.detail.ID == s.ID || (a.series != nil && a.series.ID == s.ID))
		if sameDetail {
			display = a.detail.Series
		}
		fm.SeriesID = display.ID
		fm.Title = display.Title
		fm.Cover = display.Cover
		fm.Intro = display.Intro
		fm.Tags = firstN(display.Tags, 4)
		fm.InMyList = a.inMyList(display.ID)
		if sameDetail && a.current >= 0 && a.current < len(a.detail.VIDs) {
			fm.EpLabel = fmt.Sprintf("第 %d 集 / 共 %d 集", a.current+1, len(a.detail.VIDs))
			if a.current+1 < len(a.detail.VIDs) {
				fm.HasNextEp = true
				fm.NextEpNum = a.current + 2
			}
			if fm.Err == "" && a.job != nil && a.job.Finished() && a.job.err != nil {
				fm.Err = a.job.err.Error()
			}
		} else if display.EpisodeLabel != "" {
			fm.EpLabel = display.EpisodeLabel
		} else if display.EpisodeCount > 0 {
			fm.EpLabel = fmt.Sprintf("全%d集", display.EpisodeCount)
		}
	}
	return fm
}

// syncFeedMeta pushes the current feed drama state into the WebView player so
// its paused top-right overlay stays up to date in both windowed and fullscreen modes.
func (a *app) syncFeedMeta() {
	fm := a.buildFeedMeta()
	if a.server != nil {
		a.server.setFeedMeta(fm)
	}
	a.tellPlayer("smovie.feedMeta", fm)
}

func (a *app) enterFeed() {
	if a.feedChannel == "" {
		a.feedChannel = hongguo.FeedChannels[0].Slug
	}
	a.syncFeedMeta()
	if a.player != nil {
		a.player.Focus()
	}
	st := a.currentFeedStream()
	if len(st.items) == 0 && !st.loading {
		a.loadDiscoverStream(st.channel, false)
		return
	}
	if s, ok := a.currentFeedItem(); ok {
		a.scheduleFeedPlay(s, 0)
	}
}

func (a *app) leaveFeed(keepPlaying bool) {
	a.cancelFeedTimers()
	a.feedPlaySeq++
	a.feedPendingPlay = false
	if a.server != nil {
		a.server.setFeedMeta(feedMeta{Active: false})
	}
	a.tellPlayer("smovie.feedMeta", feedMeta{Active: false})
	if !keepPlaying {
		a.tellPlayer("smovie.pause", nil)
	}
}

func (a *app) cancelFeedTimers() {
	if a.feedDebounceTimer != nil {
		a.feedDebounceTimer.Stop()
		a.feedDebounceTimer = nil
	}
	if a.feedPrefetchTimer != nil {
		a.feedPrefetchTimer.Stop()
		a.feedPrefetchTimer = nil
	}
}

func (a *app) loadDiscoverStream(channel string, more bool) {
	st := a.discoverStreamOf(channel)
	if st.loading {
		return
	}
	cursor := ""
	if more {
		if !st.hasMore || st.cursor == "" {
			return
		}
		cursor = st.cursor
	} else {
		st.items = nil
		st.seen = map[string]bool{}
		st.index = 0
		st.cursor = ""
		st.hasMore = true
	}
	st.seq++
	seq := st.seq
	st.loading = true
	st.err = ""
	if a.page == "feed" && a.feedChannel == channel {
		a.syncFeedMeta()
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		p, err := fetchDiscoverFeed(ctx, channel, cursor)
		a.runOnUI(func() {
			if seq != st.seq {
				return
			}
			st.loading = false
			if err != nil {
				st.err = err.Error()
				if a.page == "feed" && a.feedChannel == channel {
					a.syncFeedMeta()
				}
				return
			}
			wasEmpty := len(st.items) == 0
			for _, it := range p.Items {
				if it.ID == "" || st.seen[it.ID] {
					continue
				}
				st.seen[it.ID] = true
				st.items = append(st.items, it)
			}
			st.cursor = p.Cursor
			st.hasMore = p.HasMore && p.Cursor != ""
			if a.page == "feed" && a.feedChannel == channel {
				if wasEmpty && len(st.items) > 0 {
					st.index = 0
					a.scheduleFeedPlay(st.items[0], 0)
				} else {
					a.syncFeedMeta()
				}
			}
		})
	}()
}

// feedStep moves to the previous (-1) or next (+1) drama in the active feed.
func (a *app) feedStep(delta int) {
	if a.page != "feed" || delta == 0 {
		return
	}
	st := a.currentFeedStream()
	if len(st.items) == 0 {
		return
	}
	next := st.index + delta
	if next < 0 {
		a.pendingToast = "已经是第一部推荐剧"
		return
	}
	if next >= len(st.items) {
		if st.hasMore && !st.loading {
			a.loadDiscoverStream(st.channel, true)
			a.pendingToast = "正在加载更多推荐…"
		} else if st.loading {
			a.pendingToast = "正在加载更多推荐…"
		} else {
			a.pendingToast = "已经刷到底啦，点击换一批继续刷"
		}
		return
	}
	st.index = next
	// Top up the next page when 3 items remain.
	if len(st.items)-1-st.index <= 3 && st.hasMore && !st.loading {
		a.loadDiscoverStream(st.channel, true)
	}
	a.scheduleFeedPlay(st.items[st.index], feedDebounceDelay)
}

// feedStepFromPlayer is invoked by the WebView player on Up/Down keys or wheel.
func (a *app) feedStepFromPlayer(delta int) {
	a.runOnUI(func() {
		a.feedStep(delta)
	})
}

// feedActionFromPlayer handles button actions triggered from the paused
// top-right card inside the player WebView.
func (a *app) feedActionFromPlayer(action, value string) {
	a.runOnUI(func() {
		if a.page != "feed" {
			return
		}
		switch action {
		case "open_full":
			if a.playerFull {
				a.setPlayerFull(false)
			}
			a.feedOpenFull()
		case "toggle_list":
			if s, ok := a.currentFeedItem(); ok {
				if a.detail != nil && a.detail.ID == s.ID {
					s = a.detail.Series
				}
				a.toggleMyList(nil, s)
				a.syncFeedMeta()
			}
		case "details":
			if s, ok := a.currentFeedItem(); ok {
				if a.playerFull {
					a.setPlayerFull(false)
				}
				a.tellPlayer("smovie.exitFullScreen", nil)
				a.showDetails(s)
			}
		case "next_ep":
			if a.detail != nil && a.current >= 0 && a.current+1 < len(a.detail.VIDs) {
				a.play(a.current + 1)
				a.syncFeedMeta()
			}
		case "channel":
			if value != "" && value != a.feedChannel {
				a.feedChannel = value
				nextSt := a.currentFeedStream()
				if len(nextSt.items) == 0 {
					a.loadDiscoverStream(value, false)
				} else if s, ok := a.currentFeedItem(); ok {
					a.scheduleFeedPlay(s, 0)
				}
			}
		case "refresh":
			a.loadDiscoverStream(a.feedChannel, false)
		case "retry":
			if s, ok := a.currentFeedItem(); ok {
				a.scheduleFeedPlayForce(s, 0, true)
			} else {
				a.loadDiscoverStream(a.feedChannel, false)
			}
		}
	})
}

// scheduleFeedPlay switches the visible drama immediately and starts
// resolving/playing after delay so rapid Up/Down scrolling never floods
// upstream playback endpoints.
func (a *app) scheduleFeedPlay(s hongguo.Series, delay time.Duration) {
	a.scheduleFeedPlayForce(s, delay, false)
}

func (a *app) scheduleFeedPlayForce(s hongguo.Series, delay time.Duration, force bool) {
	a.cancelFeedTimers()
	a.feedPlaySeq++
	seq := a.feedPlaySeq

	sameSeries := a.series != nil && a.series.ID == s.ID && a.detail != nil && a.current >= 0 && a.current < len(a.detail.VIDs)
	if sameSeries && !force {
		key := a.mediaKey(a.detail.VIDs[a.current])
		jobHealthy := a.job != nil && (!a.job.Finished() || (a.job.err == nil && a.lib.cached(key)))
		if jobHealthy {
			a.feedPendingPlay = false
			info := a.episode(a.current, a.resumeAt(a.current))
			if a.server != nil {
				a.server.setCurrent(info)
			}
			a.syncFeedMeta()
			a.tellPlayer("smovie.load", info)
			return
		}
		// Previous load failed or its cache disappeared: invalidate and re-play cleanly.
		a.lib.invalidate(key)
		a.feedPendingPlay = false
		a.detailErr = ""
		a.play(a.current)
		a.scheduleFeedPrefetchNext(seq)
		return
	}
	if sameSeries && force {
		a.lib.invalidate(a.mediaKey(a.detail.VIDs[a.current]))
		a.feedPendingPlay = false
		a.detailErr = ""
		a.play(a.current)
		a.scheduleFeedPrefetchNext(seq)
		return
	}

	a.series = &s
	a.detail, a.detailErr = nil, ""
	a.current, a.job = -1, nil
	a.tellPlayer("smovie.pause", nil)

	startNow := func() {
		if a.page != "feed" || seq != a.feedPlaySeq {
			return
		}
		a.feedPendingPlay = false
		a.syncFeedMeta()
		a.detailSeq++
		dseq := a.detailSeq
		a.episodes(s, func(d *hongguo.Detail, err error) {
			if a.page != "feed" || seq != a.feedPlaySeq || dseq != a.detailSeq {
				return
			}
			if err != nil {
				a.detailErr = err.Error()
				a.syncFeedMeta()
				return
			}
			if d == nil || len(d.VIDs) == 0 {
				a.detailErr = "该剧暂无可播放分集"
				a.syncFeedMeta()
				return
			}
			a.detail = d
			startEp, _ := a.lastFeedEpisode(s.ID)
			if startEp >= len(d.VIDs) {
				startEp = 0
			}
			a.play(startEp)
			a.syncFeedMeta()
			a.scheduleFeedPrefetchNext(seq)
		})
	}

	if delay <= 0 {
		startNow()
		return
	}
	a.feedPendingPlay = true
	a.syncFeedMeta()
	a.feedDebounceTimer = time.AfterFunc(delay, func() {
		a.runOnUI(startNow)
	})
}

// scheduleFeedPrefetchNext silently warms the next drama's episode 1 once the
// user stays on the current drama for feedPrefetchDelay.
func (a *app) scheduleFeedPrefetchNext(seq int) {
	if a.feedPrefetchTimer != nil {
		a.feedPrefetchTimer.Stop()
	}
	a.feedPrefetchTimer = time.AfterFunc(feedPrefetchDelay, func() {
		a.runOnUI(func() {
			if a.page != "feed" || seq != a.feedPlaySeq {
				return
			}
			st := a.currentFeedStream()
			nextIdx := st.index + 1
			if nextIdx < 0 || nextIdx >= len(st.items) {
				return
			}
			nextSeries := st.items[nextIdx]
			a.episodes(nextSeries, func(d *hongguo.Detail, err error) {
				if a.page != "feed" || seq != a.feedPlaySeq || err != nil || d == nil || len(d.VIDs) == 0 {
					return
				}
				epIdx, _ := a.lastFeedEpisode(nextSeries.ID)
				if epIdx >= len(d.VIDs) {
					epIdx = 0
				}
				vid := d.VIDs[epIdx]
				key := a.mediaKey(vid)
				j := a.lib.ensure(key)
				go func() {
					<-j.done
					a.runOnUI(func() {
						if a.page != "feed" || seq != a.feedPlaySeq || j.err != nil {
							return
						}
						a.tellPlayer("smovie.preroll", episodeInfo{
							VID:      vid,
							Key:      key,
							SeriesID: d.ID,
							Ep:       epIdx + 1,
							Total:    len(d.VIDs),
							Title:    d.Title,
							Poster:   d.Cover,
							HoldLock: a.holdLock,
							AutoNext: a.autoNext,
						})
					})
				}()
			})
		})
	})
}

// feedOpenFull transitions smoothly from the feed into the full watch page for
// the current drama without interrupting playback.
func (a *app) feedOpenFull() {
	s, ok := a.currentFeedItem()
	if !ok {
		return
	}
	a.leaveFeed(true)
	a.backTo = "feed"
	if a.series != nil && a.series.ID == s.ID && a.detail != nil && a.current >= 0 {
		a.page = "watch"
		// Promote to normal watch history now that the user explicitly chose to follow the full drama.
		a.history = recordWatch(a.history, a.detail.Series, a.current, len(a.detail.VIDs))
		saveHistory(append([]watched(nil), a.history...))
		if a.player != nil {
			a.player.Focus()
		}
		return
	}
	a.open(s)
}

func (a *app) feedHandleScroll(ev ui.InputEvent) bool {
	if ev.Kind != ui.InputScroll || a.detailsOpen {
		return false
	}
	if abs32(ev.DY) < 12 || time.Since(a.feedWheelAt) < feedWheelCooldown {
		return true
	}
	a.feedWheelAt = time.Now()
	if ev.DY > 0 {
		a.feedStep(1)
	} else {
		a.feedStep(-1)
	}
	return true
}

func (a *app) feedShortcuts(c *ui.Context) {
	if a.detailsOpen {
		return
	}
	switch {
	case c.Shortcut(0, ui.KeyUp), c.Shortcut(0, ui.KeyW), c.Shortcut(0, ui.KeyK):
		a.feedStep(-1)
		return
	case c.Shortcut(0, ui.KeyDown), c.Shortcut(0, ui.KeyS), c.Shortcut(0, ui.KeyJ):
		a.feedStep(1)
		return
	case c.Shortcut(0, ui.KeyEnter):
		a.feedOpenFull()
		return
	}
	for _, k := range playerKeys {
		if k.key == ui.KeyUp || k.key == ui.KeyDown {
			continue
		}
		if c.Shortcut(k.mods, k.key) {
			a.tellPlayer("smovie.key", k.name)
			if a.player != nil {
				a.player.Focus()
			}
		}
	}
}

// feedPage fills the entire area below the navigation bar with the player so
// both landscape and portrait dramas use maximum screen real estate. Drama
// metadata is shown exclusively in the top-right glass card inside the player
// when playback is paused.
func (a *app) feedPage(c *ui.Context) {
	a.feedShortcuts(c)
	st := a.currentFeedStream()
	if len(st.items) == 0 && !st.loading && st.err == "" {
		a.loadDiscoverStream(st.channel, false)
	}

	ui.Box(c.Key("feed-stage")).Fill().Padding(navHeight, 0, 0, 0).Background(rgba(0, 0, 0, 255)).HandleInput(a.feedHandleScroll).Children(func() {
		if a.player != nil {
			ui.WebView(c, a.player).Fill().Background(rgba(0, 0, 0, 255))
			return
		}
		// Headless fallback for UI tests where no WebView is created.
		cur, hasItem := a.currentFeedItem()
		if !hasItem {
			ui.Column(c).Fill().Center().Gap(10).Children(func() {
				if st.err != "" {
					ui.Text(c, st.err).FontSize(14).TextColor(colorMuted)
				} else {
					ui.Spinner(c).FontSize(24)
					ui.Text(c, "正在为你准备推荐短剧…").FontSize(13).TextColor(colorMuted)
				}
			})
			return
		}
		ui.Box(c).Fill().Children(func() {
			ui.Column(c).Absolute().Top(16).Right(16).Padding(16).Radius(14).Gap(6).Background(rgba(20, 20, 24, 210)).Children(func() {
				ui.Textf(c, "%d / %d", st.index+1, len(st.items)).FontSize(12).TextColor(colorFaint)
				ui.Text(c, cur.Title).FontSize(18).FontWeight(800)
			})
		})
	})
}

// fullFeedPlayer fills the entire window in host fullscreen for immersive
// full-screen feed swiping.
func (a *app) fullFeedPlayer(c *ui.Context) {
	if c.Shortcut(0, ui.KeyEscape) || c.Shortcut(0, ui.KeyF) {
		a.setPlayerFull(false)
		return
	}
	a.feedShortcuts(c)
	ui.Box(c.Key("full-feed")).Fill().Background(rgba(0, 0, 0, 255)).HandleInput(a.feedHandleScroll).Children(func() {
		if a.player != nil {
			ui.WebView(c, a.player).Fill().Background(rgba(0, 0, 0, 255))
		}
	})
}
