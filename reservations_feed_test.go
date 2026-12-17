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
