package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

func TestFollowedAlbumInMyList(t *testing.T) {
	configOverride = t.TempDir()
	a := newApp()
	a.history, a.myList = nil, nil
	a.images = newImageCache(func() {})
	seasons := []hongguo.Season{
		{Series: hongguo.Series{ID: "3000001", Title: "合集剧"}, Index: 1},
		{Series: hongguo.Series{ID: "3000002", Title: "合集剧第二季"}, Index: 2},
	}
	a.albums = []followed{{AlbumID: "9000001", Seasons: seasons, Seen: 1, Added: time.Now()}}
	// Known already: no load from the network.
	a.seasons["9000001"] = &loaded[[]hongguo.Season]{value: &seasons}
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Scroll(c).Fill().Children(func() { a.myListPage(c) })
	}, 1280, 900)
	tt.Frame()
	tt.Frame()
	for _, want := range []string{"订阅的合集", "合集剧", "新季", "第 2 季上新 · 共 2 季"} {
		if !tt.HasText(want) {
			t.Fatalf("no %q in %v", want, tt.Texts())
		}
	}
}

// The seasons found show from the disk at once, on the next launch.
func TestSeasonCache(t *testing.T) {
	configOverride = t.TempDir()
	a := newApp()
	v := []hongguo.Season{{Series: hongguo.Series{ID: "3000001", Title: "合集剧"}, Index: 1}, {Series: hongguo.Series{ID: "3000002", Title: "合集剧第二季"}, Index: 2}}
	a.cacheSeasons("9000001", v)
	time.Sleep(100 * time.Millisecond)
	b := newApp()
	if got := b.seasonCache()["9000001"]; len(got) != 2 || got[1].ID != "3000002" {
		t.Fatalf("cached %+v", got)
	}
}

func TestSeasonCacheKeepsUpcomingAndAlbumsDropUnreleased(t *testing.T) {
	configOverride = t.TempDir()
	a := newApp()
	v := []hongguo.Season{
		{Series: hongguo.Series{ID: "7710256822552103997", Title: "符仙人第十六季", EpisodeCount: 270, EpisodeLabel: "全270集"}, Index: 16},
		{Series: hongguo.Series{ID: "7710256822552103998", Title: "符仙人第十七季", EpisodeCount: 290, EpisodeLabel: "全290集"}, Index: 17},
		{Series: hongguo.Series{ID: "7711670675403983897", Title: "符仙人第十八季", EpisodeCount: 0, EpisodeLabel: ""}, Index: 18, Upcoming: true},
	}
	a.cacheSeasons("7667228805131406360", v)
	saveAlbums([]followed{{AlbumID: "7667228805131406360", Seasons: v, Seen: 3, Added: time.Now()}})
	time.Sleep(100 * time.Millisecond)

	b := newApp()
	got := b.seasonCache()["7667228805131406360"]
	if len(got) != 3 {
		t.Fatalf("expected cached seasons to keep upcoming reservable season, got %+v", got)
	}
	ordered := orderSeasonsForDisplay(got)
	if ordered[0].Index != 18 || !isSeasonUpcoming(ordered[0]) {
		t.Fatalf("expected upcoming reservable season 18 first, got %+v", ordered)
	}
	if ordered[1].Index != 17 || ordered[2].Index != 16 {
		t.Fatalf("expected playable seasons sorted descending (17 then 16), got %+v", ordered)
	}
	if len(b.albums) != 1 || len(b.albums[0].Seasons) != 2 || b.albums[0].Seen != 2 {
		t.Fatalf("expected followed album to keep only playable seasons and clamp Seen, got %+v", b.albums)
	}
}

func TestFollowedAlbumMarksAllSeasonsInMyList(t *testing.T) {
	configOverride = t.TempDir()
	a := newApp()
	a.history, a.myList = nil, nil
	a.images = newImageCache(func() {})
	s1 := hongguo.Series{ID: "7710256822552103998", Title: "符仙人第十七季", EpisodeCount: 290, EpisodeLabel: "全290集"}
	s2 := hongguo.Series{ID: "7708700298868755480", Title: "符仙人第十六季", EpisodeCount: 270, EpisodeLabel: "全270集"}
	s3 := hongguo.Series{ID: "7711670675403983897", Title: "符仙人第十八季"}
	seasons := []hongguo.Season{{Series: s2, Index: 16}, {Series: s1, Index: 17}}
	a.albums = []followed{{AlbumID: "7667228805131406360", Seasons: seasons, Seen: 2, Added: time.Now()}}
	// Even a season matched via detail.AlbumID is recognized as part of the followed collection.
	a.detail = &hongguo.Detail{Series: s3, AlbumID: "7667228805131406360"}

	if !a.inMyList(s1.ID) || !a.inMyList(s2.ID) || !a.inMyList(s3.ID) {
		t.Fatalf("expected all seasons of followed album to be inMyList: s1=%v s2=%v s3=%v",
			a.inMyList(s1.ID), a.inMyList(s2.ID), a.inMyList(s3.ID))
	}

	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		a.listPill(c, s1)
	}, 400, 100)
	tt.Frame()
	if !tt.HasText("已在片单") {
		t.Fatalf("expected listPill to show 已在片单 for followed album season, texts=%v", tt.Texts())
	}

	// Clicking the pill unfollows the collection so state stays consistent.
	if err := tt.Click("从我的片单移除"); err != nil {
		t.Fatalf("click listPill: %v", err)
	}
	tt.Frame()
	if a.inMyList(s1.ID) || len(a.albums) != 0 {
		t.Fatalf("expected clicking 已在片单 to unfollow album, inMyList=%v albums=%d", a.inMyList(s1.ID), len(a.albums))
	}
	if !tt.HasText("加入片单") {
		t.Fatalf("expected listPill to revert to 加入片单, texts=%v", tt.Texts())
	}
}

// Regression test: when an app stays open across a season launch where Hongguo
// replaces the upcoming placeholder ID with a new live series ID, opening the
// newly launched season on the watch page must immediately reconcile the stale
// placeholder into the live playing row AND trigger a background refresh for
// the full updated season list (including the next upcoming season).
func TestSeasonsOfReconcilesStaleUpcomingAndRefreshesOnLiveSeed(t *testing.T) {
	configOverride = t.TempDir()
	t.Cleanup(func() {
		reserveWG.Wait()
		seasonCacheWG.Wait()
		albumsWG.Wait()
	})
	now := time.Date(2026, 12, 27, 2, 18, 0, 0, time.Local)
	origClock := seasonsClock
	origFetch := fetchSeasonsProgress
	defer func() {
		seasonsClock = origClock
		fetchSeasonsProgress = origFetch
	}()
	seasonsClock = func() time.Time { return now }

	const (
		albumID       = "7655969486985514008"
		placeholderID = "7715823189766442046"
		liveID        = "7722529178523798553"
		season12ID    = "7723614681595644952"
	)

	stale := []hongguo.Season{
		{Series: hongguo.Series{ID: "7714305992992754713", Title: "烛九阴第十季", EpisodeCount: 201, EpisodeLabel: "全201集"}, Index: 10},
		{Series: hongguo.Series{ID: placeholderID, Title: "烛九阴第十一季"}, Index: 11, Upcoming: true, ReleaseNote: "预计12月27日上线", ReserveHeat: "222.3万人预约"},
	}
	liveSeries := hongguo.Series{
		ID:           liveID,
		Title:        "烛九阴第十一季",
		EpisodeCount: 215,
		EpisodeLabel: "全215集",
	}
	fresh := []hongguo.Season{
		{Series: hongguo.Series{ID: "7714305992992754713", Title: "烛九阴第十季", EpisodeCount: 201, EpisodeLabel: "全201集"}, Index: 10},
		{Series: liveSeries, Index: 11},
		{Series: hongguo.Series{ID: season12ID, Title: "烛九阴第十二季"}, Index: 12, Upcoming: true, ReleaseNote: "预计1月5日上线"},
	}

	releaseFetch := make(chan struct{})
	fetchDone := make(chan struct{})
	var fetchCalls atomic.Int32
	fetchSeasonsProgress = func(ctx context.Context, seed hongguo.Series, gotAlbum string, progress func([]hongguo.Season)) ([]hongguo.Season, error) {
		fetchCalls.Add(1)
		<-releaseFetch
		defer close(fetchDone)
		return fresh, nil
	}

	a := newApp()
	a.images = newImageCache(func() {})
	a.albums = []followed{{
		AlbumID: albumID,
		Seasons: playableSeasons(stale),
		Seen:    1,
		Added:   now.Add(-24 * time.Hour),
	}}
	// Simulate a long-running process that fetched stale data 5 minutes ago
	// (still inside the 15-minute TTL, past the 30-second retry cooldown).
	staleCopy := append([]hongguo.Season(nil), stale...)
	a.seasons[albumID] = &loaded[[]hongguo.Season]{
		value:       &staleCopy,
		fetchedAt:   now.Add(-5 * time.Minute),
		attemptedAt: now.Add(-5 * time.Minute),
	}
	a.detail = &hongguo.Detail{
		Series:  liveSeries,
		AlbumID: albumID,
		VIDs:    []string{"v1", "v2"},
	}
	a.panelSeasons = true

	// Render watch episodePanel BEFORE background refresh finishes.
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(a.theme)
		ui.Scroll(c).Fill().Children(func() { a.episodePanel(c, liveSeries, 380, 0) })
	}, 420, 720)
	tt.Frame()
	tt.Frame()

	if fetchCalls.Load() != 1 {
		t.Fatalf("expected background refresh triggered once when live seed missing from cache, got %d", fetchCalls.Load())
	}
	if !tt.HasText("播放中") {
		t.Fatalf("expected currently playing season 11 marked 播放中 immediately, texts=%v", tt.Texts())
	}
	if tt.HasText("可预约") || tt.HasText("预约") {
		t.Fatalf("stale placeholder should not render as upcoming while live season plays, texts=%v", tt.Texts())
	}

	// Let the background refresh complete and render again: season 12 upcoming appears.
	close(releaseFetch)
	select {
	case <-fetchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for seasons refresh")
	}
	// Wait briefly for runOnUI callback to settle.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		a.uiTestMu.Lock()
		loading := a.seasons[albumID].loading
		a.uiTestMu.Unlock()
		if !loading {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	tt.Frame()
	if !tt.HasText("烛九阴第十二季") || !tt.HasText("播放中") || !tt.HasText("共 2 季 · 1 季可预约") {
		t.Fatalf("expected refreshed panel with live season 11 and upcoming season 12, texts=%v", tt.Texts())
	}
	if len(a.albums[0].Seasons) != 2 || a.albums[0].Seasons[1].ID != liveID {
		t.Fatalf("expected followed album updated with live season 11, got %+v", a.albums[0].Seasons)
	}
}

func TestSeasonsOfRefreshesAfterTTLAndRespectsRetryCooldown(t *testing.T) {
	configOverride = t.TempDir()
	t.Cleanup(func() {
		reserveWG.Wait()
		seasonCacheWG.Wait()
		albumsWG.Wait()
	})
	now := time.Date(2026, 12, 27, 2, 0, 0, 0, time.Local)
	origClock := seasonsClock
	origFetch := fetchSeasonsProgress
	defer func() {
		seasonsClock = origClock
		fetchSeasonsProgress = origFetch
	}()
	seasonsClock = func() time.Time { return now }

	var calls atomic.Int32
	done := make(chan struct{}, 4)
	fetchSeasonsProgress = func(ctx context.Context, seed hongguo.Series, albumID string, progress func([]hongguo.Season)) ([]hongguo.Season, error) {
		calls.Add(1)
		defer func() { done <- struct{}{} }()
		return []hongguo.Season{
			{Series: hongguo.Series{ID: "1001", Title: "长剧第一季", EpisodeCount: 80, EpisodeLabel: "全80集"}, Index: 1},
			{Series: hongguo.Series{ID: "1002", Title: "长剧第二季", EpisodeCount: 90, EpisodeLabel: "全90集"}, Index: 2},
		}, nil
	}

	a := newApp()
	s1 := hongguo.Series{ID: "1001", Title: "长剧第一季", EpisodeCount: 80, EpisodeLabel: "全80集"}
	a.albums = []followed{{AlbumID: "800001", Seasons: []hongguo.Season{{Series: s1, Index: 1}}, Seen: 1, Added: now}}

	// Initial load via refreshAlbums.
	a.refreshAlbums()
	<-done
	for i := 0; i < 50; i++ {
		a.uiTestMu.Lock()
		loading := a.seasons["800001"].loading
		a.uiTestMu.Unlock()
		if !loading {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 initial fetch, got %d", calls.Load())
	}

	// Within TTL: repeated calls (like every UI frame) must not refetch.
	now = now.Add(5 * time.Minute)
	a.refreshAlbums()
	a.refreshAlbums()
	if calls.Load() != 1 {
		t.Fatalf("expected no refetch within TTL, got %d", calls.Load())
	}

	// Past TTL: refreshAlbums triggers a fresh background check once.
	now = now.Add(15 * time.Minute)
	a.refreshAlbums()
	<-done
	for i := 0; i < 50; i++ {
		a.uiTestMu.Lock()
		loading := a.seasons["800001"].loading
		a.uiTestMu.Unlock()
		if !loading {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected refetch after TTL, got %d", calls.Load())
	}
}

func TestApplyReservationReleaseRefreshesAlbumSeasonsAndSyncsReplacementID(t *testing.T) {
	configOverride = t.TempDir()
	t.Cleanup(func() {
		reserveWG.Wait()
		seasonCacheWG.Wait()
		albumsWG.Wait()
	})
	now := time.Date(2026, 12, 27, 2, 17, 36, 0, time.Local)
	origClock := seasonsClock
	origResClock := reservationClock
	origFetch := fetchSeasonsProgress
	origNotify := sendDesktopNotification
	defer func() {
		seasonsClock = origClock
		reservationClock = origResClock
		fetchSeasonsProgress = origFetch
		sendDesktopNotification = origNotify
	}()
	seasonsClock = func() time.Time { return now }
	reservationClock = func() time.Time { return now }
	sendDesktopNotification = func(id, title, body string) {}

	const (
		albumID       = "7655969486985514008"
		placeholderID = "7715823189766442046"
		liveID        = "7722529178523798553"
	)
	liveSeries := hongguo.Series{ID: liveID, Title: "烛九阴第十一季", EpisodeCount: 215, EpisodeLabel: "全215集"}

	releaseFetch := make(chan struct{})
	refreshed := make(chan struct{}, 1)
	fetchSeasonsProgress = func(ctx context.Context, seed hongguo.Series, gotAlbum string, progress func([]hongguo.Season)) ([]hongguo.Season, error) {
		<-releaseFetch
		defer func() { refreshed <- struct{}{} }()
		return []hongguo.Season{
			{Series: hongguo.Series{ID: "7714305992992754713", Title: "烛九阴第十季", EpisodeCount: 201, EpisodeLabel: "全201集"}, Index: 10},
			{Series: liveSeries, Index: 11},
		}, nil
	}

	a := newApp()
	stale := []hongguo.Season{
		{Series: hongguo.Series{ID: "7714305992992754713", Title: "烛九阴第十季", EpisodeCount: 201, EpisodeLabel: "全201集"}, Index: 10},
		{Series: hongguo.Series{ID: placeholderID, Title: "烛九阴第十一季"}, Index: 11, Upcoming: true, ReleaseNote: "预计12月27日上线"},
	}
	a.seasons[albumID] = &loaded[[]hongguo.Season]{
		value:       &stale,
		fetchedAt:   now.Add(-2 * time.Minute),
		attemptedAt: now.Add(-2 * time.Minute),
	}
	a.reservations = []reservation{{
		Series:      hongguo.Series{ID: placeholderID, Title: "烛九阴第十一季"},
		ReleaseNote: "预计12月27日上线",
		Added:       now.Add(-2 * time.Second),
	}}

	a.applyReservationRelease(0, &hongguo.Detail{
		Series:  liveSeries,
		AlbumID: albumID,
		VIDs:    []string{"v1"},
	}, now, false, false)

	// Synchronously reconciled in memory even before network callback returns.
	got := *a.seasons[albumID].value
	if len(got) != 2 || got[1].ID != liveID || isSeasonUpcoming(got[1]) {
		t.Fatalf("expected stale season 11 reconciled immediately on release, got %+v", got)
	}
	close(releaseFetch)
	select {
	case <-refreshed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected applyReservationRelease to trigger album season refresh")
	}
	for i := 0; i < 50; i++ {
		a.uiTestMu.Lock()
		loading := a.seasons[albumID].loading
		a.uiTestMu.Unlock()
		if !loading {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Also verify syncReservationsFromSeasons flips a waiting reservation when
	// a refreshed season list contains the new replacement live ID.
	a.reservations = []reservation{{
		Series:      hongguo.Series{ID: placeholderID, Title: "烛九阴第十一季"},
		ReleaseNote: "预计12月27日上线",
		Added:       now,
	}}
	a.syncReservationsFromSeasons([]hongguo.Season{{Series: liveSeries, Index: 11}})
	if !a.reservations[0].Released || a.reservations[0].Series.ID != liveID {
		t.Fatalf("expected reservation flipped to live ID %s via seasons sync, got %+v", liveID, a.reservations[0])
	}
}
