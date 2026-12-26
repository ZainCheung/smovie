package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

// reservation is an unreleased drama monitored locally by the app, giving an
// official-style reservation experience without signing into an account.
type reservation struct {
	Series      hongguo.Series `json:"series"`
	PublishAt   time.Time      `json:"publishAt,omitempty"`
	ReleaseNote string         `json:"releaseNote,omitempty"`
	ReserveHeat string         `json:"reserveHeat,omitempty"`
	Added       time.Time      `json:"added"`
	Released    bool           `json:"released,omitempty"`
	ReleasedAt  time.Time      `json:"releasedAt,omitempty"`
	Notified    bool           `json:"notified,omitempty"`
	Seen        bool           `json:"seen,omitempty"`
	LastChecked time.Time      `json:"lastChecked,omitempty"`
}

// toastNotice queues an in-app toast with an optional action button to display
// on the next UI frame.
type toastNotice struct {
	text   string
	action string
	onTap  func()
}

// Replaceable hooks for tests.
var (
	checkSeriesRelease      = hongguo.CheckSeriesRelease
	probeReservation        = hongguo.ProbeReservation
	fetchNewReleases        = hongguo.NewReleases
	fetchSubscribeRank      = hongguo.SubscribeRank
	fetchDiscoverFeed       = hongguo.Discover
	sendDesktopNotification = defaultSendDesktopNotification
	reservationClock        = time.Now
)

const (
	reserveCheckNormal   = 15 * time.Minute
	reserveCheckImminent = 3 * time.Minute
	reserveImminentLead  = 30 * time.Minute
	reserveImminentTrail = 6 * time.Hour
	reserveNotifyPrefix  = "reserve:"
)

func defaultSendDesktopNotification(id, title, body string) {
	if !mygo.NotificationsSupported() {
		return
	}
	go func() {
		n := mygo.NewNotification(mygo.NotificationOptions{
			ID:    id,
			Title: title,
			Body:  body,
			Group: "smovie-reservations",
		})
		_ = n.Show()
	}()
}

func reservationsPath() string { return filepath.Join(configDir(), "reservations.json") }

func loadReservations() []reservation {
	data, err := os.ReadFile(reservationsPath())
	if err != nil {
		return nil
	}
	var list []reservation
	_ = json.Unmarshal(data, &list)
	return list
}

var (
	reserveMu  sync.Mutex
	reserveGen int
	reserveWG  sync.WaitGroup
)

func saveReservations(list []reservation) {
	p := reservationsPath()
	reserveMu.Lock()
	reserveGen++
	gen := reserveGen
	reserveMu.Unlock()
	reserveWG.Add(1)
	go func() {
		defer reserveWG.Done()
		data, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			return
		}
		reserveMu.Lock()
		defer reserveMu.Unlock()
		if gen != reserveGen {
			return
		}
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if os.WriteFile(p+".tmp", data, 0o644) == nil {
			_ = os.Rename(p+".tmp", p)
		}
	}()
}

func (a *app) saveReservations() {
	saveReservations(append([]reservation(nil), a.reservations...))
}

func (a *app) reservationIndex(id string) int {
	for i, r := range a.reservations {
		if r.Series.ID == id {
			return i
		}
	}
	return -1
}

func (a *app) isReserved(id string) bool {
	return a.reservationIndex(id) >= 0
}

func (a *app) reservationOf(id string) (reservation, bool) {
	if i := a.reservationIndex(id); i >= 0 {
		return a.reservations[i], true
	}
	return reservation{}, false
}

// unseenReleasedCount reports how many reserved dramas have launched and have
// not yet been opened or acknowledged by the user.
func (a *app) unseenReleasedCount() int {
	n := 0
	for _, r := range a.reservations {
		if r.Released && !r.Seen {
			n++
		}
	}
	return n
}

// toggleReserve adds or removes a local reservation for an unreleased drama.
func (a *app) toggleReserve(c *ui.Context, s hongguo.Series, publishAt time.Time, note, heat string) {
	if i := a.reservationIndex(s.ID); i >= 0 {
		a.reservations = append(a.reservations[:i:i], a.reservations[i+1:]...)
		a.saveReservations()
		if c != nil {
			c.Toast("已取消预约《" + s.Title + "》")
		}
		return
	}
	if heat == "" {
		heat = s.Heat
	}
	r := reservation{
		Series:      s,
		PublishAt:   publishAt,
		ReleaseNote: strings.TrimSpace(note),
		ReserveHeat: strings.TrimSpace(heat),
		Added:       reservationClock(),
	}
	a.reservations = append([]reservation{r}, a.reservations...)
	a.saveReservations()
	if c != nil {
		c.Toast("已预约《" + s.Title + "》，上线后将自动提醒")
	}
	if r.PublishAt.IsZero() {
		a.enrichReservationAsync(s.ID, s.Title)
	}
}

// enrichReservationAsync opportunistically queries Hongguo's search payload for
// a newly reserved drama that lacked an exact schedule_publish_time (e.g.
// reserved from the Seasons panel or Subscribe Rank).
func (a *app) enrichReservationAsync(seriesID, title string) {
	probeFn := probeReservation
	if probeFn == nil || strings.TrimSpace(title) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		p, err := probeFn(ctx, seriesID, title)
		if err != nil || p == nil {
			return
		}
		checkedAt := reservationClock()
		a.runOnUI(func() {
			idx := a.reservationIndex(seriesID)
			if idx < 0 || a.reservations[idx].Released {
				return
			}
			changed := false
			if p.Released && p.Detail != nil && len(p.Detail.VIDs) > 0 {
				a.reservations[idx].LastChecked = checkedAt
				a.applyReservationRelease(idx, p.Detail, checkedAt, false, true)
				changed = true
			} else if a.applyReservationProbeMeta(idx, p) {
				changed = true
			}
			if changed {
				a.saveReservations()
			}
		})
	}()
}

func (a *app) removeReservation(c *ui.Context, id string) {
	i := a.reservationIndex(id)
	if i < 0 {
		return
	}
	title := a.reservations[i].Series.Title
	a.reservations = append(a.reservations[:i:i], a.reservations[i+1:]...)
	a.saveReservations()
	if c != nil {
		c.Toast("已取消预约《" + title + "》")
	}
}

// openReserved opens a released reservation for playback and clears its unread badge.
func (a *app) openReserved(id string) {
	i := a.reservationIndex(id)
	if i < 0 {
		return
	}
	r := a.reservations[i]
	if !r.Released {
		a.showUpcomingDetails(r.Series, r.PublishAt, r.ReleaseNote, r.ReserveHeat)
		return
	}
	if !r.Seen {
		a.reservations[i].Seen = true
		a.saveReservations()
	}
	a.open(r.Series)
}

// handleNotificationClick routes desktop notification clicks to the app.
func (a *app) handleNotificationClick(id string) {
	sid, ok := strings.CutPrefix(id, reserveNotifyPrefix)
	if !ok || sid == "" {
		return
	}
	a.runOnUI(func() {
		if a.win != nil {
			a.win.Show()
			a.win.Focus()
		}
		if i := a.reservationIndex(sid); i >= 0 {
			a.reservations[i].Seen = true
			a.saveReservations()
			a.open(a.reservations[i].Series)
		}
	})
}

func (a *app) runOnUI(fn func()) {
	if a.win != nil {
		a.win.Update(fn)
	} else {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		fn()
	}
}

func (r reservation) shouldCheck(now time.Time) bool {
	if r.Released {
		return false
	}
	if r.LastChecked.IsZero() {
		return true
	}
	if !r.PublishAt.IsZero() && !now.Before(r.PublishAt) && r.LastChecked.Before(r.PublishAt) {
		return true
	}
	interval := reserveCheckNormal
	if !r.PublishAt.IsZero() {
		if !now.Before(r.PublishAt.Add(-reserveImminentLead)) && !now.After(r.PublishAt.Add(reserveImminentTrail)) {
			interval = reserveCheckImminent
		}
	}
	return now.Sub(r.LastChecked) >= interval
}

// startReservationMonitor starts the background release monitor loop.
func (a *app) startReservationMonitor() {
	if a.reserveMonitorStarted {
		return
	}
	a.reserveMonitorStarted = true
	go func() {
		timer := time.NewTimer(6 * time.Second)
		defer timer.Stop()
		<-timer.C
		a.runOnUI(func() { a.checkReservationsMode(false, true) })

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			a.runOnUI(func() { a.checkReservationsMode(false, false) })
		}
	}()
}

// checkReservations inspects pending local reservations for release. When
// manual is true, all waiting reservations are checked immediately regardless
// of per-item cooldown.
func (a *app) checkReservations(manual bool) {
	a.checkReservationsMode(manual, false)
}

func (a *app) checkReservationsMode(manual, enrichUndated bool) {
	if a.reserveChecking {
		return
	}
	now := reservationClock()
	var targets []reservation
	for _, r := range a.reservations {
		if r.Released {
			continue
		}
		if manual || r.shouldCheck(now) || (enrichUndated && r.PublishAt.IsZero()) {
			targets = append(targets, r)
		}
	}
	if len(targets) == 0 {
		if manual {
			a.pendingToast = "暂无待上线的预约剧集"
		}
		return
	}
	a.reserveChecking = true
	checkFn := checkSeriesRelease
	probeFn := probeReservation
	go func() {
		type outcome struct {
			id       string
			detail   *hongguo.Detail
			probe    *hongguo.ReservationProbe
			released bool
			err      error
		}
		results := make([]outcome, len(targets))
		sem := make(chan struct{}, 2)
		var wg sync.WaitGroup
		for idx, item := range targets {
			wg.Add(1)
			go func(i int, r reservation) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				d, ok, err := checkFn(ctx, r.Series.ID)
				var probe *hongguo.ReservationProbe
				needProbe := !ok && ctx.Err() == nil && probeFn != nil &&
					(err != nil || r.PublishAt.IsZero() || !now.Before(r.PublishAt))
				if needProbe {
					if p, pErr := probeFn(ctx, r.Series.ID, r.Series.Title); pErr == nil && p != nil {
						probe = p
						if p.Released && p.Detail != nil && len(p.Detail.VIDs) > 0 {
							d, ok, err = p.Detail, true, nil
						} else if err != nil && (!p.PublishAt.IsZero() || p.ReleaseNote != "") {
							err = nil
						}
					}
				}
				results[i] = outcome{id: r.Series.ID, detail: d, probe: probe, released: ok, err: err}
			}(idx, item)
		}
		wg.Wait()

		checkedAt := reservationClock()
		a.runOnUI(func() {
			a.reserveChecking = false
			changed := false
			scheduleUpdated := 0
			var newlyReleased []reservation
			for _, res := range results {
				idx := a.reservationIndex(res.id)
				if idx < 0 {
					continue
				}
				if res.err == nil {
					a.reservations[idx].LastChecked = checkedAt
					changed = true
				}
				if res.released && !a.reservations[idx].Released {
					released := a.applyReservationRelease(idx, res.detail, checkedAt, false, true)
					newlyReleased = append(newlyReleased, released)
					changed = true
					continue
				}
				if res.probe != nil && !a.reservations[idx].Released {
					if a.applyReservationProbeMeta(idx, res.probe) {
						scheduleUpdated++
						changed = true
					}
				}
			}
			if changed {
				a.saveReservations()
			}
			if len(newlyReleased) == 1 {
				r := newlyReleased[0]
				id := r.Series.ID
				a.pendingNotice = &toastNotice{
					text:   fmt.Sprintf("预约的《%s》已上线！", r.Series.Title),
					action: "立即观看",
					onTap:  func() { a.openReserved(id) },
				}
			} else if len(newlyReleased) > 1 {
				a.pendingNotice = &toastNotice{
					text:   fmt.Sprintf("有 %d 部预约剧集已上线！", len(newlyReleased)),
					action: "去查看",
					onTap:  func() { a.go_("mylist"); a.scroll("mylist").Y = 0 },
				}
			} else if manual {
				if scheduleUpdated > 0 {
					a.pendingToast = fmt.Sprintf("已更新 %d 部预约剧集的上线时间，暂未有新剧上线", scheduleUpdated)
				} else {
					a.pendingToast = "已检查全部预约剧集，暂未有新剧上线"
				}
			}
		})
	}()
}

// applyReservationRelease flips a reservation at idx to released, migrating its
// series ID when Hongguo retired the placeholder ID and published episodes under
// a new live ID. Must be called on the UI thread.
func (a *app) applyReservationRelease(idx int, detail *hongguo.Detail, at time.Time, seen, notify bool) reservation {
	oldID := a.reservations[idx].Series.ID
	if detail != nil && detail.ID != "" && detail.ID != oldID {
		// Drop any duplicate entry already tracking the new live ID.
		for j := len(a.reservations) - 1; j >= 0; j-- {
			if j != idx && a.reservations[j].Series.ID == detail.ID {
				a.reservations = append(a.reservations[:j:j], a.reservations[j+1:]...)
				if j < idx {
					idx--
				}
			}
		}
		a.reservations[idx].Series.ID = detail.ID
	}
	r := &a.reservations[idx]
	r.Released = true
	r.ReleasedAt = at
	r.Seen = seen
	if detail != nil {
		if detail.Title != "" {
			r.Series.Title = detail.Title
		}
		if detail.Cover != "" {
			r.Series.Cover = detail.Cover
		}
		if detail.Intro != "" {
			r.Series.Intro = detail.Intro
		}
		if detail.EpisodeCount > 0 {
			r.Series.EpisodeCount = detail.EpisodeCount
		}
		if detail.EpisodeLabel != "" {
			r.Series.EpisodeLabel = detail.EpisodeLabel
		}
		a.episodeCache[r.Series.ID] = detail
		if a.detailsOpen && (a.detailsOf.ID == oldID || a.detailsOf.ID == r.Series.ID) {
			a.details = detail
			a.detailsOf = r.Series
			a.detailsUpcoming = false
			a.detailsErr = ""
		}
	}
	if notify && !r.Notified {
		r.Notified = true
		sendDesktopNotification(
			reserveNotifyPrefix+r.Series.ID,
			"预约的剧集已上线",
			fmt.Sprintf("《%s》现已开播，点击立即观看", r.Series.Title),
		)
	}
	res := *r
	if detail != nil && detail.AlbumID != "" {
		a.refreshAlbumSeasons(detail.AlbumID, detail.Series)
	}
	return res
}

// applyReservationProbeMeta merges discovered schedule metadata into a waiting
// reservation and refreshes an open details dialog if it shows the same drama.
func (a *app) applyReservationProbeMeta(idx int, p *hongguo.ReservationProbe) bool {
	if p == nil || idx < 0 || idx >= len(a.reservations) {
		return false
	}
	r := &a.reservations[idx]
	changed := false
	if !p.PublishAt.IsZero() && !p.PublishAt.Equal(r.PublishAt) {
		r.PublishAt = p.PublishAt
		changed = true
	}
	if note := strings.TrimSpace(p.ReleaseNote); note != "" && note != r.ReleaseNote {
		r.ReleaseNote = note
		changed = true
	}
	if heat := strings.TrimSpace(p.ReserveHeat); heat != "" && heat != r.ReserveHeat {
		r.ReserveHeat = heat
		changed = true
	}
	if intro := strings.TrimSpace(p.Intro); intro != "" && r.Series.Intro == "" {
		r.Series.Intro = intro
		changed = true
	}
	if changed && a.detailsOpen && a.detailsOf.ID == r.Series.ID {
		if !r.PublishAt.IsZero() {
			a.detailsPublishAt = r.PublishAt
		}
		if r.ReleaseNote != "" {
			a.detailsReleaseNote = r.ReleaseNote
		}
		if r.ReserveHeat != "" {
			a.detailsReserveHeat = r.ReserveHeat
		}
		if r.Series.Intro != "" && a.detailsOf.Intro == "" {
			a.detailsOf.Intro = r.Series.Intro
		}
	}
	return changed
}

// syncReservationsFromCalendar opportunistically updates waiting reservations
// whenever the user browses the release calendar and sees an item flip online.
func (a *app) syncReservationsFromCalendar(items []hongguo.NewReleaseItem) {
	if len(a.reservations) == 0 || len(items) == 0 {
		return
	}
	now := reservationClock()
	changed := false
	for _, it := range items {
		idx := a.reservationIndex(it.ID)
		if idx < 0 && it.Online {
			// Hongguo may publish the live episodes under a new series ID; fall
			// back to exact folded-title matching for waiting reservations.
			for i, cand := range a.reservations {
				if !cand.Released && hongguo.IsSeriesTitleMatch(it.Title, cand.Series.Title) {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			continue
		}
		r := &a.reservations[idx]
		if !it.PublishAt.IsZero() && !it.PublishAt.Equal(r.PublishAt) && !it.Online {
			r.PublishAt = it.PublishAt
			changed = true
		}
		if it.Note != "" && it.Note != r.ReleaseNote && !it.Online {
			r.ReleaseNote = it.Note
			changed = true
		}
		if it.ReserveHeat != "" && !it.Online && it.ReserveHeat != r.ReserveHeat {
			r.ReserveHeat = it.ReserveHeat
			changed = true
		}
		if it.Intro != "" && r.Series.Intro == "" {
			r.Series.Intro = it.Intro
			changed = true
		}
		if it.Online && !r.Released {
			oldID := r.Series.ID
			if it.ID != "" && it.ID != oldID {
				for j := len(a.reservations) - 1; j >= 0; j-- {
					if j != idx && a.reservations[j].Series.ID == it.ID {
						a.reservations = append(a.reservations[:j:j], a.reservations[j+1:]...)
						if j < idx {
							idx--
						}
					}
				}
				r = &a.reservations[idx]
				r.Series.ID = it.ID
			}
			r.Released = true
			r.ReleasedAt = now
			r.Seen = false
			if it.EpisodeCount > 0 {
				r.Series.EpisodeCount = it.EpisodeCount
				r.Series.EpisodeLabel = it.EpisodeLabel
			}
			if !r.Notified {
				r.Notified = true
				sendDesktopNotification(
					reserveNotifyPrefix+r.Series.ID,
					"预约的剧集已上线",
					fmt.Sprintf("《%s》现已开播，点击立即观看", r.Series.Title),
				)
			}
			changed = true
		}
	}
	if changed {
		a.saveReservations()
	}
}

// syncReservationsFromSubscribeRank opportunistically fills release notes and
// reservation heat for local reservations seen on official reservation charts.
func (a *app) syncReservationsFromSubscribeRank(items []hongguo.SubscribeRankItem) {
	if len(a.reservations) == 0 || len(items) == 0 {
		return
	}
	changed := false
	for _, it := range items {
		idx := a.reservationIndex(it.ID)
		if idx < 0 || a.reservations[idx].Released {
			continue
		}
		r := &a.reservations[idx]
		if it.ReleaseNote != "" && it.ReleaseNote != r.ReleaseNote {
			r.ReleaseNote = it.ReleaseNote
			changed = true
		}
		heat := it.ReserveHeat
		if heat == "" {
			heat = it.Expect
		}
		if heat != "" && r.ReserveHeat == "" {
			r.ReserveHeat = heat
			changed = true
		}
		if it.Intro != "" && r.Series.Intro == "" {
			r.Series.Intro = it.Intro
			changed = true
		}
	}
	if changed {
		a.saveReservations()
	}
}

// syncReservationsFromSeasons opportunistically fills release notes/heat from
// loaded multi-season panels and flips a reservation if its season is now live.
func (a *app) syncReservationsFromSeasons(seasons []hongguo.Season) {
	if len(a.reservations) == 0 || len(seasons) == 0 {
		return
	}
	now := reservationClock()
	changed := false
	for _, se := range seasons {
		live := !isSeasonUpcoming(se) && isPlayableSeries(se.Series)
		idx := a.reservationIndex(se.ID)
		if idx < 0 && live {
			for i, cand := range a.reservations {
				if !cand.Released && hongguo.IsSeriesTitleMatch(se.Title, cand.Series.Title) {
					idx = i
					break
				}
			}
		}
		if idx < 0 || a.reservations[idx].Released {
			continue
		}
		r := &a.reservations[idx]
		if live {
			oldID := r.Series.ID
			if se.ID != "" && se.ID != oldID {
				for j := len(a.reservations) - 1; j >= 0; j-- {
					if j != idx && a.reservations[j].Series.ID == se.ID {
						a.reservations = append(a.reservations[:j:j], a.reservations[j+1:]...)
						if j < idx {
							idx--
						}
					}
				}
				r = &a.reservations[idx]
				r.Series.ID = se.ID
			}
			r.Released = true
			r.ReleasedAt = now
			r.Seen = false
			if se.Title != "" {
				r.Series.Title = se.Title
			}
			if se.Cover != "" {
				r.Series.Cover = se.Cover
			}
			if se.Intro != "" {
				r.Series.Intro = se.Intro
			}
			if se.EpisodeCount > 0 {
				r.Series.EpisodeCount = se.EpisodeCount
			}
			if se.EpisodeLabel != "" {
				r.Series.EpisodeLabel = se.EpisodeLabel
			}
			if !r.Notified {
				r.Notified = true
				sendDesktopNotification(
					reserveNotifyPrefix+r.Series.ID,
					"预约的剧集已上线",
					fmt.Sprintf("《%s》现已开播，点击立即观看", r.Series.Title),
				)
			}
			changed = true
			continue
		}
		if se.ReleaseNote != "" && se.ReleaseNote != r.ReleaseNote {
			r.ReleaseNote = se.ReleaseNote
			changed = true
		}
		if se.ReserveHeat != "" && se.ReserveHeat != r.ReserveHeat {
			r.ReserveHeat = se.ReserveHeat
			changed = true
		}
		if se.Intro != "" && r.Series.Intro == "" {
			r.Series.Intro = se.Intro
			changed = true
		}
	}
	if changed {
		a.saveReservations()
	}
}

// formatReleaseTime formats PublishAt in local timezone, falling back to note.
func formatReleaseTime(publishAt time.Time, note string) string {
	if !publishAt.IsZero() {
		loc := publishAt.Local()
		now := reservationClock().Local()
		y1, m1, d1 := now.Date()
		y2, m2, d2 := loc.Date()
		dayDiff := int(time.Date(y2, m2, d2, 0, 0, 0, 0, now.Location()).Sub(time.Date(y1, m1, d1, 0, 0, 0, 0, now.Location())).Hours() / 24)
		hasClock := loc.Hour() != 0 || loc.Minute() != 0
		hm := loc.Format("15:04")
		switch dayDiff {
		case 0:
			if hasClock {
				return "今天 " + hm + " 上线"
			}
			return "今天上线"
		case 1:
			if hasClock {
				return "明天 " + hm + " 上线"
			}
			return "明天上线"
		case 2:
			if hasClock {
				return "后天 " + hm + " 上线"
			}
			return "后天上线"
		default:
			if hasClock {
				return fmt.Sprintf("%d月%d日 %s 上线", int(m2), d2, hm)
			}
			return fmt.Sprintf("%d月%d日上线", int(m2), d2)
		}
	}
	if note = strings.TrimSpace(note); note != "" {
		return note
	}
	return "待定上线"
}

// formatCountdown returns a short human countdown until publishAt.
func formatCountdown(publishAt, now time.Time) string {
	if publishAt.IsZero() {
		return ""
	}
	diff := publishAt.Sub(now)
	switch {
	case diff <= 0:
		return "即将上线 · 正在监测"
	case diff < time.Hour:
		mins := max(1, int(diff.Minutes()+0.5))
		return fmt.Sprintf("约 %d 分钟后上线", mins)
	case diff < 24*time.Hour:
		hrs := int(diff.Hours())
		mins := int(diff.Minutes()) % 60
		if mins > 0 && hrs < 6 {
			return fmt.Sprintf("约 %d 小时 %d 分后上线", hrs, mins)
		}
		return fmt.Sprintf("约 %d 小时后上线", max(1, hrs))
	default:
		days := int(diff.Hours()/24 + 0.5)
		return fmt.Sprintf("距上线约 %d 天", max(1, days))
	}
}

var releaseNoteDatePattern = regexp.MustCompile(`(?:(\d{4})年)?(\d{1,2})月(\d{1,2})日`)

// effectiveReleaseTime returns the best known launch time for sorting and
// calendar placement: PublishAt first, then parsed date from ReleaseNote, then
// ReleasedAt for already-released items.
func (r reservation) effectiveReleaseTime() (time.Time, bool) {
	if !r.PublishAt.IsZero() {
		return r.PublishAt.Local(), true
	}
	if m := releaseNoteDatePattern.FindStringSubmatch(r.ReleaseNote); len(m) == 4 {
		ref := r.Added
		if ref.IsZero() {
			ref = reservationClock()
		}
		ref = ref.Local()
		year := ref.Year()
		if m[1] != "" {
			if y, err := strconv.Atoi(m[1]); err == nil && y >= 2020 {
				year = y
			}
		}
		month, err1 := strconv.Atoi(m[2])
		day, err2 := strconv.Atoi(m[3])
		if err1 == nil && err2 == nil && month >= 1 && month <= 12 && day >= 1 && day <= 31 {
			t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.Local)
			// Handle year rollover (e.g. reserved in Dec for Jan release).
			if m[1] == "" && t.AddDate(0, 0, 30).Before(ref) {
				t = t.AddDate(1, 0, 0)
			}
			return t, true
		}
	}
	if r.Released && !r.ReleasedAt.IsZero() {
		return r.ReleasedAt.Local(), true
	}
	return time.Time{}, false
}

// orderReservationsByRelease sorts reservations chronologically by release time
// (earliest first). Items without a known release date appear after dated ones.
func orderReservationsByRelease(list []reservation) []reservation {
	out := append([]reservation(nil), list...)
	sort.SliceStable(out, func(i, j int) bool {
		ti, oki := out[i].effectiveReleaseTime()
		tj, okj := out[j].effectiveReleaseTime()
		if oki != okj {
			return oki
		}
		if oki && okj && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if out[i].Released != out[j].Released {
			return out[i].Released
		}
		if !out[i].Added.Equal(out[j].Added) {
			return out[i].Added.Before(out[j].Added)
		}
		return out[i].Series.ID < out[j].Series.ID
	})
	return out
}

// formatCalendarDay formats YYYYMMDD into a concise chip label like "明天 12/19".
func formatCalendarDay(ymd string) string {
	t, err := time.ParseInLocation("20060102", ymd, time.Local)
	if err != nil {
		return ymd
	}
	now := reservationClock().Local()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
	diff := int(day.Sub(today).Hours() / 24)
	md := fmt.Sprintf("%d/%d", int(t.Month()), t.Day())
	switch diff {
	case -1:
		return "昨天 " + md
	case 0:
		return "今天 " + md
	case 1:
		return "明天 " + md
	case 2:
		return "后天 " + md
	default:
		weekdays := []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
		return md + " " + weekdays[t.Weekday()]
	}
}
