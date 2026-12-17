package main

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
)

// historyPage lists what was watched, newest first and by day, each with
// where it was left, to pick up or to remove, as streaming services'
// viewing activity.
func (a *app) historyPage(c *ui.Context) {
	if a.historyTab == "" {
		a.historyTab = "normal"
	}
	isFeed := a.historyTab == "feed"
	items := a.history
	if isFeed {
		items = a.feedHistory
	}
	ui.Column(c).Gap(18).Padding(navHeight+28, pagePad, 56, pagePad).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(14).Wrap().Children(func() {
			ui.Text(c, "观看记录").FontSize(28).FontWeight(800)
			ui.Row(c.Key("history-tabs")).Gap(4).AlignItems(ui.Center).Children(func() {
				if chip(c, "htab-normal", fmt.Sprintf("正常观看 (%d)", len(a.history)), !isFeed).Clicked() {
					a.historyTab = "normal"
				}
				if chip(c, "htab-feed", fmt.Sprintf("刷剧记录 (%d)", len(a.feedHistory)), isFeed).Clicked() {
					a.historyTab = "feed"
				}
			})
			ui.Spacer(c)
			if len(items) > 0 {
				clear := ui.ButtonBase(c.Key("clear-all")).Row().AlignItems(ui.Center).Gap(6).Padding(7, 14).Radius(8).Label("清空全部")
				clear.Background(rgba(255, 255, 255, 18+24*b2f(clear.Hovered()))).Border(1, rgba(255, 255, 255, 32))
				clear.Children(func() {
					ui.Icon(c, iconTrash).Size(15, 15).TextColor(colorMuted)
					ui.Text(c, "清空全部").FontSize(13).TextColor(colorMuted)
				})
				if clear.Clicked() {
					a.confirmClear = true
				}
			}
		})
		clearTitle := "清空观看记录？"
		clearDesc := "所有剧集的观看进度都会被删除，且无法恢复。"
		if isFeed {
			clearTitle = "清空刷剧记录？"
			clearDesc = "所有刷剧流的观看记录都会被删除，不影响正常观看记录。"
		}
		if ui.AlertDialog(c, &a.confirmClear, clearTitle, clearDesc, "取消", "清空") == 1 {
			if isFeed {
				a.forgetAllFeed()
			} else {
				a.forgetAll()
			}
		}
		if len(items) == 0 {
			ui.Column(c).Padding(100, 0).Center().Gap(14).Children(func() {
				ui.Icon(c, iconClock).Size(44, 44).TextColor(colorFaint)
				emptyMsg := "还没有观看记录"
				if isFeed {
					emptyMsg = "还没有刷剧记录"
				}
				ui.Text(c, emptyMsg).FontSize(16).TextColor(colorMuted)
				if bigButton(c, "go-home", iconPlayFill, map[bool]string{true: "去刷剧看看", false: "去首页看看"}[isFeed], true).Clicked() {
					if isFeed {
						a.go_("feed")
					} else {
						a.go_("home")
					}
				}
			})
			return
		}
		now := time.Now()
		day := ""
		for _, w := range items {
			if d := dayLabel(w.Updated, now); d != day {
				day = d
				ui.Text(c, d).FontSize(14).FontWeight(700).TextColor(colorMuted).Margin(10, 0, 0, 0)
			}
			a.historyRow(c, w, now, isFeed)
		}
	})
}

func (a *app) historyRow(c *ui.Context, w watched, now time.Time, isFeed bool) {
	id := w.Series.ID
	row := ui.Row(c.Key("h-"+id)).AlignItems(ui.Center).Gap(18).Padding(10, 12).Radius(8).
		Cursor(ui.CursorPointer).Label(w.Series.Title)
	hover := row.Hovered()
	row.Background(rgba(255, 255, 255, 14*b2f(hover)))
	if row.Clicked() {
		a.open(w.Series)
	}
	row.Children(func() {
		ui.Box(c).Size(66, 88).Shrink(0).Radius(5).Clip().Background(colorCard).Children(func() {
			pic := a.images.Get(c, w.Series.Cover, imgSmall, row.InView())
			if pic.Img == nil || pic.Fade < 1 {
				posterFallback(c, "", pic.Failed)
			}
			if pic.Img != nil {
				ui.Image(c, pic.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(pic.Fade)
			}
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(6).Children(func() {
			ui.Text(c, w.Series.Title).FontSize(16).FontWeight(700).MaxLines(1)
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Text(c, watchNote(w)).FontSize(13).TextColor(colorMuted)
				ui.Box(c).Size(3, 3).Radius(2).Background(colorFaint)
				ui.Text(c, timeLabel(w.Updated, now)).FontSize(13).TextColor(colorFaint)
			})
			ui.Box(c).Width(260).Height(4).Radius(2).Background(rgba(255, 255, 255, 40)).Margin(4, 0, 0, 0).Children(func() {
				ui.Box(c).Width(260 * w.progress()).Height(4).Radius(2).Background(colorRed)
			})
		})
		label := "继续播放"
		if w.Finished {
			label = "重新播放"
		}
		play := ui.ButtonBase(c.Key("play")).Row().AlignItems(ui.Center).Gap(6).Padding(7, 16, 7, 12).Radius(6).Label(label)
		play.Opacity(0.35 + 0.65*b2f(hover || play.FocusVisible()))
		play.Background(map[bool]ui.Color{true: colorWhite, false: rgba(255, 255, 255, 220)}[play.Hovered()])
		play.Children(func() {
			ui.Icon(c, iconPlayFill).Size(14, 14).TextColor(rgba(0, 0, 0, 255))
			ui.Text(c, label).FontSize(13).FontWeight(700).TextColor(rgba(0, 0, 0, 255))
		})
		if play.Clicked() {
			a.open(w.Series)
		}
		del := ui.ButtonBase(c.Key("del")).Size(34, 34).Radius(17).Center().Label("删除").Tooltip("从观看记录中删除")
		del.Background(rgba(255, 255, 255, 18+40*b2f(del.Hovered())))
		del.Children(func() {
			ui.Icon(c, iconClose).Size(16, 16).TextColor(map[bool]ui.Color{true: colorWhite, false: colorMuted}[del.Hovered()])
		})
		if del.Clicked() {
			if isFeed {
				a.forgetFeed(c, id)
			} else {
				a.forget(c, id)
			}
		}
	})
}

// dayLabel groups the history: 今天, 昨天, or the date.
func dayLabel(t, now time.Time) string {
	y1, m1, d1 := t.Date()
	y2, m2, d2 := now.Date()
	switch {
	case y1 == y2 && m1 == m2 && d1 == d2:
		return "今天"
	case t.YearDay() == now.AddDate(0, 0, -1).YearDay() && now.Sub(t) < 48*time.Hour:
		return "昨天"
	case y1 == y2:
		return fmt.Sprintf("%d 月 %d 日", m1, d1)
	}
	return fmt.Sprintf("%d 年 %d 月 %d 日", y1, m1, d1)
}

// timeLabel is when an entry was last watched, as "3 分钟前" or "15:04".
func timeLabel(t, now time.Time) string {
	switch d := now.Sub(t); {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	}
	return t.Format("15:04")
}
