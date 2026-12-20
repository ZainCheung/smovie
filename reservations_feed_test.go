package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

func TestReservationMonitorReleaseAndDesktopNotification(t *testing.T) {
	oldCheck := checkSeriesRelease
	oldNotify := sendDesktopNotification
	oldClock := reservationClock
	oldFetchEp := fetchEpisodes
	oldResolve := resolvePlay
	t.Cleanup(func() {
		checkSeriesRelease = oldCheck
		sendDesktopNotification = oldNotify
		reservationClock = oldClock
		fetchEpisodes = oldFetchEp
		resolvePlay = oldResolve
	})
	resolvePlay = func(ctx context.Context, vid string, maxPx int) (*hongguo.PlayInfo, error) {
		return nil, context.Canceled
	}

	now := time.Date(2026, 12, 18, 23, 50, 0, 0, time.Local)
	reservationClock = func() time.Time { return now }

	// Verify adaptive polling interval: 15m normally, 3m around PublishAt.
	imminent := reservation{
		PublishAt:   now.Add(15 * time.Minute),
		LastChecked: now.Add(-4 * time.Minute),
	}
	if !imminent.shouldCheck(now) {
		t.Fatal("expected imminent reservation to be checked after 4m")
	}
	far := reservation{
		PublishAt:   now.Add(48 * time.Hour),
		LastChecked: now.Add(-4 * time.Minute),
	}
	if far.shouldCheck(now) {
		t.Fatal("expected far-out reservation not to be re-checked after 4m")
	}

	a := newTestUIApp(t)
	t.Cleanup(func() {
		reserveWG.Wait()
		time.Sleep(30 * time.Millisecond)
	})
	s := hongguo.Series{ID: "7712851906116193305", Title: "万妖图录传第十六季", Intro: "即将上线"}
	a.toggleReserve(nil, s, now.Add(20*time.Minute), "预计12月19日上线", "634.7万人预约")
	if !a.isReserved(s.ID) {
		t.Fatal("expected series to be reserved")
	}
	// Persistence check.
	reserveWG.Wait()
	if saved := loadReservations(); len(saved) != 1 || saved[0].Series.ID != s.ID {
		t.Fatalf("expected persisted reservation, got %+v", saved)
	}

	var mu sync.Mutex
	var gotNotifID, gotNotifTitle string
	sendDesktopNotification = func(id, title, body string) {
		mu.Lock()
		gotNotifID, gotNotifTitle = id, title
		mu.Unlock()
	}

	// First check: still unreleased.
	checkSeriesRelease = func(ctx context.Context, seriesID string) (*hongguo.Detail, bool, error) {
		return nil, false, nil
	}
	a.checkReservations(true)
	waitUntil(t, a, func() bool { return !a.reserveChecking })
	if a.reservations[0].Released {
		t.Fatal("should remain unreleased")
	}
	if a.unseenReleasedCount() != 0 {
		t.Fatalf("expected 0 unseen released, got %d", a.unseenReleasedCount())
	}

	// Second check: released!
	releasedDetail := &hongguo.Detail{
		Series: hongguo.Series{ID: s.ID, Title: s.Title, EpisodeCount: 80, EpisodeLabel: "全80集"},
		VIDs:   []string{"900001", "900002"},
	}
	checkSeriesRelease = func(ctx context.Context, seriesID string) (*hongguo.Detail, bool, error) {
		return releasedDetail, true, nil
	}
	fetchEpisodes = func(ctx context.Context, seriesID string) (*hongguo.Detail, error) {
		return releasedDetail, nil
	}
	a.checkReservations(true)
	waitUntil(t, a, func() bool { return !a.reserveChecking })

	if !a.reservations[0].Released || a.unseenReleasedCount() != 1 {
		t.Fatalf("expected reservation to flip released & unseen, got %+v", a.reservations[0])
	}
	if a.pendingNotice == nil || a.pendingNotice.action != "立即观看" {
		t.Fatalf("expected actionable release toast, got %+v", a.pendingNotice)
	}
	mu.Lock()
	nid, ntitle := gotNotifID, gotNotifTitle
	mu.Unlock()
	if nid != reserveNotifyPrefix+s.ID || ntitle == "" {
		t.Fatalf("expected desktop notification for %s, got id=%q title=%q", s.ID, nid, ntitle)
	}

	// Clicking the desktop notification clears unseen badge and opens watch page.
	a.handleNotificationClick(reserveNotifyPrefix + s.ID)
	if a.unseenReleasedCount() != 0 {
		t.Fatalf("expected unseen count cleared after notification click, got %d", a.unseenReleasedCount())
	}
	if a.page != "watch" || a.series == nil || a.series.ID != s.ID {
		t.Fatalf("expected watch page opened for %s, got page=%q series=%+v", s.ID, a.page, a.series)
	}
}

func TestUpcomingPageDetailsReservationAndMyListBadge(t *testing.T) {
	oldNewRel := fetchNewReleases
	oldSubRank := fetchSubscribeRank
	oldFetchEp := fetchEpisodes
	t.Cleanup(func() {
		reserveWG.Wait()
		fetchNewReleases = oldNewRel
		fetchSubscribeRank = oldSubRank
		fetchEpisodes = oldFetchEp
	})

	pubAt := time.Date(2026, 12, 19, 0, 10, 0, 0, time.Local)
	upcomingSeries := hongguo.Series{
		ID:    "7712851906116193305",
		Title: "万妖图录传第十六季",
		Intro: "姜月初踏入万象天境",
		Tags:  []string{"玄幻仙侠", "剧情"},
	}
	fetchNewReleases = func(ctx context.Context, date, cursor string) (*hongguo.NewReleasePage, error) {
		if date == "" {
			return &hongguo.NewReleasePage{
				Date:  "20261218",
				Dates: []string{"20261218", "20261219"},
			}, nil
		}
		return &hongguo.NewReleasePage{
			Date:  date,
			Dates: []string{"20261218", "20261219"},
			Items: []hongguo.NewReleaseItem{{
				Series:      upcomingSeries,
				Online:      false,
				PublishAt:   pubAt,
				ReserveHeat: "634.7万人预约",
				Note:        "预计12月19日上线",
			}},
		}, nil
	}
	fetchSubscribeRank = func(ctx context.Context, content, cursor string) (*hongguo.SubscribeRankPage, error) {
		return &hongguo.SubscribeRankPage{
			Content: content,
			Items: []hongguo.SubscribeRankItem{{
				Series:   upcomingSeries,
				Position: 1,
				Expect:   "1226万期待",
			}},
		}, nil
	}
	fetchEpisodes = func(ctx context.Context, seriesID string) (*hongguo.Detail, error) {
		return nil, hongguo.ErrNotReleased
	}

	a := newTestUIApp(t)
	t.Cleanup(func() { reserveWG.Wait() })
	a.page = "upcoming"
	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			ui.Scroll(c.Key(a.page)).Fill().Children(func() {
				switch a.page {
				case "upcoming":
					a.upcomingPage(c)
				case "mylist":
					a.myListPage(c)
				}
			})
			a.navBar(c, 0)
			a.detailsDialog(c)
		})
	}, 1280, 900)

	tt.Frame()
	waitUntil(t, a, func() bool {
		return a.calendarBootstrapped && len(a.calendarFeedOf("20261219").items) > 0
	})
	tt.Frame()

	for _, want := range []string{"即将上线", "上新日历", "官方预约榜", "万妖图录传第十六季", "预约"} {
		if !tt.HasText(want) {
			t.Fatalf("missing %q on upcoming page, texts=%v", want, tt.Texts())
		}
	}

	// Clicking reserve button adds to local reservations.
	if err := tt.Click("预约上架提醒"); err != nil {
		t.Fatalf("click reserve button: %v", err)
	}
	tt.Frame()
	if !a.isReserved(upcomingSeries.ID) {
		t.Fatal("expected drama to be reserved after clicking button")
	}

	// Opening details dialog shows reservation monitor card instead of episode error.
	a.showUpcomingDetails(upcomingSeries, pubAt, "预计12月19日上线", "634.7万人预约")
	tt.Frame()
	if !tt.HasText("已开启本地上架监控") {
		t.Fatalf("expected reservation monitor card in details dialog, texts=%v", tt.Texts())
	}

	// My List renders the "我的预约" section.
	a.detailsOpen = false
	a.page = "mylist"
	tt.Frame()
	if !tt.HasText("我的预约") || !tt.HasText("万妖图录传第十六季") {
		t.Fatalf("expected reservation section in myListPage, texts=%v", tt.Texts())
	}
}

func TestFeedPageKeyboardNavigationAndOpenFull(t *testing.T) {
	oldDiscover := fetchDiscoverFeed
	oldFetchEp := fetchEpisodes
	oldResolve := resolvePlay
	t.Cleanup(func() {
		fetchDiscoverFeed = oldDiscover
		fetchEpisodes = oldFetchEp
		resolvePlay = oldResolve
	})
	resolvePlay = func(ctx context.Context, vid string, maxPx int) (*hongguo.PlayInfo, error) {
		return nil, context.Canceled
	}

	s1 := hongguo.Series{ID: "7700000001", Title: "第一部推荐短剧", EpisodeCount: 80, EpisodeLabel: "全80集", Intro: "第一部简介"}
	s2 := hongguo.Series{ID: "7700000002", Title: "第二部推荐短剧", EpisodeCount: 60, EpisodeLabel: "全60集", Intro: "第二部简介"}
	fetchDiscoverFeed = func(ctx context.Context, channel, cursor string) (*hongguo.DiscoverPage, error) {
		return &hongguo.DiscoverPage{
			Channel: channel,
			Items:   []hongguo.Series{s1, s2},
			HasMore: false,
		}, nil
	}
	fetchEpisodes = func(ctx context.Context, seriesID string) (*hongguo.Detail, error) {
		if seriesID == s1.ID {
			return &hongguo.Detail{Series: s1, VIDs: []string{"10001", "10002"}}, nil
		}
		return &hongguo.Detail{Series: s2, VIDs: []string{"20001", "20002"}}, nil
	}

	a := newTestUIApp(t)
	t.Cleanup(func() {
		a.cancelFeedTimers()
		time.Sleep(30 * time.Millisecond)
	})
	a.go_("feed")
	waitUntil(t, a, func() bool {
		return len(a.currentFeedStream().items) == 2 && a.detail != nil && a.detail.ID == s1.ID
	})

	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			if a.page == "feed" {
				a.feedPage(c)
			}
			a.navBar(c, 0)
		})
	}, 1280, 820)
	tt.Frame()

	if !tt.HasText("第一部推荐短剧") || !tt.HasText("1 / 2") {
		t.Fatalf("expected first feed drama shown, texts=%v", tt.Texts())
	}

	// Press Down arrow to switch to the second drama.
	tt.KeyDown(ui.KeyDown)
	tt.Frame()
	a.runOnUI(func() {
		if a.currentFeedStream().index != 1 {
			t.Fatalf("expected feed index 1 after Down key, got %d", a.currentFeedStream().index)
		}
	})
	if !tt.HasText("第二部推荐短剧") || !tt.HasText("2 / 2") {
		t.Fatalf("expected second feed drama shown, texts=%v", tt.Texts())
	}

	// Wait for debounce to resolve episode 1 of s2.
	waitUntil(t, a, func() bool {
		return a.detail != nil && a.detail.ID == s2.ID
	})

	// Press Up arrow to switch back to s1.
	tt.KeyDown(ui.KeyUp)
	tt.Frame()
	a.runOnUI(func() {
		if a.currentFeedStream().index != 0 {
			t.Fatalf("expected feed index 0 after Up key, got %d", a.currentFeedStream().index)
		}
	})

	// Full-screen toggle works in feed mode and updates server feed metadata.
	a.fullScreen("toggle")
	a.runOnUI(func() {
		if !a.playerFull {
			t.Fatal("expected fullScreen toggle to enter fullscreen in feed mode")
		}
		if a.server.feed.Title != s1.Title || !a.server.feed.Active {
			t.Fatalf("expected server feed metadata synced for %q, got %+v", s1.Title, a.server.feed)
		}
	})
	// Toggle my list from paused feed card updates InMyList in metadata.
	a.feedActionFromPlayer("toggle_list", "")
	a.runOnUI(func() {
		if !a.inMyList(s1.ID) || !a.server.feed.InMyList {
			t.Fatalf("expected feed toggle_list to add series and sync metadata, inList=%v meta=%+v", a.inMyList(s1.ID), a.server.feed)
		}
	})
	a.fullScreen("off")
	a.runOnUI(func() {
		if a.playerFull {
			t.Fatal("expected fullScreen off to exit fullscreen in feed mode")
		}
	})

	// Press Enter to transition smoothly to full watch page.
	tt.KeyDown(ui.KeyEnter)
	tt.Frame()
	a.runOnUI(func() {
		if a.page != "watch" || a.backTo != "feed" {
			t.Fatalf("expected Enter to open full watch page with backTo=feed, got page=%q backTo=%q", a.page, a.backTo)
		}
	})
}

func TestSeasonsPanelOrderDescendingWithUpcomingFirst(t *testing.T) {
	a := newTestUIApp(t)
	t.Cleanup(func() { reserveWG.Wait() })
	list := []hongguo.Season{
		{Series: hongguo.Series{ID: "77100001", Title: "符仙人第一季", EpisodeCount: 60, EpisodeLabel: "全60集"}, Index: 1},
		{Series: hongguo.Series{ID: "77100002", Title: "符仙人第二季", EpisodeCount: 60, EpisodeLabel: "全60集"}, Index: 2},
		{Series: hongguo.Series{ID: "77100003", Title: "符仙人第三季", EpisodeCount: 0, EpisodeLabel: ""}, Index: 3, Upcoming: true},
	}
	l := &loaded[[]hongguo.Season]{value: &list}
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Scroll(c).Fill().Children(func() { a.seasonsPanel(c, l, 380) })
	}, 420, 600)
	tt.Frame()

	r3, ok3 := tt.Find("第3季 符仙人第三季")
	r2, ok2 := tt.Find("第2季 符仙人第二季")
	r1, ok1 := tt.Find("第1季 符仙人第一季")
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("missing season rows: ok1=%v ok2=%v ok3=%v texts=%v", ok1, ok2, ok3, tt.Texts())
	}
	if !(r3.Y < r2.Y && r2.Y < r1.Y) {
		t.Fatalf("expected order upcoming(3) -> 2 -> 1, got y3=%.1f y2=%.1f y1=%.1f", r3.Y, r2.Y, r1.Y)
	}
	if !tt.HasText("预约") {
		t.Fatalf("expected reserve button for upcoming season, texts=%v", tt.Texts())
	}
}

func TestHomeContinueTabsAndSeparateFeedHistory(t *testing.T) {
	oldResolve := resolvePlay
	t.Cleanup(func() { resolvePlay = oldResolve })
	resolvePlay = func(ctx context.Context, vid string, maxPx int) (*hongguo.PlayInfo, error) {
		return nil, context.Canceled
	}

	a := newTestUIApp(t)
	t.Cleanup(func() {
		a.cancelFeedTimers()
		time.Sleep(30 * time.Millisecond)
	})

	listedSeries := hongguo.Series{ID: "880001", Title: "片单在追剧", EpisodeCount: 80}
	unlistedSeries := hongguo.Series{ID: "880002", Title: "普通路过剧", EpisodeCount: 60}
	feedSeries := hongguo.Series{ID: "880003", Title: "抖音刷到的剧", EpisodeCount: 90}

	a.myList = []listed{{Series: listedSeries, Added: time.Now()}}
	a.history = []watched{
		{Series: unlistedSeries, Episode: 1, Total: 60, Updated: time.Now()},
		{Series: listedSeries, Episode: 5, Total: 80, Updated: time.Now().Add(-time.Minute)},
	}

	// Playing inside feed mode writes ONLY to feedHistory, never polluting normal history.
	a.page = "feed"
	a.detail = &hongguo.Detail{Series: feedSeries, VIDs: []string{"50001", "50002"}}
	a.play(0)
	if len(a.feedHistory) != 1 || a.feedHistory[0].Series.ID != feedSeries.ID {
		t.Fatalf("expected feed play recorded in feedHistory, got %+v", a.feedHistory)
	}
	for _, w := range a.history {
		if w.Series.ID == feedSeries.ID {
			t.Fatal("feed playback must not pollute normal watch history")
		}
	}

	// Home continueRow defaults to "片单在追" (only listedSeries shown).
	a.page = "home"
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Scroll(c).Fill().Children(func() { a.continueRow(c) })
	}, 1280, 500)
	tt.Frame()
	if !tt.HasText("片单在追") || !tt.HasText("全部观看") || !tt.HasText("刷剧记录") {
		t.Fatalf("expected continue tabs on home page, texts=%v", tt.Texts())
	}
	if !tt.HasText("片单在追剧") || tt.HasText("普通路过剧") || tt.HasText("抖音刷到的剧") {
		t.Fatalf("expected default tab to show only My List series, texts=%v", tt.Texts())
	}

	// Switching to "全部观看" shows unlisted normal history too, still without feed history.
	if err := tt.Click("全部观看"); err != nil {
		t.Fatalf("click 全部观看: %v", err)
	}
	tt.Frame()
	if !tt.HasText("普通路过剧") || tt.HasText("抖音刷到的剧") {
		t.Fatalf("expected 全部观看 to show normal history without feed history, texts=%v", tt.Texts())
	}

	// Switching to "刷剧记录" shows isolated feed history.
	if err := tt.Click("刷剧记录"); err != nil {
		t.Fatalf("click 刷剧记录: %v", err)
	}
	tt.Frame()
	if !tt.HasText("抖音刷到的剧") || tt.HasText("片单在追剧") {
		t.Fatalf("expected 刷剧记录 to show feed history only, texts=%v", tt.Texts())
	}
}

func TestReservationsSortedByReleaseAndCalendarView(t *testing.T) {
	oldClock := reservationClock
	t.Cleanup(func() { reservationClock = oldClock })
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	reservationClock = func() time.Time { return now }

	a := newTestUIApp(t)
	t.Cleanup(func() { reserveWG.Wait() })

	later := reservation{
		Series:    hongguo.Series{ID: "990001", Title: "较晚新剧"},
		PublishAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.Local),
		Added:     now.Add(-2 * time.Hour),
	}
	sooner := reservation{
		Series:    hongguo.Series{ID: "990002", Title: "明天新剧"},
		PublishAt: time.Date(2026, 12, 19, 0, 10, 0, 0, time.Local),
		Added:     now.Add(-time.Hour),
	}
	undated := reservation{
		Series: hongguo.Series{ID: "990003", Title: "待定新剧"},
		Added:  now.Add(-3 * time.Hour),
	}
	a.reservations = []reservation{undated, later, sooner}

	ordered := orderReservationsByRelease(a.reservations)
	if ordered[0].Series.ID != "990002" || ordered[1].Series.ID != "990001" || ordered[2].Series.ID != "990003" {
		t.Fatalf("expected chronological order (sooner -> later -> undated), got %+v", ordered)
	}

	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			ui.Scroll(c).Fill().Children(func() { a.myListPage(c) })
			a.reserveCalendarDialog(c)
		})
	}, 1280, 900)
	tt.Frame()

	rSoon, ok1 := tt.Find("明天新剧")
	rLate, ok2 := tt.Find("较晚新剧")
	rTBD, ok3 := tt.Find("待定新剧")
	if !ok1 || !ok2 || !ok3 || !(rSoon.X < rLate.X && rLate.X < rTBD.X) {
		t.Fatalf("expected cards sorted left-to-right by release time, ok=%v/%v/%v rects=%+v/%+v/%+v",
			ok1, ok2, ok3, rSoon, rLate, rTBD)
	}

	// Click "更新日历" to open monthly calendar dialog.
	if err := tt.Click("更新日历"); err != nil {
		t.Fatalf("click 更新日历: %v", err)
	}
	tt.Frame()
	if !a.reserveCalOpen || a.reserveCalSelected != "2026-12-19" {
		t.Fatalf("expected calendar opened on earliest upcoming date 2026-12-19, open=%v selected=%q",
			a.reserveCalOpen, a.reserveCalSelected)
	}
	if !tt.HasText("预约更新日历") || !tt.HasText("2026年12月") || !tt.HasText("上线时间待定 (1 部)") {
		t.Fatalf("expected monthly calendar UI, texts=%v", tt.Texts())
	}

	// Clicking Dec 22 switches the day schedule panel to 较晚新剧.
	if err := tt.Click("12月22日"); err != nil {
		t.Fatalf("click 12月22日: %v", err)
	}
	tt.Frame()
	if a.reserveCalSelected != "2026-12-22" {
		t.Fatalf("expected selected date 2026-12-22, got %q", a.reserveCalSelected)
	}

	// Adding many undated items makes the right schedule pane scrollable (MaxY > 0)
	// instead of overflowing out of the dialog bounds.
	for i := 0; i < 10; i++ {
		a.reservations = append(a.reservations, reservation{
			Series: hongguo.Series{ID: "99100" + string(rune('0'+i)), Title: "待定剧" + string(rune('A'+i))},
			Added:  now,
		})
	}
	tt.Frame()
	if st := a.scroll("reserve-cal-day"); st.MaxY <= 0 {
		t.Fatalf("expected reserve calendar right list to be scrollable (MaxY > 0), got MaxY=%.1f", st.MaxY)
	}
}

func TestReservationCheckReplacementIDAndScheduleEnrichment(t *testing.T) {
	oldCheck := checkSeriesRelease
	oldProbe := probeReservation
	oldNotify := sendDesktopNotification
	oldClock := reservationClock
	t.Cleanup(func() {
		checkSeriesRelease = oldCheck
		probeReservation = oldProbe
		sendDesktopNotification = oldNotify
		reservationClock = oldClock
	})

	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.Local)
	reservationClock = func() time.Time { return now }

	a := newTestUIApp(t)
	t.Cleanup(func() {
		reserveWG.Wait()
		time.Sleep(30 * time.Millisecond)
	})

	const (
		oldWanYaoID = "7712851906116193305"
		newWanYaoID = "7719756167643155480"
		fuXianRenID = "7716813320824572952"
	)
	a.reservations = []reservation{
		{
			Series:      hongguo.Series{ID: oldWanYaoID, Title: "万妖图录传第十六季"},
			PublishAt:   time.Date(2026, 12, 19, 0, 10, 0, 0, time.Local),
			ReleaseNote: "预计12月19日上线",
			Added:       now.Add(-40 * time.Hour),
		},
		{
			Series: hongguo.Series{ID: fuXianRenID, Title: "符仙人：符道之祖第二十季"},
			Added:  now.Add(-39 * time.Hour),
		},
	}
	// Simulate user currently viewing the retired placeholder ID in details dialog.
	a.detailsOpen = true
	a.detailsOf = a.reservations[0].Series
	a.detailsUpcoming = true

	var mu sync.Mutex
	var gotNotifID string
	sendDesktopNotification = func(id, title, body string) {
		mu.Lock()
		gotNotifID = id
		mu.Unlock()
	}

	checkSeriesRelease = func(ctx context.Context, seriesID string) (*hongguo.Detail, bool, error) {
		if seriesID == oldWanYaoID {
			return nil, false, context.DeadlineExceeded // simulates retired ID failure (e.g. code 101001)
		}
		return nil, false, nil
	}
	dec29 := time.Date(2026, 12, 29, 0, 0, 0, 0, time.Local)
	probeReservation = func(ctx context.Context, seriesID, title string) (*hongguo.ReservationProbe, error) {
		switch seriesID {
		case oldWanYaoID:
			return &hongguo.ReservationProbe{
				Released: true,
				Detail: &hongguo.Detail{
					Series: hongguo.Series{
						ID:           newWanYaoID,
						Title:        "万妖图录传第十六季",
						EpisodeCount: 210,
						EpisodeLabel: "全210集",
					},
					VIDs: []string{"7719756167643155481", "7719756167643155482"},
				},
			}, nil
		case fuXianRenID:
			return &hongguo.ReservationProbe{
				PublishAt:   dec29,
				ReleaseNote: "预计12月29日上线",
				ReserveHeat: "42万人预约",
				Intro:       "张灵修飞升仙界",
			}, nil
		}
		return &hongguo.ReservationProbe{}, nil
	}

	a.checkReservations(true)
	waitUntil(t, a, func() bool { return !a.reserveChecking })

	// 1. Retired placeholder ID must migrate to new live ID and flip released.
	idxNew := a.reservationIndex(newWanYaoID)
	if idxNew < 0 || !a.reservations[idxNew].Released || a.reservations[idxNew].Series.EpisodeCount != 210 {
		t.Fatalf("expected 万妖图录传第十六季 migrated to %s and released, got %+v", newWanYaoID, a.reservations)
	}
	if a.reservationIndex(oldWanYaoID) >= 0 {
		t.Fatalf("old retired placeholder ID %s should be replaced", oldWanYaoID)
	}
	if a.detailsUpcoming || a.details == nil || a.details.ID != newWanYaoID {
		t.Fatalf("expected open details dialog refreshed to live series %s, upcoming=%v details=%+v", newWanYaoID, a.detailsUpcoming, a.details)
	}
	mu.Lock()
	nid := gotNotifID
	mu.Unlock()
	if nid != reserveNotifyPrefix+newWanYaoID {
		t.Fatalf("expected notification routed to new ID %s, got %q", newWanYaoID, nid)
	}

	// 2. Undated reservation must be enriched with schedule and render date without "00:00".
	idxFu := a.reservationIndex(fuXianRenID)
	if idxFu < 0 || a.reservations[idxFu].PublishAt.IsZero() || a.reservations[idxFu].ReleaseNote != "预计12月29日上线" {
		t.Fatalf("expected 符仙人 schedule enriched, got %+v", a.reservations)
	}
	if got := formatReleaseTime(dec29, "预计12月29日上线"); got != "12月29日上线" {
		t.Fatalf("expected midnight-only date formatted as 12月29日上线, got %q", got)
	}
	if got := formatReleaseTime(time.Date(2026, 12, 20, 0, 7, 0, 0, time.Local), ""); got != "明天 00:07 上线" {
		t.Fatalf("expected timed date to retain clock, got %q", got)
	}

	// 3. Calendar sync also handles replacement ID by exact title match when Online=true.
	a.reservations = append(a.reservations, reservation{
		Series: hongguo.Series{ID: "7700000000000000001", Title: "烛九阴第十一季"},
		Added:  now,
	})
	a.syncReservationsFromCalendar([]hongguo.NewReleaseItem{{
		Series: hongguo.Series{ID: "7799999999999999999", Title: "烛九阴第十一季", EpisodeCount: 80, EpisodeLabel: "全80集"},
		Online: true,
	}})
	if i := a.reservationIndex("7799999999999999999"); i < 0 || !a.reservations[i].Released {
		t.Fatalf("expected calendar sync to migrate replacement ID by title, got %+v", a.reservations)
	}
}

func TestFeedPlayErrorRetryReenterAndEmptyEpisodes(t *testing.T) {
	oldDiscover := fetchDiscoverFeed
	oldFetchEp := fetchEpisodes
	oldResolve := resolvePlay
	t.Cleanup(func() {
		fetchDiscoverFeed = oldDiscover
		fetchEpisodes = oldFetchEp
		resolvePlay = oldResolve
	})

	s1 := hongguo.Series{ID: "7691938290202577944", Title: "公路求生榜一第一季", EpisodeCount: 132, EpisodeLabel: "全132集"}
	s2 := hongguo.Series{ID: "7691938290202577999", Title: "空分集测试剧", EpisodeCount: 0}
	fetchDiscoverFeed = func(ctx context.Context, channel, cursor string) (*hongguo.DiscoverPage, error) {
		return &hongguo.DiscoverPage{
			Channel: channel,
			Items:   []hongguo.Series{s1, s2},
			HasMore: false,
		}, nil
	}
	fetchEpisodes = func(ctx context.Context, seriesID string) (*hongguo.Detail, error) {
		if seriesID == s2.ID {
			return &hongguo.Detail{Series: s2, VIDs: nil}, nil
		}
		return &hongguo.Detail{Series: s1, VIDs: []string{"7691941013878754329"}}, nil
	}

	var resolveCalls int
	var mu sync.Mutex
	failResolve := true
	resolvePlay = func(ctx context.Context, vid string, maxPx int) (*hongguo.PlayInfo, error) {
		mu.Lock()
		resolveCalls++
		shouldFail := failResolve
		mu.Unlock()
		if shouldFail {
			return nil, context.DeadlineExceeded
		}
		return nil, context.Canceled
	}

	a := newTestUIApp(t)
	a.lib = &library{dir: t.TempDir(), jobs: map[string]*job{}, quals: map[string][]int{}}
	a.lib.limit.Store(1 << 20)
	t.Cleanup(func() {
		a.cancelFeedTimers()
		time.Sleep(30 * time.Millisecond)
	})

	// 1. Entering feed when resolve fails must propagate the job error into feedMeta.
	a.go_("feed")
	waitUntil(t, a, func() bool {
		return a.job != nil && a.job.Finished() && a.server.feed.Err != ""
	})
	if a.server.feed.Err == "" {
		t.Fatal("expected feedMeta.Err to surface media job error instead of spinning forever")
	}

	// 2. Clicking retry while on the same series must bypass the same-series shortcut and re-resolve.
	mu.Lock()
	beforeRetry := resolveCalls
	mu.Unlock()
	a.feedActionFromPlayer("retry", "")
	waitUntil(t, a, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return resolveCalls > beforeRetry && a.job != nil && a.job.Finished()
	})

	// 3. Leaving and re-entering feed when previous job failed must also retry automatically.
	mu.Lock()
	beforeReenter := resolveCalls
	mu.Unlock()
	a.go_("home")
	a.go_("feed")
	waitUntil(t, a, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return resolveCalls > beforeReenter && a.job != nil && a.job.Finished()
	})

	// 4. Moving to a series with empty VIDs must set detailErr instead of stalling.
	a.feedStep(1)
	waitUntil(t, a, func() bool {
		return a.detailErr != "" && a.server.feed.Err == a.detailErr
	})
}

func TestTellPlayerPreservesFIFOOrder(t *testing.T) {
	a := newTestUIApp(t)
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	const total = 20
	a.playerEvalHook = func(script string) {
		if len(got)%2 == 0 {
			time.Sleep(2 * time.Millisecond)
		}
		mu.Lock()
		got = append(got, script)
		n := len(got)
		mu.Unlock()
		if n == total {
			close(done)
		}
	}

	for i := 0; i < total; i++ {
		a.tellPlayer("smovie.feedMeta", map[string]int{"seq": i})
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for tellPlayer FIFO queue, got %d/%d", len(got), total)
	}
	for i := 0; i < total; i++ {
		want := `window.smovie && smovie.feedMeta({"seq":` + string(rune('0'+i/10)) + string(rune('0'+i%10)) + `})`
		if i < 10 {
			want = `window.smovie && smovie.feedMeta({"seq":` + string(rune('0'+i)) + `})`
		}
		if got[i] != want {
			t.Fatalf("eval[%d] out of order: got %q, want %q", i, got[i], want)
		}
	}
}

func waitUntil(t *testing.T, a *app, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ok := false
		a.runOnUI(func() { ok = cond() })
		if ok {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for async condition")
}
