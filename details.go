package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

// showDetails opens the details dialog of a series over the page, as
// streaming services do for More Info, rather than leave the page.
func (a *app) showDetails(s hongguo.Series) {
	var pubAt time.Time
	var note, heat string
	upcoming := false
	if r, ok := a.reservationOf(s.ID); ok && !r.Released {
		upcoming = true
		pubAt, note, heat = r.PublishAt, r.ReleaseNote, r.ReserveHeat
	}
	a.openDetails(s, upcoming, pubAt, note, heat)
}

// showUpcomingDetails opens the details dialog in reservation mode for an
// upcoming drama while still probing episodes in case it has just launched.
func (a *app) showUpcomingDetails(s hongguo.Series, publishAt time.Time, note, heat string) {
	if r, ok := a.reservationOf(s.ID); ok {
		if publishAt.IsZero() {
			publishAt = r.PublishAt
		}
		if note == "" {
			note = r.ReleaseNote
		}
		if heat == "" {
			heat = r.ReserveHeat
		}
	}
	a.openDetails(s, true, publishAt, note, heat)
}

func (a *app) openDetails(s hongguo.Series, upcoming bool, publishAt time.Time, note, heat string) {
	a.detailsOpen = true
	a.detailsOf = s
	a.details, a.detailsErr = nil, ""
	a.detailsUpcoming = upcoming
	a.detailsPublishAt = publishAt
	a.detailsReleaseNote = strings.TrimSpace(note)
	a.detailsReserveHeat = strings.TrimSpace(heat)
	ep, _ := a.lastEpisode(s.ID)
	a.detailsRange = ep / epBlock
	a.scroll("details").Y = 0
	a.detailsSeq++
	seq := a.detailsSeq
	a.episodes(s, func(d *hongguo.Detail, err error) {
		if seq != a.detailsSeq {
			return
		}
		if err != nil {
			if errors.Is(err, hongguo.ErrNotReleased) {
				a.detailsUpcoming = true
				a.detailsErr = ""
				if a.detailsPublishAt.IsZero() {
					a.probeDetailsUpcoming(seq, s)
				}
				return
			}
			if a.detailsUpcoming {
				a.probeDetailsUpcoming(seq, s)
				return
			}
			a.detailsErr = err.Error()
			return
		}
		a.details = d
		a.detailsUpcoming = false
		// If this drama was reserved locally, flip it to released immediately.
		if idx := a.reservationIndex(s.ID); idx >= 0 && !a.reservations[idx].Released {
			a.applyReservationRelease(idx, d, reservationClock(), true, false)
			a.saveReservations()
		}
	})
}

// probeDetailsUpcoming checks whether an upcoming drama opened in the details
// dialog has launched under a replacement series ID or has schedule metadata
// available in search results.
func (a *app) probeDetailsUpcoming(seq int, s hongguo.Series) {
	probeFn := probeReservation
	if probeFn == nil || strings.TrimSpace(s.Title) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		p, err := probeFn(ctx, s.ID, s.Title)
		if err != nil || p == nil {
			return
		}
		now := reservationClock()
		a.runOnUI(func() {
			if seq != a.detailsSeq {
				return
			}
			if p.Released && p.Detail != nil && len(p.Detail.VIDs) > 0 {
				a.details = p.Detail
				a.detailsOf = p.Detail.Series
				a.detailsUpcoming = false
				a.detailsErr = ""
				if idx := a.reservationIndex(s.ID); idx >= 0 && !a.reservations[idx].Released {
					a.applyReservationRelease(idx, p.Detail, now, true, false)
					a.saveReservations()
				}
				return
			}
			if !p.PublishAt.IsZero() {
				a.detailsPublishAt = p.PublishAt
			}
			if p.ReleaseNote != "" {
				a.detailsReleaseNote = p.ReleaseNote
			}
			if p.ReserveHeat != "" {
				a.detailsReserveHeat = p.ReserveHeat
			}
			if p.Intro != "" && a.detailsOf.Intro == "" {
				a.detailsOf.Intro = p.Intro
			}
			if idx := a.reservationIndex(s.ID); idx >= 0 && !a.reservations[idx].Released {
				if a.applyReservationProbeMeta(idx, p) {
					a.saveReservations()
				}
			}
		})
	}()
}

func (a *app) isDetailsUpcoming() bool {
	return a.details == nil && a.detailsUpcoming
}

func (a *app) detailsUpcomingStatus(c *ui.Context, s hongguo.Series) {
	r, reserved := a.reservationOf(s.ID)
	pubAt := a.detailsPublishAt
	note := a.detailsReleaseNote
	if reserved {
		if pubAt.IsZero() {
			pubAt = r.PublishAt
		}
		if note == "" {
			note = r.ReleaseNote
		}
	}
	countdown := formatCountdown(pubAt, reservationClock())
	ui.Row(c.Key("details-upcoming-card")).Padding(18, 20).Radius(12).Gap(16).AlignItems(ui.Center).
		Background(rgba(255, 255, 255, 10)).Border(1, rgba(255, 255, 255, 24)).Children(func() {
		ico := iconCalendar
		icoColor := colorMuted
		if reserved {
			ico = iconBellRing
			icoColor = colorRed
		}
		ui.Box(c).Size(44, 44).Radius(22).Shrink(0).Center().Background(rgba(229, 9, 20, 32)).Children(func() {
			ui.Icon(c, ico).Size(22, 22).TextColor(icoColor)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			heading := "该剧暂未上线，可预约上架提醒"
			if reserved {
				heading = "已开启本地上架监控"
			}
			if countdown != "" {
				heading += " · " + countdown
			}
			ui.Text(c, heading).FontSize(15).FontWeight(700).TextColor(colorWhite)
			sub := "无需登录账号，App 将在后台自动定时检查，上架第一时间发送桌面与站内提醒。"
			if reserved && !r.LastChecked.IsZero() {
				sub = fmt.Sprintf("预计 %s · 上次检查 %s", formatReleaseTime(pubAt, note), r.LastChecked.Local().Format("15:04"))
			}
			ui.Text(c, sub).FontSize(12).TextColor(colorMuted)
		})
		if reserved {
			btnLabel := "立即检查"
			if a.reserveChecking {
				btnLabel = "检查中…"
			}
			btn := ui.Button(c.Key("details-check-now"), btnLabel).Disabled(a.reserveChecking)
			if btn.Clicked() {
				a.checkReservations(true)
			}
		}
	})
}

func (a *app) detailsDialog(c *ui.Context) {
	if !a.detailsOpen {
		return
	}
	w, h := c.Size()
	pw := min(w-80, 940)
	s := a.detailsOf
	if a.details != nil {
		s = a.details.Series
	}
	ui.DialogBase(c.Key("details"), &a.detailsOpen, func(backdrop, panel ui.Element) {
		backdrop.Background(rgba(0, 0, 0, 175))
		panel.Width(pw).MaxHeight(h-48).Radius(12).Clip().Background(rgba(24, 24, 24, 255)).
			Shadow(0, 24, 70, 0, rgba(0, 0, 0, 200)).Label(s.Title)
		ui.Scroll(c.Key("details-scroll")).MaxHeight(h - 48).TrackScroll(a.scroll("details")).Children(func() {
			a.detailsHeader(c, s, pw)
			ui.Column(c).Padding(8, 32, 36, 32).Gap(26).Children(func() {
				a.detailsEpisodes(c, s)
				a.moreLikeThis(c, s, pw-64)
			})
		})
		close := ui.ButtonBase(c.Key("details-close")).Absolute().Top(14).Right(14).Size(36, 36).Radius(18).Center().
			Label("关闭").Tooltip("关闭 (Esc)")
		close.Background(rgba(24, 24, 24, 200+55*b2f(close.Hovered())))
		close.Children(func() { ui.Icon(c, iconClose).Size(18, 18).TextColor(colorWhite) })
		if close.Clicked() {
			a.detailsOpen = false
		}
	})
}

func (a *app) detailsHeader(c *ui.Context, s hongguo.Series, pw float32) {
	const hh = 400
	backdrop := a.images.Get(c, s.Cover, imgSmall, true)
	poster := a.images.Get(c, s.Cover, imgLarge, true)
	ui.Column(c).Children(func() {
		ui.Box(c).Height(hh).Clip().Children(func() {
			if backdrop.Img != nil {
				ui.Image(c, backdrop.Img).Absolute().Left(-50).Top(-50).Size(pw+100, hh+100).Fit(ui.Cover).Blur(40).Opacity(0.6 * backdrop.Fade)
			}
			ui.Box(c).Absolute().Left(0).Top(0).Size(pw, hh).LinearGradient(ui.LinearGradient{
				Angle: 180, Stops: []ui.GradientStop{{Color: withAlpha(colorBG, 60), At: 0}, {Color: rgba(24, 24, 24, 255), At: 1}}})
		})
		ui.Row(c).Margin(-hh, 0, 0, 0).Height(hh).Padding(40, 32, 24, 32).Gap(28).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(240, 320).Shrink(0).Radius(10).Clip().Background(colorCard).Shadow(0, 14, 40, 0, rgba(0, 0, 0, 170)).Children(func() {
				if poster.Img == nil || poster.Fade < 1 {
					posterFallback(c, s.Title, poster.Failed)
				}
				if poster.Img != nil {
					ui.Image(c, poster.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(poster.Fade)
				}
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(14).Children(func() {
				ui.Text(c, s.Title).FontSize(30).FontWeight(800).LineHeight(1.2).MaxLines(3)
				if a.isDetailsUpcoming() {
					ui.Row(c).Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
						ui.Text(c, "即将上线").FontSize(12).FontWeight(700).Padding(2, 8).Radius(4).
							Background(colorRed).TextColor(colorWhite)
						ui.Text(c, formatReleaseTime(a.detailsPublishAt, a.detailsReleaseNote)).FontSize(13).FontWeight(600).
							TextColor(rgba(255, 180, 180, 255))
						if a.detailsReserveHeat != "" {
							ui.Box(c).Size(4, 4).Radius(2).Background(colorFaint)
							ui.Text(c, a.detailsReserveHeat).FontSize(13).TextColor(colorMuted)
						}
					})
				}
				metaRow(c, s, 13)
				if s.Intro != "" {
					ui.Text(c, s.Intro).FontSize(14).TextColor(rgba(220, 220, 220, 255)).LineHeight(1.6).MaxLines(6).Selectable()
				}
				ui.Row(c).Gap(12).AlignItems(ui.Center).Margin(6, 0, 0, 0).Children(func() {
					if a.isDetailsUpcoming() {
						a.reservePill(c, "details-reserve", s, a.detailsPublishAt, a.detailsReleaseNote, a.detailsReserveHeat, true)
						return
					}
					label := "播放"
					if w, ok := a.watchOf(s.ID); ok {
						label = fmt.Sprintf("继续第 %d 集", w.Episode+1)
						if w.Finished {
							label = "重新播放"
						}
					}
					if bigButton(c, "details-play", iconPlayFill, label, true).Clicked() {
						a.open(s)
					}
					a.myListButton(c, "details-list", s, 44)
				})
			})
		})
	})
}

// detailsEpisodes lists the episodes, to start at any, marking those
// watched. For upcoming dramas, it renders the local reservation monitor card.
func (a *app) detailsEpisodes(c *ui.Context, s hongguo.Series) {
	if a.isDetailsUpcoming() {
		a.detailsUpcomingStatus(c, s)
		return
	}
	ui.Column(c.Key("details-eps")).Gap(12).Children(func() {
		ui.Row(c).AlignItems(ui.End).Gap(12).Children(func() {
			ui.Text(c, "选集").FontSize(20).FontWeight(700)
			if a.details != nil {
				ui.Textf(c, "共 %d 集", len(a.details.VIDs)).FontSize(13).TextColor(colorFaint)
			}
		})
		switch {
		case a.detailsErr != "":
			ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.detailsErr).FontSize(13).TextColor(colorMuted)
				if ui.Button(c.Key("details-retry"), "重试").Clicked() {
					a.showDetails(a.detailsOf)
				}
			})
			return
		case a.details == nil:
			ui.Spinner(c).FontSize(20)
			return
		}
		n := len(a.details.VIDs)
		last, watchedAny := -1, false
		if w, ok := a.watchOf(s.ID); ok {
			last, watchedAny = w.Episode, true
			if w.Finished {
				last = n
			}
		}
		if blocks := (n + epBlock - 1) / epBlock; blocks > 1 {
			ui.Row(c).Wrap().Gap(8).Children(func() {
				for b := range blocks {
					lo, hi := b*epBlock+1, min((b+1)*epBlock, n)
					active := b == a.detailsRange
					pill := ui.ButtonBase(c.Key(fmt.Sprint("dblk", b))).Padding(5, 14).Radius(14).Label(fmt.Sprintf("%d-%d", lo, hi))
					pill.Background(map[bool]ui.Color{true: colorWhite, false: rgba(255, 255, 255, 18+22*b2f(pill.Hovered()))}[active])
					pill.Children(func() {
						ui.Textf(c, "%d-%d", lo, hi).FontSize(12).FontWeight(600).
							TextColor(map[bool]ui.Color{true: rgba(0, 0, 0, 255), false: rgba(220, 220, 220, 255)}[active])
					})
					if pill.Clicked() {
						a.detailsRange = b
					}
				}
			})
		}
		lo, hi := a.detailsRange*epBlock, min((a.detailsRange+1)*epBlock, n)
		ui.Row(c).Wrap().Gap(8).Children(func() {
			for i := lo; i < hi; i++ {
				ep := ui.ButtonBase(c.Key(fmt.Sprint("dep", i))).Size(58, 40).Radius(6).Center().Label(fmt.Sprintf("第 %d 集", i+1))
				cur := watchedAny && i == last
				switch {
				case cur:
					ep.Background(rgba(229, 9, 20, 60)).Border(1, colorRed)
				case ep.Hovered():
					ep.Background(rgba(255, 255, 255, 46))
				default:
					ep.Background(rgba(255, 255, 255, 16))
				}
				ep.Children(func() {
					col := rgba(230, 230, 230, 255)
					if i < last && !cur {
						col = colorFaint // watched
					}
					ui.Textf(c, "%d", i+1).FontSize(14).FontWeight(600).TextColor(col)
				})
				if ep.Clicked() {
					a.openAt(s, i)
				}
			}
		})
	})
}

// recommendOf lazily loads server-side related dramas via openhongguo,
// falling back silently to local tag similarity until ready or on failure.
func (a *app) recommendOf(seriesID string) []hongguo.Series {
	if a.recommends == nil {
		a.recommends = map[string]*loaded[[]hongguo.Series]{}
	}
	l, ok := a.recommends[seriesID]
	if !ok {
		l = &loaded[[]hongguo.Series]{loading: true}
		a.recommends[seriesID] = l
		win := a.win
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			items, err := hongguo.Recommend(ctx, seriesID)
			if win != nil {
				win.Update(func() {
					l.loading = false
					if err != nil {
						l.err = err
						return
					}
					l.value = &items
				})
			}
		}()
	}
	if l.value != nil && len(*l.value) > 0 {
		return *l.value
	}
	return nil
}

// moreLikeThis prefers server-side related dramas from openhongguo and falls
// back to the series sharing the most tags with s among those loaded locally.
func (a *app) moreLikeThis(c *ui.Context, s hongguo.Series, width float32) {
	similar := firstN(a.recommendOf(s.ID), 12)
	if len(similar) == 0 {
		similar = a.similar(s, 12)
	}
	if len(similar) == 0 {
		return
	}
	ui.Column(c.Key("details-similar")).Gap(12).Children(func() {
		ui.Text(c, "更多类似").FontSize(20).FontWeight(700)
		gap := float32(12)
		cols := max(3, int((width+gap)/(150+gap)))
		cw := (width-gap*float32(cols-1))/float32(cols) - 0.5
		ui.Row(c).Wrap().GapX(gap).GapY(18).Children(func() {
			for _, o := range similar {
				a.posterCard(c, o, cw, "", &cardExtra{open: func() { a.showDetails(o) }})
			}
		})
	})
}

// similar ranks the series known, from the categories, the history and
// My List, by the tags they share with s.
func (a *app) similar(s hongguo.Series, n int) []hongguo.Series {
	tags := map[string]bool{}
	for _, t := range s.Tags {
		tags[t] = true
	}
	if a.details != nil && a.details.ID == s.ID {
		for _, t := range a.details.Tags {
			tags[t] = true
		}
	}
	if len(tags) == 0 {
		return nil
	}
	type scored struct {
		s     hongguo.Series
		score float64
		order int
	}
	seen := map[string]bool{s.ID: true}
	var all []scored
	add := func(o hongguo.Series) {
		if seen[o.ID] {
			return
		}
		seen[o.ID] = true
		shared := 0
		for _, t := range o.Tags {
			if tags[t] {
				shared++
			}
		}
		if shared == 0 {
			return
		}
		union := len(tags) + len(o.Tags) - shared
		all = append(all, scored{o, float64(shared) / float64(union), len(all)})
	}
	for _, cat := range hongguo.Categories {
		for _, o := range a.feed(cat.Slug).items {
			add(o)
		}
	}
	for _, w := range a.history {
		add(w.Series)
	}
	for _, l := range a.myList {
		add(l.Series)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })
	out := make([]hongguo.Series, 0, n)
	for _, x := range firstN(all, n) {
		out = append(out, x.s)
	}
	return out
}
