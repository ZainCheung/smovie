package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

// listed is a series the user keeps in My List.
type listed struct {
	Series hongguo.Series `json:"series"`
	Added  time.Time      `json:"added"`
}

func myListPath() string { return filepath.Join(configDir(), "mylist.json") }

func loadMyList() []listed {
	data, err := os.ReadFile(myListPath())
	if err != nil {
		return nil
	}
	var list []listed
	_ = json.Unmarshal(data, &list)
	return list
}

var (
	myListMu  sync.Mutex
	myListGen int
)

// saveMyList writes the list on another goroutine; call on the main thread
// with a copy the caller no longer changes.
func saveMyList(list []listed) {
	myListMu.Lock()
	myListGen++
	gen := myListGen
	myListMu.Unlock()
	go func() {
		data, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			return
		}
		myListMu.Lock()
		defer myListMu.Unlock()
		if gen != myListGen {
			return
		}
		p := myListPath()
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if os.WriteFile(p+".tmp", data, 0o644) == nil {
			_ = os.Rename(p+".tmp", p)
		}
	}()
}

func (a *app) inMyListOnly(id string) bool {
	for _, l := range a.myList {
		if l.Series.ID == id {
			return true
		}
	}
	return false
}

// followedAlbumOf returns the index in a.albums of the followed collection
// containing seriesID, or -1 if none.
func (a *app) followedAlbumOf(seriesID string) int {
	for i, f := range a.albums {
		if hasSeason(f.Seasons, seriesID) {
			return i
		}
	}
	for _, d := range []*hongguo.Detail{a.detail, a.details, a.episodeCache[seriesID]} {
		if d != nil && d.ID == seriesID && d.AlbumID != "" {
			if i := a.followIndex(d.AlbumID); i >= 0 {
				return i
			}
		}
	}
	return -1
}

// inMyList reports whether the series is in My List directly or through a
// followed collection.
func (a *app) inMyList(id string) bool {
	return a.inMyListOnly(id) || a.followedAlbumOf(id) >= 0
}

// toggleMyList adds the series to the front of My List, or removes it (and
// unfollows its collection when the series was covered by one).
func (a *app) toggleMyList(c *ui.Context, s hongguo.Series) {
	inList := a.inMyListOnly(s.ID)
	albumIdx := a.followedAlbumOf(s.ID)
	if inList || albumIdx >= 0 {
		if inList {
			var out []listed
			for _, l := range a.myList {
				if l.Series.ID != s.ID {
					out = append(out, l)
				}
			}
			a.myList = out
			saveMyList(append([]listed(nil), a.myList...))
		}
		if albumIdx >= 0 {
			a.albums = append(a.albums[:albumIdx:albumIdx], a.albums[albumIdx+1:]...)
			a.saveFollowed()
		}
		if c != nil {
			if albumIdx >= 0 && !inList {
				c.Toast("已取消订阅合集")
			} else {
				c.Toast("已从我的片单移除")
			}
		} else {
			if albumIdx >= 0 && !inList {
				a.pendingToast = "已取消订阅合集"
			} else {
				a.pendingToast = "已从我的片单移除"
			}
		}
		return
	}
	a.myList = append([]listed{{Series: s, Added: time.Now()}}, a.myList...)
	if c != nil {
		c.Toast("已加入我的片单")
	} else {
		a.pendingToast = "已加入我的片单"
	}
	saveMyList(append([]listed(nil), a.myList...))
}

func (a *app) myListSeries() []hongguo.Series {
	out := make([]hongguo.Series, len(a.myList))
	for i, l := range a.myList {
		out[i] = l.Series
	}
	return out
}

// myListButton is the round ＋ / ✓ button adding a series to My List.
func (a *app) myListButton(c *ui.Context, key string, s hongguo.Series, size float32) {
	in := a.inMyList(s.ID)
	label := map[bool]string{true: "从我的片单移除", false: "加入我的片单"}[in]
	b := ui.ButtonBase(c.Key(key)).Size(size, size).Radius(size / 2).Center().Label(label).Tooltip(label)
	b.Background(rgba(42, 42, 42, 200+40*b2f(b.Hovered()))).Border(2, withAlpha(colorWhite, uint8(150+100*b2f(b.Hovered()))))
	ico := iconPlus
	if in {
		ico = iconCheck
	}
	b.Children(func() { ui.Icon(c, ico).Size(size*0.5, size*0.5).TextColor(colorWhite) })
	if b.Clicked() {
		a.toggleMyList(c, s)
	}
}

// myListPage shows My List as a grid, together with local reservations and
// followed collections.
func (a *app) myListPage(c *ui.Context) {
	ui.Column(c).Gap(18).Padding(navHeight+28, pagePad, 56, pagePad).Children(func() {
		ui.Row(c).AlignItems(ui.End).Gap(12).Children(func() {
			ui.Text(c, "我的片单").FontSize(28).FontWeight(800)
			if n := len(a.myList); n > 0 {
				ui.Textf(c, "共 %d 部", n).FontSize(13).TextColor(colorFaint)
			}
		})
		w, _ := c.Size()
		cols := max(2, int((w-2*pagePad+14)/(cardW+14)))
		cw := float32(math.Floor(float64((w-2*pagePad-14*float32(cols-1))/float32(cols)))) - 0.5
		a.reservationRow(c, cw)
		a.albumRow(c, cw)
		if len(a.myList) == 0 && (len(a.albums) > 0 || len(a.reservations) > 0) {
			return
		}
		if len(a.myList) == 0 {
			ui.Column(c).Padding(100, 0).Center().Gap(14).Children(func() {
				ui.Icon(c, iconPlus).Size(44, 44).TextColor(colorFaint)
				ui.Text(c, "片单还是空的").FontSize(16).TextColor(colorMuted)
				ui.Text(c, "在剧集详情里点 ＋ 收藏想看的剧，或在即将上线里预约新剧").FontSize(13).TextColor(colorFaint)
			})
			return
		}
		a.seriesGrid(c, a.myListSeries())
	})
}

// reservationRow shows locally monitored upcoming dramas sorted chronologically
// by release time, with an update-calendar button opening the monthly view.
func (a *app) reservationRow(c *ui.Context, cw float32) {
	if len(a.reservations) == 0 {
		return
	}
	ordered := orderReservationsByRelease(a.reservations)
	releasedCnt, waitingCnt := 0, 0
	for _, r := range ordered {
		if r.Released {
			releasedCnt++
		} else {
			waitingCnt++
		}
	}
	ui.Column(c.Key("reservations")).Gap(10).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			ui.Text(c, "我的预约").FontSize(18).FontWeight(700)
			ui.Textf(c, "%d 部 · 按上线时间排序", len(ordered)).FontSize(12).TextColor(colorFaint)
			if releasedCnt > 0 {
				ui.Textf(c, "%d 部已上线", releasedCnt).FontSize(11).FontWeight(700).Padding(2, 8).Radius(10).
					Background(colorRed).TextColor(colorWhite)
			}
			ui.Spacer(c)
			if nativeActionButton(c, "open-reserve-cal", iconCalendar, "更新日历", false).Clicked() {
				a.openReserveCalendar()
			}
			if waitingCnt > 0 {
				label := "检查上线"
				if a.reserveChecking {
					label = "检查中…"
				}
				btn := nativeActionButton(c, "check-reserves", iconRefresh, label, false).Disabled(a.reserveChecking)
				if btn.Clicked() {
					a.checkReservations(true)
				}
			}
			if linkButton(c, "more-upcoming", "去发现新剧").Clicked() {
				a.go_("upcoming")
				a.scroll("upcoming").Y = 0
			}
		})
		ui.Row(c).Wrap().GapX(14).GapY(22).Padding(8, 0).Children(func() {
			for _, r := range ordered {
				id := r.Series.ID
				note := formatReleaseTime(r.PublishAt, r.ReleaseNote)
				if r.Released {
					note = "已上线 · 点击立即观看"
				}
				s := r.Series
				s.EpisodeLabel = ""
				ui.Box(c).Key("res-" + id).Children(func() {
					a.posterCard(c, s, cw, note, &cardExtra{
						open:        func() { a.openReserved(id) },
						remove:      func() { a.removeReservation(c, id) },
						removeLabel: "取消预约",
					})
					if r.Released {
						badge := "已上线"
						if !r.Seen {
							badge = "刚上线"
						}
						ui.Text(c, badge).Absolute().Left(8).Top(8).FontSize(11).FontWeight(800).Padding(3, 8).Radius(4).
							Background(colorRed).TextColor(colorWhite)
					} else {
						ui.Text(c, "已预约").Absolute().Left(8).Top(8).FontSize(11).FontWeight(700).Padding(3, 8).Radius(4).
							Background(rgba(0, 0, 0, 185)).TextColor(colorWhite)
					}
				})
			}
		})
	})
}
