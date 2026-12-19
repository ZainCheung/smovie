package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

type calendarFeed struct {
	date     string
	items    []hongguo.NewReleaseItem
	cursor   string
	hasMore  bool
	loading  bool
	err      string
	seq      int
	loadedAt time.Time
}

type subscribeRankFeed struct {
	content  string
	items    []hongguo.SubscribeRankItem
	cursor   string
	hasMore  bool
	loading  bool
	err      string
	seq      int
	loadedAt time.Time
}

func (a *app) calendarFeedOf(date string) *calendarFeed {
	if a.calendarFeeds == nil {
		a.calendarFeeds = map[string]*calendarFeed{}
	}
	f, ok := a.calendarFeeds[date]
	if !ok {
		f = &calendarFeed{date: date}
		a.calendarFeeds[date] = f
	}
	return f
}

func (a *app) subscribeFeedOf(content string) *subscribeRankFeed {
	if a.subscribeFeeds == nil {
		a.subscribeFeeds = map[string]*subscribeRankFeed{}
	}
	f, ok := a.subscribeFeeds[content]
	if !ok {
		f = &subscribeRankFeed{content: content}
		a.subscribeFeeds[content] = f
	}
	return f
}

// ensureCalendarBootstrap loads today's release calendar once to discover the
// available future dates, then auto-selects tomorrow (the first upcoming day).
func (a *app) ensureCalendarBootstrap() {
	if a.calendarBootstrapped || a.calendarBootLoading {
		return
	}
	a.calendarBootLoading = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		p, err := fetchNewReleases(ctx, "", "")
		a.runOnUI(func() {
			a.calendarBootLoading = false
			if err != nil {
				f := a.calendarFeedOf(a.calendarDate)
				if len(f.items) == 0 {
					f.err = err.Error()
				}
				return
			}
			a.calendarBootstrapped = true
			today := p.Date
			var dates []string
			for _, d := range p.Dates {
				if today == "" || d >= today {
					dates = append(dates, d)
				}
			}
			if len(dates) == 0 && today != "" {
				dates = []string{today}
			}
			a.calendarDates = dates
			if today != "" {
				tf := a.calendarFeedOf(today)
				tf.items = p.Items
				tf.cursor = p.Cursor
				tf.hasMore = p.HasMore
				tf.loading = false
				tf.err = ""
				tf.loadedAt = time.Now()
				a.syncReservationsFromCalendar(p.Items)
			}
			if a.calendarDate == "" {
				// Prefer tomorrow (first future date with upcoming dramas).
				chosen := today
				for _, d := range dates {
					if d > today {
						chosen = d
						break
					}
				}
				a.calendarDate = chosen
			}
			if a.calendarDate != "" && a.calendarDate != today {
				a.ensureCalendarDate(a.calendarDate)
			}
		})
	}()
}

func (a *app) ensureCalendarDate(date string) *calendarFeed {
	f := a.calendarFeedOf(date)
	if len(f.items) == 0 && !f.loading && f.err == "" {
		a.loadCalendarDate(date, false)
	}
	return f
}

func (a *app) loadCalendarDate(date string, more bool) {
	f := a.calendarFeedOf(date)
	if f.loading {
		return
	}
	cursor := ""
	if more {
		if !f.hasMore || f.cursor == "" {
			return
		}
		cursor = f.cursor
	}
	f.seq++
	seq := f.seq
	f.loading = true
	f.err = ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		p, err := fetchNewReleases(ctx, date, cursor)
		a.runOnUI(func() {
			if seq != f.seq {
				return
			}
			f.loading = false
			if err != nil {
				f.err = err.Error()
				return
			}
			if len(a.calendarDates) == 0 && len(p.Dates) > 0 {
				today := reservationClock().Local().Format("20060102")
				for _, d := range p.Dates {
					if d >= today {
						a.calendarDates = append(a.calendarDates, d)
					}
				}
			}
			if !more {
				f.items = nil
				f.loadedAt = time.Now()
			}
			seen := make(map[string]bool, len(f.items))
			for _, it := range f.items {
				seen[it.ID] = true
			}
			for _, it := range p.Items {
				if !seen[it.ID] {
					seen[it.ID] = true
					f.items = append(f.items, it)
				}
			}
			f.cursor = p.Cursor
			f.hasMore = p.HasMore && p.Cursor != ""
			a.syncReservationsFromCalendar(p.Items)
		})
	}()
}

func (a *app) ensureSubscribeRank(content string) *subscribeRankFeed {
	if content == "" {
		content = hongguo.SubscribeBoards[0].Content
	}
	f := a.subscribeFeedOf(content)
	if len(f.items) == 0 && !f.loading && f.err == "" {
		a.loadSubscribeRank(content, false)
	}
	return f
}

func (a *app) loadSubscribeRank(content string, more bool) {
	f := a.subscribeFeedOf(content)
	if f.loading {
		return
	}
	cursor := ""
	if more {
		if !f.hasMore || f.cursor == "" {
			return
		}
		cursor = f.cursor
	}
	f.seq++
	seq := f.seq
	f.loading = true
	f.err = ""
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		p, err := fetchSubscribeRank(ctx, content, cursor)
		a.runOnUI(func() {
			if seq != f.seq {
				return
			}
			f.loading = false
			if err != nil {
				f.err = err.Error()
				return
			}
			if !more {
				f.items = nil
				f.loadedAt = time.Now()
			}
			seen := make(map[string]bool, len(f.items))
			for _, it := range f.items {
				seen[it.ID] = true
			}
			for _, it := range p.Items {
				if !seen[it.ID] {
					seen[it.ID] = true
					f.items = append(f.items, it)
				}
			}
			f.cursor = p.Cursor
			f.hasMore = p.HasMore && p.Cursor != ""
			a.syncReservationsFromSubscribeRank(p.Items)
		})
	}()
}

// reservePill renders an official-style "预约" / "已预约" button.
func (a *app) reservePill(c *ui.Context, key string, s hongguo.Series, publishAt time.Time, note, heat string, large bool) {
	res, reserved := a.reservationOf(s.ID)
	if reserved && res.Released {
		b := ui.ButtonBase(c.Key(key)).Height(map[bool]float32{true: 42, false: 34}[large]).
			Padding(0, map[bool]float32{true: 22, false: 14}[large]).Radius(map[bool]float32{true: 8, false: 17}[large]).
			Gap(6).AlignItems(ui.Center).Label("已上线，立即观看")
		b.Background(map[bool]ui.Color{true: rgba(255, 255, 255, 215), false: colorWhite}[b.Hovered()])
		b.Children(func() {
			ui.Icon(c, iconPlayFill).Size(14, 14).TextColor(rgba(15, 15, 15, 255))
			ui.Text(c, "立即观看").FontSize(map[bool]float32{true: 15, false: 13}[large]).FontWeight(700).TextColor(rgba(15, 15, 15, 255)).SingleLine()
		})
		if b.Clicked() {
			a.openReserved(s.ID)
		}
		return
	}

	label := "预约"
	if large {
		label = "预约上架提醒"
	}
	if reserved {
		label = "已预约"
	}
	b := ui.ButtonBase(c.Key(key)).Height(map[bool]float32{true: 42, false: 34}[large]).
		Padding(0, map[bool]float32{true: 22, false: 14}[large]).Radius(map[bool]float32{true: 8, false: 17}[large]).
		Gap(6).AlignItems(ui.Center).Shrink(0).Label(map[bool]string{true: "取消预约", false: "预约上架提醒"}[reserved])
	hover := b.Hovered()
	switch {
	case reserved:
		b.Background(rgba(255, 255, 255, 24+20*b2f(hover))).Border(1, rgba(255, 255, 255, 70))
	case hover:
		b.Background(rgba(244, 24, 34, 255))
	default:
		b.Background(colorRed)
	}
	ico := iconBell
	if reserved {
		ico = iconCheck
	}
	b.Children(func() {
		ui.Icon(c, ico).Size(map[bool]float32{true: 17, false: 14}[large], map[bool]float32{true: 17, false: 14}[large]).TextColor(colorWhite)
		ui.Text(c, label).FontSize(map[bool]float32{true: 15, false: 13}[large]).FontWeight(700).TextColor(colorWhite).SingleLine()
	})
	if b.Clicked() {
		a.toggleReserve(c, s, publishAt, note, heat)
	}
}

// upcomingPage renders the "即将上线" page with Release Calendar & Reservation Charts.
func (a *app) upcomingPage(c *ui.Context) {
	if a.upcomingMode == "" {
		a.upcomingMode = "calendar"
	}
	if a.subscribeBoard == "" {
		a.subscribeBoard = hongguo.SubscribeBoards[0].Content
	}
	if a.upcomingMode == "calendar" {
		a.ensureCalendarBootstrap()
	} else {
		a.ensureSubscribeRank(a.subscribeBoard)
	}

	ui.Column(c).Gap(18).Padding(navHeight+28, pagePad, 56, pagePad).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(16).Wrap().Children(func() {
			ui.Text(c, "即将上线").FontSize(28).FontWeight(800)
			ui.Row(c.Key("upcoming-modes")).Gap(6).AlignItems(ui.Center).Children(func() {
				if chip(c, "mode-calendar", "上新日历", a.upcomingMode == "calendar").Clicked() {
					a.upcomingMode = "calendar"
					a.ensureCalendarBootstrap()
				}
				if chip(c, "mode-rank", "官方预约榜", a.upcomingMode == "rank").Clicked() {
					a.upcomingMode = "rank"
					a.ensureSubscribeRank(a.subscribeBoard)
				}
			})
			ui.Spacer(c)
			if len(a.reservations) > 0 {
				badge := fmt.Sprintf("我的预约 (%d)", len(a.reservations))
				if unseen := a.unseenReleasedCount(); unseen > 0 {
					badge = fmt.Sprintf("我的预约 (%d · %d部已上线)", len(a.reservations), unseen)
				}
				if linkButton(c, "goto-my-reserves", badge).Clicked() {
					a.go_("mylist")
					a.scroll("mylist").Y = 0
				}
			}
		})
		ui.Text(c, "本地智能监控上架 · 无需账号登录 · 剧集开播自动推送桌面与站内提醒").FontSize(12).TextColor(colorFaint)

		if a.upcomingMode == "calendar" {
			a.upcomingCalendarSection(c)
		} else {
			a.upcomingRankSection(c)
		}
	})
}

func (a *app) upcomingCalendarSection(c *ui.Context) {
	if len(a.calendarDates) > 0 {
		ui.Row(c.Key("calendar-dates")).Wrap().Gap(8).Children(func() {
			for _, d := range a.calendarDates {
				if chip(c, "day-"+d, formatCalendarDay(d), a.calendarDate == d).Clicked() && a.calendarDate != d {
					a.calendarDate = d
					a.ensureCalendarDate(d)
				}
			}
		})
	}
	f := a.calendarFeedOf(a.calendarDate)
	if a.calendarBootLoading && len(f.items) == 0 {
		ui.Row(c).Justify(ui.Center).Padding(64, 0).Children(func() { ui.Spinner(c).FontSize(24) })
		return
	}
	if f.err != "" && len(f.items) == 0 {
		ui.Row(c).Gap(12).AlignItems(ui.Center).Padding(24, 0).Children(func() {
			ui.Text(c, f.err).TextColor(colorMuted)
			if ui.Button(c.Key("cal-retry"), "重试").Clicked() {
				if !a.calendarBootstrapped {
					a.ensureCalendarBootstrap()
				} else {
					a.loadCalendarDate(a.calendarDate, false)
				}
			}
		})
		return
	}
	if f.loading && len(f.items) == 0 {
		ui.Row(c).Justify(ui.Center).Padding(64, 0).Children(func() { ui.Spinner(c).FontSize(24) })
		return
	}
	if len(f.items) == 0 {
		ui.Column(c).Padding(80, 0).Center().Gap(10).Children(func() {
			ui.Icon(c, iconCalendar).Size(36, 36).TextColor(colorFaint)
			ui.Text(c, "这一天暂无预告新剧").FontSize(15).TextColor(colorMuted)
		})
		return
	}

	w, _ := c.Size()
	avail := w - 2*pagePad
	cols := 1
	if avail >= 1060 {
		cols = 2
	}
	const gap = 14
	rw := float32(math.Floor(float64((avail-gap*float32(cols-1))/float32(cols)))) - 0.5
	ui.Row(c.Key("cal-list-" + a.calendarDate)).Wrap().Gap(gap).Children(func() {
		for _, it := range f.items {
			a.calendarEntry(c, it, rw)
		}
	})
	ui.Row(c).Justify(ui.Center).Padding(12, 0).Children(func() {
		switch {
		case f.loading:
			ui.Spinner(c).FontSize(22)
		case f.err != "":
			if ui.Button(c.Key("cal-retry-more"), "加载失败，重试").Clicked() {
				a.loadCalendarDate(a.calendarDate, true)
			}
		case f.hasMore:
			if bigButton(c, "cal-load-more", iconChevronDown, "加载更多", false).Clicked() {
				a.loadCalendarDate(a.calendarDate, true)
			}
		default:
			ui.Textf(c, "已显示当天全部 %d 部剧集", len(f.items)).FontSize(12).TextColor(colorFaint)
		}
	})
}

func (a *app) calendarEntry(c *ui.Context, it hongguo.NewReleaseItem, width float32) {
	row := ui.Row(c.Key("cal-" + it.ID)).Width(width).Padding(12).Radius(12).Gap(14).AlignItems(ui.Center).Cursor(ui.CursorPointer)
	hover := row.Hovered()
	row.Background(rgba(255, 255, 255, 10+12*b2f(hover)))
	if row.Clicked() {
		if it.Online {
			a.showDetails(it.Series)
		} else {
			a.showUpcomingDetails(it.Series, it.PublishAt, it.Note, it.ReserveHeat)
		}
	}
	row.Children(func() {
		ui.Box(c).Size(84, 112).Shrink(0).Radius(8).Clip().Background(colorCard).Children(func() {
			pic := a.images.Get(c, it.Cover, imgSmall, row.InView())
			if pic.Img == nil || pic.Fade < 1 {
				posterFallback(c, it.Title, pic.Failed)
			}
			if pic.Img != nil {
				ui.Image(c, pic.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(pic.Fade)
			}
			badgeText := "待上线"
			badgeBg := rgba(229, 9, 20, 220)
			if it.Online {
				badgeText = "已上线"
				badgeBg = rgba(34, 160, 90, 220)
			}
			ui.Text(c, badgeText).Absolute().Left(5).Top(5).FontSize(10).FontWeight(700).Padding(2, 6).Radius(4).
				Background(badgeBg).TextColor(colorWhite)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
			ui.Text(c, it.Title).FontSize(16).FontWeight(700).SingleLine()
			var meta []string
			if it.Online {
				if it.EpisodeLabel != "" {
					meta = append(meta, it.EpisodeLabel)
				}
				if it.ReserveHeat != "" {
					meta = append(meta, it.ReserveHeat)
				}
			} else {
				meta = append(meta, formatReleaseTime(it.PublishAt, it.Note))
				if it.ReserveHeat != "" {
					meta = append(meta, it.ReserveHeat)
				}
			}
			if len(it.Tags) > 0 {
				meta = append(meta, strings.Join(firstN(it.Tags, 3), " · "))
			}
			metaColor := colorMuted
			if !it.Online {
				metaColor = rgba(255, 168, 168, 255)
			}
			ui.Text(c, strings.Join(meta, "  ·  ")).FontSize(12).TextColor(metaColor).SingleLine()
			if it.Intro != "" {
				ui.Text(c, it.Intro).FontSize(13).TextColor(rgba(200, 200, 200, 255)).MaxLines(2).LineHeight(1.45)
			}
		})
		if it.Online {
			playBtn := ui.ButtonBase(c.Key("cal-play-"+it.ID)).Height(34).Padding(0, 14).Radius(17).Gap(5).
				AlignItems(ui.Center).Shrink(0).Label("立即观看 " + it.Title)
			playBtn.Background(map[bool]ui.Color{true: rgba(255, 255, 255, 215), false: colorWhite}[playBtn.Hovered()])
			playBtn.Children(func() {
				ui.Icon(c, iconPlayFill).Size(13, 13).TextColor(rgba(15, 15, 15, 255))
				ui.Text(c, "观看").FontSize(13).FontWeight(700).TextColor(rgba(15, 15, 15, 255)).SingleLine()
			})
			if playBtn.Clicked() {
				a.open(it.Series)
			}
		} else {
			a.reservePill(c, "cal-res-"+it.ID, it.Series, it.PublishAt, it.Note, it.ReserveHeat, false)
		}
	})
}

func (a *app) upcomingRankSection(c *ui.Context) {
	ui.Row(c.Key("sub-boards")).Wrap().Gap(6).Children(func() {
		for _, b := range hongguo.SubscribeBoards {
			if chip(c, "sub-"+b.Content, b.Label, a.subscribeBoard == b.Content).Clicked() && a.subscribeBoard != b.Content {
				a.subscribeBoard = b.Content
				a.ensureSubscribeRank(b.Content)
			}
		}
	})
	f := a.ensureSubscribeRank(a.subscribeBoard)
	if f.err != "" && len(f.items) == 0 {
		ui.Row(c).Gap(12).AlignItems(ui.Center).Padding(24, 0).Children(func() {
			ui.Text(c, f.err).TextColor(colorMuted)
			if ui.Button(c.Key("sub-retry"), "重试").Clicked() {
				a.loadSubscribeRank(a.subscribeBoard, false)
			}
		})
		return
	}
	if f.loading && len(f.items) == 0 {
		ui.Row(c).Justify(ui.Center).Padding(64, 0).Children(func() { ui.Spinner(c).FontSize(24) })
		return
	}
	w, _ := c.Size()
	avail := w - 2*pagePad
	cols := 1
	if avail >= 1060 {
		cols = 2
	}
	const gap = 14
	rw := float32(math.Floor(float64((avail-gap*float32(cols-1))/float32(cols)))) - 0.5
	ui.Row(c.Key("sub-list-" + a.subscribeBoard)).Wrap().Gap(gap).Children(func() {
		for i, it := range f.items {
			pos := it.Position
			if pos <= 0 {
				pos = i + 1
			}
			a.subscribeRankEntry(c, pos, it, rw)
		}
	})
	ui.Row(c).Justify(ui.Center).Padding(12, 0).Children(func() {
		switch {
		case f.loading:
			ui.Spinner(c).FontSize(22)
		case f.err != "":
			if ui.Button(c.Key("sub-retry-more"), "加载失败，重试").Clicked() {
				a.loadSubscribeRank(a.subscribeBoard, true)
			}
		case f.hasMore:
			if bigButton(c, "sub-load-more", iconChevronDown, "加载更多", false).Clicked() {
				a.loadSubscribeRank(a.subscribeBoard, true)
			}
		case len(f.items) > 0:
			ui.Textf(c, "已显示预约榜前 %d 名", len(f.items)).FontSize(12).TextColor(colorFaint)
		}
	})
}

func (a *app) subscribeRankEntry(c *ui.Context, rank int, it hongguo.SubscribeRankItem, width float32) {
	row := ui.Row(c.Key("subrank-" + it.ID)).Width(width).Padding(12).Radius(12).Gap(14).AlignItems(ui.Center).Cursor(ui.CursorPointer)
	hover := row.Hovered()
	row.Background(rgba(255, 255, 255, 10+12*b2f(hover)))
	heat := it.ReserveHeat
	if heat == "" {
		heat = it.Expect
	}
	if row.Clicked() {
		a.showUpcomingDetails(it.Series, time.Time{}, it.ReleaseNote, heat)
	}
	row.Children(func() {
		medal := map[int]ui.Color{1: rgba(255, 196, 0, 255), 2: rgba(200, 205, 215, 255), 3: rgba(222, 141, 82, 255)}
		col, top := medal[rank]
		if !top {
			col = colorMuted
		}
		ui.Text(c, fmt.Sprint(rank)).Width(40).Shrink(0).TextAlign(ui.Center).FontSize(map[bool]float32{true: 28, false: 20}[top]).
			FontWeight(900).TextColor(col).SingleLine()
		ui.Box(c).Size(76, 102).Shrink(0).Radius(8).Clip().Background(colorCard).Children(func() {
			pic := a.images.Get(c, it.Cover, imgSmall, row.InView())
			if pic.Img == nil || pic.Fade < 1 {
				posterFallback(c, it.Title, pic.Failed)
			}
			if pic.Img != nil {
				ui.Image(c, pic.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(pic.Fade)
			}
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
			ui.Text(c, it.Title).FontSize(16).FontWeight(700).SingleLine()
			var meta []string
			if it.Expect != "" {
				meta = append(meta, it.Expect)
			}
			if r, ok := a.reservationOf(it.ID); ok && (!r.PublishAt.IsZero() || r.ReleaseNote != "") {
				meta = append(meta, formatReleaseTime(r.PublishAt, r.ReleaseNote))
			} else if it.ReleaseNote != "" {
				meta = append(meta, it.ReleaseNote)
			} else {
				meta = append(meta, "即将上线")
			}
			ui.Text(c, strings.Join(meta, "  ·  ")).FontSize(12).TextColor(rgba(255, 168, 168, 255)).SingleLine()
			if it.Intro != "" {
				ui.Text(c, it.Intro).FontSize(13).TextColor(rgba(200, 200, 200, 255)).MaxLines(2).LineHeight(1.45)
			}
		})
		a.reservePill(c, "sub-res-"+it.ID, it.Series, time.Time{}, it.ReleaseNote, heat, false)
	})
}

// upcomingHomeRow renders a horizontal "即将上线 · 热门预约" poster strip on the Home page.
func (a *app) upcomingHomeRow(c *ui.Context) {
	f := a.ensureSubscribeRank(hongguo.SubscribeBoards[0].Content)
	if len(f.items) == 0 && f.err != "" {
		return
	}
	ui.Column(c.Key("row-upcoming")).Gap(6).Children(func() {
		ui.Row(c).Padding(0, pagePad).AlignItems(ui.Center).Gap(12).Children(func() {
			ui.Text(c, "即将上线 · 热门预约").FontSize(20).FontWeight(700)
			if linkButton(c, "upcoming-more", "上新日历与预约榜").Clicked() {
				a.go_("upcoming")
				a.scroll("upcoming").Y = 0
			}
		})
		if len(f.items) == 0 {
			ui.Row(c).Padding(10, pagePad).Gap(cardGap).Children(func() {
				for i := range 7 {
					ui.Box(c.Key(i)).Size(cardW, cardW*4/3).Radius(6).Background(colorCard)
				}
			})
			return
		}
		st := a.scroll("row-upcoming")
		ui.ScrollHorizontal(c.Key("strip-upcoming")).TrackScroll(st).Scrollbars(false).HandleInput(a.rowScroll(st)).
			Padding(12, pagePad, 34, pagePad).Gap(cardGap).Children(func() {
			for _, it := range firstN(f.items, 16) {
				a.upcomingPosterCard(c, it, cardW)
			}
		})
	})
}

func (a *app) upcomingPosterCard(c *ui.Context, it hongguo.SubscribeRankItem, width float32) {
	res, reserved := a.reservationOf(it.ID)
	heat := it.ReserveHeat
	if heat == "" {
		heat = it.Expect
	}
	card := ui.Column(c.Key("upcard-" + it.ID)).Width(width).Shrink(0).Gap(8).Cursor(ui.CursorPointer).Label(it.Title)
	hover := card.Hovered()
	k := card.AnimateTo("hover", b2f(hover), ui.Animation{Duration: 180 * time.Millisecond, Ease: ui.EaseOut})
	card.Scale(1+0.05*k, 1+0.05*k).Translate(0, -4*k)
	if card.Clicked() {
		a.showUpcomingDetails(it.Series, time.Time{}, it.ReleaseNote, heat)
	}
	card.Children(func() {
		ui.Box(c).Width(width).Height(width*4/3).Radius(6).Clip().Background(colorCard).
			Shadow(0, 10*k, 28*k, 0, rgba(0, 0, 0, 160*k)).Children(func() {
			pic := a.images.Get(c, it.Cover, imgSmall, card.InView())
			if pic.Img == nil || pic.Fade < 1 {
				posterFallback(c, it.Title, pic.Failed)
			}
			if pic.Img != nil {
				ui.Image(c, pic.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(pic.Fade)
			}
			badgeText := "待上线"
			badgeBg := rgba(0, 0, 0, 175)
			if reserved {
				badgeText = "已预约"
				badgeBg = colorRed
			}
			ui.Text(c, badgeText).Absolute().Left(6).Top(6).FontSize(10).FontWeight(700).
				Padding(2, 7).Radius(4).Background(badgeBg).TextColor(colorWhite)
			if it.Expect != "" {
				ui.Text(c, it.Expect).Absolute().Left(0).Right(0).Bottom(0).Padding(16, 8, 6, 8).FontSize(11).FontWeight(700).
					TextColor(colorWhite).SingleLine().
					LinearGradient(ui.LinearGradient{Angle: 180, From: rgba(0, 0, 0, 0), To: rgba(0, 0, 0, 200)})
			}
			if hover {
				ui.Box(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Radius(6).Border(2, withAlpha(colorWhite, 200))
				btn := ui.ButtonBase(c.Key("upcard-btn-"+it.ID)).Absolute().Right(6).Top(6).Height(26).Padding(0, 10).Radius(13).
					Gap(4).AlignItems(ui.Center).Label(map[bool]string{true: "取消预约", false: "预约"}[reserved])
				btn.Background(map[bool]ui.Color{true: rgba(24, 24, 24, 210), false: colorRed}[reserved])
				btn.Children(func() {
					ico := iconBell
					if reserved {
						ico = iconCheck
					}
					ui.Icon(c, ico).Size(12, 12).TextColor(colorWhite)
					ui.Text(c, map[bool]string{true: "已预约", false: "预约"}[reserved]).FontSize(11).FontWeight(700).TextColor(colorWhite).SingleLine()
				})
				if btn.Clicked() {
					a.toggleReserve(c, it.Series, time.Time{}, it.ReleaseNote, heat)
				}
			}
		})
		ui.Column(c).Gap(3).Children(func() {
			ui.Text(c, it.Title).FontSize(13).FontWeight(600).MaxLines(1).
				TextColor(map[bool]ui.Color{true: colorWhite, false: rgba(229, 229, 229, 255)}[hover])
			sub := it.ReleaseNote
			if reserved && (!res.PublishAt.IsZero() || res.ReleaseNote != "") {
				sub = formatReleaseTime(res.PublishAt, res.ReleaseNote)
			}
			if sub == "" {
				sub = it.Expect
			}
			if sub == "" {
				sub = "即将上线"
			}
			ui.Text(c, sub).FontSize(11).TextColor(colorFaint).SingleLine()
		})
	})
}
