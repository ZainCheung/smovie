package main

import (
	"fmt"
	"time"

	"github.com/egoist/mygo/ui"
)

// openReserveCalendar opens the monthly update-calendar view for the user's
// local reservations, pre-selecting the soonest upcoming release date (or today).
func (a *app) openReserveCalendar() {
	// Opportunistically enrich undated reservations from any already-loaded calendar feeds.
	for _, f := range a.calendarFeeds {
		if f != nil && len(f.items) > 0 {
			a.syncReservationsFromCalendar(f.items)
		}
	}
	now := reservationClock().Local()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	selected := today
	ordered := orderReservationsByRelease(a.reservations)
	foundFuture := false
	foundAny := false
	for _, r := range ordered {
		t, ok := r.effectiveReleaseTime()
		if !ok {
			continue
		}
		day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
		if !foundAny {
			selected = day
			foundAny = true
		}
		if !day.Before(today) {
			selected = day
			foundFuture = true
			break
		}
	}
	if !foundFuture && !foundAny {
		selected = today
	}
	a.reserveCalMonth = time.Date(selected.Year(), selected.Month(), 1, 0, 0, 0, 0, time.Local)
	a.reserveCalSelected = selected.Format("2006-01-02")
	a.reserveCalOpen = true
}

func (a *app) reserveCalendarDialog(c *ui.Context) {
	if !a.reserveCalOpen {
		return
	}
	now := reservationClock().Local()
	todayStr := now.Format("2006-01-02")
	if a.reserveCalMonth.IsZero() {
		a.reserveCalMonth = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
	}
	if a.reserveCalSelected == "" {
		a.reserveCalSelected = todayStr
	}

	// Group ordered reservations by YYYY-MM-DD, keeping undated items separately.
	ordered := orderReservationsByRelease(a.reservations)
	byDay := map[string][]reservation{}
	var datedDays []string
	var undated []reservation
	for _, r := range ordered {
		if t, ok := r.effectiveReleaseTime(); ok {
			key := t.Format("2006-01-02")
			if _, exists := byDay[key]; !exists {
				datedDays = append(datedDays, key)
			}
			byDay[key] = append(byDay[key], r)
		} else {
			undated = append(undated, r)
		}
	}

	w, h := c.Size()
	pw := min(w-64, 960)
	ph := min(h-64, 680)
	wide := pw >= 760
	const headH = float32(60)
	bodyH := max(260, ph-headH)

	ui.DialogBase(c.Key("reserve-calendar"), &a.reserveCalOpen, func(backdrop, panel ui.Element) {
		backdrop.Background(rgba(0, 0, 0, 180))
		panel.Width(pw).Height(ph).Radius(14).Clip().Background(rgba(22, 22, 25, 255)).
			Border(1, rgba(255, 255, 255, 28)).Shadow(0, 24, 70, 0, rgba(0, 0, 0, 210)).Label("预约更新日历")

		ui.Column(c).Width(pw).Height(ph).Children(func() {
			// Header bar with month switcher.
			ui.Row(c).Width(pw).Height(headH).Shrink(0).Padding(0, 22).Gap(12).AlignItems(ui.Center).Background(rgba(255, 255, 255, 8)).Children(func() {
				ui.Icon(c, iconCalendar).Size(20, 20).TextColor(colorRed)
				ui.Text(c, "预约更新日历").FontSize(18).FontWeight(800)
				ui.Row(c.Key("rcal-nav")).Gap(6).AlignItems(ui.Center).Margin(0, 0, 0, 10).Children(func() {
					prevBtn := ui.ButtonBase(c.Key("rcal-prev")).Size(28, 28).Radius(8).Center().Label("上个月").Tooltip("上个月")
					prevBtn.Background(rgba(255, 255, 255, 16+20*b2f(prevBtn.Hovered()))).Border(1, rgba(255, 255, 255, 28))
					prevBtn.Children(func() { ui.Icon(c, iconChevronLeft).Size(15, 15).TextColor(colorWhite) })
					if prevBtn.Clicked() {
						a.reserveCalMonth = a.reserveCalMonth.AddDate(0, -1, 0)
					}

					ui.Textf(c, "%d年%d月", a.reserveCalMonth.Year(), int(a.reserveCalMonth.Month())).
						Width(104).TextAlign(ui.Center).FontSize(15).FontWeight(700).SingleLine()

					nextBtn := ui.ButtonBase(c.Key("rcal-next")).Size(28, 28).Radius(8).Center().Label("下个月").Tooltip("下个月")
					nextBtn.Background(rgba(255, 255, 255, 16+20*b2f(nextBtn.Hovered()))).Border(1, rgba(255, 255, 255, 28))
					nextBtn.Children(func() { ui.Icon(c, iconChevronRight).Size(15, 15).TextColor(colorWhite) })
					if nextBtn.Clicked() {
						a.reserveCalMonth = a.reserveCalMonth.AddDate(0, 1, 0)
					}

					if nativeActionButton(c, "rcal-today", nil, "今天", false).Clicked() {
						a.reserveCalMonth = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
						a.reserveCalSelected = todayStr
						a.scroll("reserve-cal-day").Y = 0
					}
				})
				ui.Spacer(c)
				closeBtn := ui.ButtonBase(c.Key("rcal-close")).Size(32, 32).Radius(16).Center().Label("关闭").Tooltip("关闭 (Esc)")
				closeBtn.Background(rgba(255, 255, 255, 14+24*b2f(closeBtn.Hovered())))
				closeBtn.Children(func() { ui.Icon(c, iconClose).Size(16, 16).TextColor(colorWhite) })
				if closeBtn.Clicked() {
					a.reserveCalOpen = false
				}
			})

			// Body: Left monthly grid + Right scrollable day schedule.
			if wide {
				innerH := max(200, bodyH-36)
				gridW := (pw - 44 - 20) * 0.56
				detailW := pw - 44 - 20 - gridW
				ui.Row(c).Width(pw).Height(bodyH).Padding(18, 22).Gap(20).AlignItems(ui.Start).Children(func() {
					a.reserveMonthGrid(c, gridW, innerH, todayStr, byDay)
					a.reserveDayDetail(c, detailW, innerH, byDay, datedDays, undated)
				})
			} else {
				ui.Scroll(c.Key("rcal-narrow-scroll")).Width(pw).Height(bodyH).TrackScroll(a.scroll("reserve-cal-day")).Children(func() {
					ui.Column(c).Width(pw).Padding(14, 18, 18, 18).Gap(16).Children(func() {
						a.reserveMonthGrid(c, pw-36, 0, todayStr, byDay)
						a.reserveDayDetail(c, pw-36, 0, byDay, datedDays, undated)
					})
				})
			}
		})
	})
}

func (a *app) reserveMonthGrid(c *ui.Context, width, availH float32, todayStr string, byDay map[string][]reservation) {
	firstOfMonth := time.Date(a.reserveCalMonth.Year(), a.reserveCalMonth.Month(), 1, 0, 0, 0, 0, time.Local)
	startOffset := int(firstOfMonth.Weekday()) // Sunday = 0
	gridStart := firstOfMonth.AddDate(0, 0, -startOffset)
	daysInMonth := firstOfMonth.AddDate(0, 1, -1).Day()
	rows := (startOffset + daysInMonth + 6) / 7
	if rows < 5 {
		rows = 5
	}

	const gap = float32(6)
	cellW := (width - gap*6) / 7
	cellH := float32(68)
	if availH > 0 {
		maxCell := (availH - 28 - gap*float32(rows-1)) / float32(rows)
		cellH = min(72, max(48, maxCell))
	} else if rows >= 6 {
		cellH = 58
	}

	ui.Column(c.Key("rcal-grid")).Width(width).Shrink(0).Gap(8).Children(func() {
		weekdays := []string{"日", "一", "二", "三", "四", "五", "六"}
		ui.Row(c).Gap(gap).Children(func() {
			for i, wd := range weekdays {
				ui.Text(c.Key(fmt.Sprint("wd", i)), wd).Width(cellW).TextAlign(ui.Center).
					FontSize(12).FontWeight(700).TextColor(colorFaint)
			}
		})
		for row := range rows {
			ui.Row(c.Key(fmt.Sprint("wrow", row))).Gap(gap).Children(func() {
				for col := range 7 {
					d := gridStart.AddDate(0, 0, row*7+col)
					key := d.Format("2006-01-02")
					inMonth := d.Month() == firstOfMonth.Month()
					isToday := key == todayStr
					selected := key == a.reserveCalSelected
					items := byDay[key]

					cell := ui.ButtonBase(c.Key("day-" + key)).Size(cellW, cellH).Radius(9).Padding(6, 6).
						Column().Justify(ui.SpaceBetween).Label(fmt.Sprintf("%d月%d日", int(d.Month()), d.Day()))
					hover := cell.Hovered()
					switch {
					case selected:
						cell.Background(rgba(229, 9, 20, 44)).Border(1.5, colorRed)
					case len(items) > 0:
						cell.Background(rgba(255, 255, 255, 14+14*b2f(hover))).Border(1, rgba(229, 9, 20, 95))
					case hover:
						cell.Background(rgba(255, 255, 255, 16))
					default:
						cell.Background(rgba(255, 255, 255, map[bool]float32{true: 7, false: 3}[inMonth]))
					}
					cell.Children(func() {
						ui.Row(c).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							numCol := colorWhite
							if !inMonth {
								numCol = rgba(110, 110, 118, 255)
							}
							if isToday {
								numCol = rgba(255, 110, 118, 255)
							}
							ui.Textf(c, "%d", d.Day()).FontSize(13).FontWeight(map[bool]int{true: 800, false: 600}[isToday || selected || len(items) > 0]).
								TextColor(numCol).SingleLine()
							if len(items) > 0 {
								ui.Textf(c, "%d部", len(items)).FontSize(10).FontWeight(700).Padding(1, 5).Radius(6).
									Background(colorRed).TextColor(colorWhite).SingleLine()
							} else if isToday {
								ui.Text(c, "今").FontSize(10).FontWeight(700).TextColor(rgba(255, 110, 118, 255)).SingleLine()
							}
						})
						if len(items) > 0 {
							ui.Text(c, items[0].Series.Title).FontSize(10).TextColor(rgba(230, 230, 235, 255)).SingleLine()
						}
					})
					if cell.Clicked() {
						a.reserveCalSelected = key
						a.scroll("reserve-cal-day").Y = 0
						if !inMonth {
							a.reserveCalMonth = time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.Local)
						}
					}
				}
			})
		}
	})
}

func (a *app) reserveDayDetail(c *ui.Context, width, height float32, byDay map[string][]reservation, datedDays []string, undated []reservation) {
	col := ui.Column(c.Key("rcal-detail")).Width(width).Shrink(0).Radius(12).Clip().Padding(14).Gap(12).
		Background(rgba(255, 255, 255, 7)).Border(1, rgba(255, 255, 255, 18))
	if height > 0 {
		col.Height(height)
	}
	col.Children(func() {
		dayTitle := a.reserveCalSelected
		if parsed, err := time.ParseInLocation("2006-01-02", a.reserveCalSelected, time.Local); err == nil {
			weekdays := []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
			dayTitle = fmt.Sprintf("%d月%d日 %s", int(parsed.Month()), parsed.Day(), weekdays[parsed.Weekday()])
		}
		items := byDay[a.reserveCalSelected]
		ui.Row(c).Height(26).Shrink(0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, dayTitle).FontSize(16).FontWeight(800)
			if len(items) > 0 {
				ui.Textf(c, "%d 部预约", len(items)).FontSize(12).FontWeight(600).TextColor(rgba(255, 150, 155, 255))
			}
		})

		renderContent := func() {
			ui.Column(c).Gap(10).Padding(0, 4, 8, 0).Children(func() {
				if len(items) == 0 {
					ui.Column(c).Padding(24, 8).Center().Gap(10).Children(func() {
						ui.Text(c, "这一天暂无预约剧集").FontSize(13).TextColor(colorMuted)
						if len(datedDays) > 0 {
							ui.Text(c, "快速跳转到有预约的日期：").FontSize(11).TextColor(colorFaint)
							ui.Row(c).Wrap().Justify(ui.Center).Gap(6).Children(func() {
								for _, dk := range firstN(datedDays, 8) {
									lbl := dk
									if pt, err := time.ParseInLocation("2006-01-02", dk, time.Local); err == nil {
										lbl = fmt.Sprintf("%d/%d (%d部)", int(pt.Month()), pt.Day(), len(byDay[dk]))
									}
									if nativeActionButton(c, "jump-"+dk, nil, lbl, false).Clicked() {
										a.reserveCalSelected = dk
										a.scroll("reserve-cal-day").Y = 0
										if pt, err := time.ParseInLocation("2006-01-02", dk, time.Local); err == nil {
											a.reserveCalMonth = time.Date(pt.Year(), pt.Month(), 1, 0, 0, 0, 0, time.Local)
										}
									}
								}
							})
						}
					})
				} else {
					for _, r := range items {
						a.reserveCalendarEntry(c, r)
					}
				}

				if len(undated) > 0 {
					ui.Textf(c, "上线时间待定 (%d 部)", len(undated)).FontSize(12).FontWeight(700).
						TextColor(colorMuted).Margin(10, 0, 0, 0)
					for _, r := range undated {
						a.reserveCalendarEntry(c, r)
					}
				}
			})
		}

		if height > 0 {
			scrollH := max(120, height-28-26-12)
			ui.Scroll(c.Key("rcal-day-scroll")).Height(scrollH).TrackScroll(a.scroll("reserve-cal-day")).Children(renderContent)
		} else {
			renderContent()
		}
	})
}

func (a *app) reserveCalendarEntry(c *ui.Context, r reservation) {
	id := r.Series.ID
	row := ui.Row(c.Key("rcal-item-" + id)).Padding(10).Radius(10).Gap(10).AlignItems(ui.Center).Cursor(ui.CursorPointer)
	row.Background(rgba(255, 255, 255, 10+12*b2f(row.Hovered())))
	if row.Clicked() {
		a.reserveCalOpen = false
		a.openReserved(id)
	}
	row.Children(func() {
		ui.Box(c).Size(44, 58).Shrink(0).Radius(6).Clip().Background(colorCard).Children(func() {
			pic := a.images.Get(c, r.Series.Cover, imgSmall, true)
			if pic.Img == nil || pic.Fade < 1 {
				posterFallback(c, r.Series.Title, pic.Failed)
			}
			if pic.Img != nil {
				ui.Image(c, pic.Img).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover).Opacity(pic.Fade)
			}
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
			ui.Text(c, r.Series.Title).FontSize(14).FontWeight(700).SingleLine()
			sub := formatReleaseTime(r.PublishAt, r.ReleaseNote)
			if r.Released {
				sub = "已上线 · 点击立即观看"
			} else if !r.PublishAt.IsZero() {
				sub = r.PublishAt.Local().Format("15:04") + " 上线"
				if r.ReserveHeat != "" {
					sub += " · " + r.ReserveHeat
				}
			}
			ui.Text(c, sub).FontSize(11).TextColor(map[bool]ui.Color{true: rgba(120, 230, 150, 255), false: rgba(255, 170, 175, 255)}[r.Released]).SingleLine()
		})
		actionLabel := "详情"
		if r.Released {
			actionLabel = "观看"
		}
		if nativeActionButton(c, "rcal-act-"+id, nil, actionLabel, false).Clicked() {
			a.reserveCalOpen = false
			a.openReserved(id)
		}
	})
}
