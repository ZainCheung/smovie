package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

func makeTestQRPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := range 16 {
		for x := range 16 {
			if (x+y)%2 == 0 {
				img.Set(x, y, color.Black)
			} else {
				img.Set(x, y, color.White)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func saveAccountHooks(t *testing.T) {
	t.Helper()
	oldStart := startQRLogin
	oldPoll := pollQRLogin
	oldVerify := verifyAccountCookie
	oldEnrich := enrichAccountProfile
	oldPost := postAccountDanmaku
	oldInterval := qrPollInterval
	oldClock := accountClock
	oldRunOnUI := accountRunOnUI
	oldConfig := configOverride
	t.Cleanup(func() {
		startQRLogin = oldStart
		pollQRLogin = oldPoll
		verifyAccountCookie = oldVerify
		enrichAccountProfile = oldEnrich
		postAccountDanmaku = oldPost
		qrPollInterval = oldInterval
		accountClock = oldClock
		accountRunOnUI = oldRunOnUI
		configOverride = oldConfig
	})
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", msg)
}

func TestAccountPersistencePermissionsAndClear(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()

	if got := loadAccount(); got != nil {
		t.Fatalf("expected nil before save, got %+v", got)
	}

	want := &hongguo.AccountSession{
		Cookie:    "sessionid=secret_abc123; passport_csrf_token=tok_xyz",
		UserID:    "1234567890",
		Nickname:  "红果影迷",
		Avatar:    "https://example.com/a.png",
		UpdatedAt: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC),
	}
	if err := saveAccount(want); err != nil {
		t.Fatalf("saveAccount: %v", err)
	}

	p := accountFilePath()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat account.json: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("account.json mode = %#o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(p + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file should be renamed away, stat err=%v", err)
	}

	got := loadAccount()
	if got == nil || got.Cookie != want.Cookie || got.UserID != want.UserID || got.Nickname != want.Nickname || got.Avatar != want.Avatar {
		t.Fatalf("loadAccount = %+v, want %+v", got, want)
	}

	if err := clearAccount(); err != nil {
		t.Fatalf("clearAccount: %v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected account.json removed, stat err=%v", err)
	}
	if got := loadAccount(); got != nil {
		t.Fatalf("expected nil after clear, got %+v", got)
	}
	// Clearing again is a no-op.
	if err := clearAccount(); err != nil {
		t.Fatalf("second clearAccount: %v", err)
	}
}

func TestRestoreAccountExpiredClearsAndNetworkErrorKeepsCache(t *testing.T) {
	t.Run("expired cookie clears cache and notifies player", func(t *testing.T) {
		saveAccountHooks(t)
		configOverride = t.TempDir()

		cached := &hongguo.AccountSession{
			Cookie:   "sessionid=expired_cookie",
			UserID:   "999001",
			Nickname: "旧昵称",
		}
		if err := saveAccount(cached); err != nil {
			t.Fatal(err)
		}

		verifyDone := make(chan struct{})
		verifyAccountCookie = func(ctx context.Context, cookie string) (*hongguo.AccountSession, error) {
			defer close(verifyDone)
			return nil, fmt.Errorf("wrap: %w", hongguo.ErrAccountExpired)
		}

		a := newApp()
		var evalMu sync.Mutex
		var evals []string
		a.playerEvalHook = func(script string) {
			evalMu.Lock()
			evals = append(evals, script)
			evalMu.Unlock()
		}

		a.restoreAccount()
		<-verifyDone

		waitForCondition(t, 2*time.Second, func() bool {
			a.uiTestMu.Lock()
			defer a.uiTestMu.Unlock()
			return a.account == nil && a.pendingToast != ""
		}, "expired account cleared on UI thread")

		if st := a.playerAccountStatus(); st.SignedIn {
			t.Fatalf("expected signed out snapshot, got %+v", st)
		}
		if got := loadAccount(); got != nil {
			t.Fatalf("expected account.json removed on expiry, got %+v", got)
		}
		waitForCondition(t, 2*time.Second, func() bool {
			evalMu.Lock()
			defer evalMu.Unlock()
			for _, s := range evals {
				if strings.Contains(s, "smovie.account") && strings.Contains(s, `"signedIn":false`) {
					return true
				}
			}
			return false
		}, "smovie.account signedIn=false pushed to player")
	})

	t.Run("network error preserves cached session", func(t *testing.T) {
		saveAccountHooks(t)
		configOverride = t.TempDir()

		cached := &hongguo.AccountSession{
			Cookie:   "sessionid=still_good",
			UserID:   "888002",
			Nickname: "离线缓存用户",
		}
		if err := saveAccount(cached); err != nil {
			t.Fatal(err)
		}

		verifyDone := make(chan struct{})
		verifyAccountCookie = func(ctx context.Context, cookie string) (*hongguo.AccountSession, error) {
			defer close(verifyDone)
			return nil, errors.New("dial tcp: i/o timeout")
		}

		a := newApp()
		a.restoreAccount()
		<-verifyDone
		time.Sleep(50 * time.Millisecond)

		a.uiTestMu.Lock()
		acc := cloneAccountSession(a.account)
		toast := a.pendingToast
		a.uiTestMu.Unlock()
		if acc == nil || acc.Nickname != "离线缓存用户" {
			t.Fatalf("expected cached account kept on network error, got %+v", acc)
		}
		if toast != "" {
			t.Fatalf("expected no expiry toast on transient network error, got %q", toast)
		}
		if st := a.playerAccountStatus(); !st.SignedIn || st.Nickname != "离线缓存用户" {
			t.Fatalf("expected snapshot preserved, got %+v", st)
		}
		if got := loadAccount(); got == nil || got.Cookie != cached.Cookie {
			t.Fatalf("expected account.json preserved, got %+v", got)
		}
	})

	t.Run("valid cookie enriches profile and persists", func(t *testing.T) {
		saveAccountHooks(t)
		configOverride = t.TempDir()

		if err := saveAccount(&hongguo.AccountSession{
			Cookie:   "sessionid=valid_cookie",
			UserID:   "777003",
			Nickname: "用户123456",
		}); err != nil {
			t.Fatal(err)
		}

		verifyAccountCookie = func(ctx context.Context, cookie string) (*hongguo.AccountSession, error) {
			return &hongguo.AccountSession{
				Cookie:   cookie,
				UserID:   "777003",
				Nickname: "用户123456",
			}, nil
		}
		enrichAccountProfile = func(ctx context.Context, s *hongguo.AccountSession) error {
			s.Nickname = "真实红果昵称"
			s.Avatar = "https://example.com/avatar.jpg"
			return nil
		}

		a := newApp()
		a.restoreAccount()

		waitForCondition(t, 2*time.Second, func() bool {
			return a.playerAccountStatus().Nickname == "真实红果昵称"
		}, "enriched nickname synced")

		if got := loadAccount(); got == nil || got.Nickname != "真实红果昵称" || got.Avatar != "https://example.com/avatar.jpg" {
			t.Fatalf("expected enriched profile persisted, got %+v", got)
		}
	})
}

func TestAccountDialogQRFlowScanConfirmAndLogoutUI(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()
	qrPollInterval = 15 * time.Millisecond

	pngData := makeTestQRPNG(t)
	var pollStep atomic.Int32
	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		return &hongguo.QRLoginChallenge{
			Token:     "tok-1",
			PNGData:   pngData,
			ExpiresAt: time.Now().Add(2 * time.Minute),
		}, nil
	}
	pollQRLogin = func(ctx context.Context, ch *hongguo.QRLoginChallenge) (*hongguo.QRPollResult, error) {
		n := pollStep.Add(1)
		switch {
		case n == 1:
			return &hongguo.QRPollResult{Status: hongguo.QRStatusPending}, nil
		case n == 2:
			return &hongguo.QRPollResult{Status: hongguo.QRStatusScanned}, nil
		default:
			return &hongguo.QRPollResult{
				Status: hongguo.QRStatusConfirmed,
				Session: &hongguo.AccountSession{
					Cookie:   "sessionid=confirmed_123",
					UserID:   "55667788",
					Nickname: "短剧达人",
				},
			}, nil
		}
	}

	a := newApp()
	a.images = newImageCache(func() {})
	a.server = &mediaServer{}
	var evalMu sync.Mutex
	var evals []string
	a.playerEvalHook = func(script string) {
		evalMu.Lock()
		evals = append(evals, script)
		evalMu.Unlock()
	}

	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			if a.page == "settings" {
				ui.Scroll(c.Key("settings")).Fill().Children(func() { a.settingsPage(c) })
			}
			a.navBar(c, 0)
			a.accountDialog(c)
		})
	}, 1280, 900)
	tt.Frame()

	// Click nav account button to open QR dialog.
	if err := tt.Click("登录红果账号"); err != nil {
		t.Fatalf("click nav account button: %v", err)
	}
	tt.Frame()
	if !tt.HasText("扫码登录红果账号") {
		t.Fatalf("expected QR dialog title, texts=%v", tt.Texts())
	}

	// Render multiple frames while polling progresses to confirmed.
	waitForCondition(t, 3*time.Second, func() bool {
		tt.Frame()
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		return !a.accountDialogOpen && a.account != nil && a.account.Nickname == "短剧达人"
	}, "QR login confirmed and dialog closed")

	tt.Frame()
	if tt.HasText("扫码登录红果账号") {
		t.Fatalf("dialog should be closed after confirmation, texts=%v", tt.Texts())
	}
	if st := a.playerAccountStatus(); !st.SignedIn || st.Nickname != "短剧达人" {
		t.Fatalf("snapshot not updated: %+v", st)
	}
	if persisted := loadAccount(); persisted == nil || persisted.Cookie != "sessionid=confirmed_123" {
		t.Fatalf("account not persisted: %+v", persisted)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		evalMu.Lock()
		defer evalMu.Unlock()
		for _, s := range evals {
			if strings.Contains(s, "smovie.account") && strings.Contains(s, `"signedIn":true`) {
				return true
			}
		}
		return false
	}, "player notified of signed-in account")

	// Clicking signed-in nav avatar opens settings page showing account info and logout.
	if err := tt.Click("红果账号"); err != nil {
		t.Fatalf("click signed-in nav account button: %v", err)
	}
	tt.Frame()
	if a.page != "settings" {
		t.Fatalf("expected page=settings, got %q", a.page)
	}
	for _, want := range []string{"红果账号", "短剧达人", "用户 ID：55667788", "退出登录"} {
		if !tt.HasText(want) {
			t.Fatalf("settings page missing %q, texts=%v", want, tt.Texts())
		}
	}

	// Click logout and verify cleanup + player notification.
	if err := tt.Click("退出登录"); err != nil {
		t.Fatalf("click logout: %v", err)
	}
	tt.Frame()
	if a.account != nil || a.playerAccountStatus().SignedIn {
		t.Fatalf("expected signed out after logout")
	}
	if loadAccount() != nil {
		t.Fatalf("expected account.json deleted after logout")
	}
	if !tt.HasText("扫码登录") {
		t.Fatalf("expected login button after logout, texts=%v", tt.Texts())
	}
	waitForCondition(t, 2*time.Second, func() bool {
		evalMu.Lock()
		defer evalMu.Unlock()
		for _, s := range evals {
			if strings.Contains(s, "smovie.account") && strings.Contains(s, `"signedIn":false`) {
				return true
			}
		}
		return false
	}, "player notified of logout")
}

func TestAccountDialogExpiredRefreshAndCancelMidPoll(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()
	qrPollInterval = 15 * time.Millisecond

	pngData := makeTestQRPNG(t)
	var startCalls atomic.Int32
	var pollCancelled atomic.Bool
	poll2Started := make(chan struct{})

	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		n := startCalls.Add(1)
		return &hongguo.QRLoginChallenge{
			Token:     fmt.Sprintf("tok-%d", n),
			PNGData:   pngData,
			ExpiresAt: time.Now().Add(2 * time.Minute),
		}, nil
	}
	pollQRLogin = func(ctx context.Context, ch *hongguo.QRLoginChallenge) (*hongguo.QRPollResult, error) {
		if ch.Token == "tok-1" {
			return &hongguo.QRPollResult{Status: hongguo.QRStatusExpired}, nil
		}
		select {
		case <-poll2Started:
		default:
			close(poll2Started)
		}
		<-ctx.Done()
		pollCancelled.Store(true)
		return nil, ctx.Err()
	}

	a := newApp()
	a.images = newImageCache(func() {})
	a.server = &mediaServer{}

	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			a.accountDialog(c)
		})
	}, 900, 700)

	a.openAccountDialog()
	waitForCondition(t, 2*time.Second, func() bool {
		tt.Frame()
		return tt.HasText("二维码已过期")
	}, "first QR code enters expired state")

	// Click refresh to start tok-2.
	if err := tt.Click("刷新二维码"); err != nil {
		t.Fatalf("click refresh QR: %v", err)
	}
	tt.Frame()

	select {
	case <-poll2Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second QR poll to begin")
	}

	// Dismiss dialog with Escape mid-poll and verify cancellation & bitmap release.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()

	waitForCondition(t, 2*time.Second, func() bool {
		return pollCancelled.Load()
	}, "polling context cancelled on Escape dismissal")

	a.uiTestMu.Lock()
	open := a.accountDialogOpen
	bmp := a.qrBitmap
	a.uiTestMu.Unlock()
	if open || bmp != nil {
		t.Fatalf("expected dialog closed and qrBitmap cleared, open=%v bmp=%v", open, bmp)
	}
	if startCalls.Load() != 2 {
		t.Fatalf("startCalls = %d, want 2", startCalls.Load())
	}
}

func TestAccountDialogErrorRedactedAndRetry(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()
	qrPollInterval = 15 * time.Millisecond

	pngData := makeTestQRPNG(t)
	var calls atomic.Int32
	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("GET https://hongguoduanju.com/passport/web/get_qrcode/ failed sessionid=topsecret999")
		}
		return &hongguo.QRLoginChallenge{
			Token:     "tok-ok",
			PNGData:   pngData,
			ExpiresAt: time.Now().Add(2 * time.Minute),
		}, nil
	}
	pollQRLogin = func(ctx context.Context, ch *hongguo.QRLoginChallenge) (*hongguo.QRPollResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	a := newApp()
	a.images = newImageCache(func() {})

	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			a.accountDialog(c)
		})
	}, 900, 700)

	a.openAccountDialog()
	waitForCondition(t, 2*time.Second, func() bool {
		tt.Frame()
		return tt.HasText("重试")
	}, "error state with retry button shown")

	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "topsecret999") || strings.Contains(txt, "https://hongguoduanju.com") {
			t.Fatalf("sensitive data leaked in QR error UI: %q", txt)
		}
	}

	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click retry: %v", err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		tt.Frame()
		return tt.HasText("请使用红果短剧 App 或抖音扫码登录")
	}, "QR code loaded after retry")

	a.uiTestMu.Lock()
	a.closeAccountDialog()
	a.uiTestMu.Unlock()
	tt.Frame()
}

func TestWatchPlayerKeysBlockedWhenAccountDialogOpen(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()

	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	a := newApp()
	a.images = newImageCache(func() {})
	a.server = &mediaServer{}
	s := hongguo.Series{ID: "7001001", Title: "快捷键测试剧"}
	a.series = &s
	a.detail = &hongguo.Detail{Series: s, VIDs: []string{"8001001"}}
	a.current = 0
	a.page = "watch"

	var evalMu sync.Mutex
	var evals []string
	a.playerEvalHook = func(script string) {
		evalMu.Lock()
		evals = append(evals, script)
		evalMu.Unlock()
	}
	countKeyEvals := func() int {
		evalMu.Lock()
		defer evalMu.Unlock()
		n := 0
		for _, sc := range evals {
			if strings.Contains(sc, "smovie.key") {
				n++
			}
		}
		return n
	}

	tt := ui.NewTester(func(c *ui.Context) {
		a.uiTestMu.Lock()
		defer a.uiTestMu.Unlock()
		c.SetTheme(a.theme)
		ui.Box(c).Fill().Children(func() {
			a.watchPage(c)
			a.accountDialog(c)
		})
	}, 1280, 900)
	tt.Frame()

	// Closed dialog: player key shortcut forwards to player.
	tt.Key(0, ui.KeyD)
	tt.Frame()
	waitForCondition(t, 2*time.Second, func() bool {
		return countKeyEvals() == 1
	}, "key D forwarded when dialog closed")

	// Open account dialog: player keys must be blocked.
	a.uiTestMu.Lock()
	a.openAccountDialog()
	a.uiTestMu.Unlock()
	tt.Frame()

	for _, k := range []ui.Key{ui.KeyD, ui.KeyF, ui.KeyM, ui.KeyLeft, ui.KeyRight} {
		tt.Key(0, k)
		tt.Frame()
	}
	time.Sleep(50 * time.Millisecond)

	a.uiTestMu.Lock()
	stillOpen := a.accountDialogOpen
	a.uiTestMu.Unlock()
	if !stillOpen {
		t.Fatal("expected account dialog to remain open after blocked player keys")
	}
	if got := countKeyEvals(); got != 1 {
		t.Fatalf("expected player keys blocked while account dialog open, got %d key forwards", got)
	}

	// Dismiss dialog with Escape and confirm player shortcuts resume.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	a.uiTestMu.Lock()
	openAfterEsc := a.accountDialogOpen
	a.uiTestMu.Unlock()
	if openAfterEsc {
		t.Fatal("expected account dialog closed after Escape")
	}

	tt.Key(0, ui.KeyD)
	tt.Frame()
	waitForCondition(t, 2*time.Second, func() bool {
		return countKeyEvals() == 2
	}, "key D resumes forwarding after account dialog closes")
}

func TestOpenLoginFromPlayerExitsFullScreenFirst(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()

	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	a := newApp()
	a.page = "watch"
	a.playerFull = true

	var evalMu sync.Mutex
	var evals []string
	a.playerEvalHook = func(script string) {
		evalMu.Lock()
		evals = append(evals, script)
		evalMu.Unlock()
	}

	a.openLoginFromPlayer()
	defer func() {
		a.uiTestMu.Lock()
		a.closeAccountDialog()
		a.uiTestMu.Unlock()
	}()

	a.uiTestMu.Lock()
	full := a.playerFull
	open := a.accountDialogOpen
	a.uiTestMu.Unlock()

	if full {
		t.Fatal("expected playerFull=false after openLoginFromPlayer")
	}
	if !open {
		t.Fatal("expected accountDialogOpen=true after openLoginFromPlayer")
	}

	waitForCondition(t, 2*time.Second, func() bool {
		evalMu.Lock()
		defer evalMu.Unlock()
		hasExitFS := false
		for _, s := range evals {
			if strings.Contains(s, "smovie.exitFullScreen") {
				hasExitFS = true
			}
		}
		return hasExitFS
	}, "smovie.exitFullScreen dispatched to player")
}

func TestPostDanmakuFromPlayerAuthSuccessExpiredAndConcurrency(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()

	a := newApp()
	var evalMu sync.Mutex
	var evals []string
	a.playerEvalHook = func(script string) {
		evalMu.Lock()
		evals = append(evals, script)
		evalMu.Unlock()
	}

	srv, err := startMediaServer(nil, playerEvents{
		accountStatus: a.playerAccountStatus,
		openLogin:     a.openLoginFromPlayer,
		postDanmaku:   a.postDanmakuFromPlayer,
	})
	if err != nil {
		t.Fatal(err)
	}

	postReq := func(text string) (*http.Response, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(playerDanmakuPost{
			SeriesID:   "71234567",
			VID:        "81234567",
			Text:       text,
			OffsetMS:   4500,
			DurationMS: 60000,
		})
		res, err := http.Post(srv.base+"/danmaku", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("POST /danmaku: %v", err)
		}
		defer res.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(res.Body).Decode(&body)
		return res, body
	}

	// 1. Not signed in -> 401 AUTH_REQUIRED with clean Chinese message (no internal prefix).
	res, body := postReq("未登录测试")
	if res.StatusCode != http.StatusUnauthorized || body["code"] != "AUTH_REQUIRED" {
		t.Fatalf("signed-out post: status=%d body=%+v", res.StatusCode, body)
	}
	if errMsg, _ := body["error"].(string); errMsg != hongguo.ErrAccountNotSignedIn.Error() || strings.Contains(errMsg, "player auth required") {
		t.Fatalf("signed-out error leaked internal prefix: %q", errMsg)
	}

	// 2. Signed in -> success + concurrent status reads without data race.
	sess := &hongguo.AccountSession{
		Cookie:   "sessionid=live_cookie_1",
		UserID:   "100200300",
		Nickname: "弹幕玩家",
	}
	if err := saveAccount(sess); err != nil {
		t.Fatal(err)
	}
	a.setAccountSession(sess)

	postAccountDanmaku = func(ctx context.Context, cookie string, req hongguo.PostDanmakuRequest) (*hongguo.PostDanmakuResult, error) {
		if cookie != "sessionid=live_cookie_1" {
			return nil, fmt.Errorf("unexpected cookie")
		}
		return &hongguo.PostDanmakuResult{
			CommentID: "c-5566",
			Item:      hongguo.Danmaku{Time: float64(req.OffsetMS) / 1000, Text: req.Text, Color: "#FFFFFF"},
		}, nil
	}

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			r, b := postReq(fmt.Sprintf("并发弹幕%d", n))
			if r.StatusCode != http.StatusOK || b["ok"] != true || b["commentId"] != "c-5566" {
				t.Errorf("concurrent post %d failed: status=%d body=%+v", n, r.StatusCode, b)
			}
		}(i)
		go func() {
			defer wg.Done()
			r, err := http.Get(srv.base + "/account/status")
			if err != nil {
				t.Errorf("GET /account/status: %v", err)
				return
			}
			r.Body.Close()
		}()
	}
	wg.Wait()

	// 3. Redacted non-auth error preserves session.
	postAccountDanmaku = func(ctx context.Context, cookie string, req hongguo.PostDanmakuRequest) (*hongguo.PostDanmakuResult, error) {
		return nil, errors.New("POST https://api5-normal-sinfonlinea.fqnovel.com failed sessionid=live_cookie_1")
	}
	res, body = postReq("触发脱敏错误")
	if res.StatusCode != http.StatusBadGateway || body["code"] != "ERROR" {
		t.Fatalf("expected 502 ERROR, got status=%d body=%+v", res.StatusCode, body)
	}
	if errMsg, _ := body["error"].(string); strings.Contains(errMsg, "live_cookie_1") || strings.Contains(errMsg, "https://") {
		t.Fatalf("error message not redacted: %q", errMsg)
	}
	if !a.playerAccountStatus().SignedIn {
		t.Fatal("non-auth error must preserve signed-in session")
	}

	// 4. ErrAccountExpired clears session, removes account.json, notifies player, returns 401 AUTH_REQUIRED.
	postAccountDanmaku = func(ctx context.Context, cookie string, req hongguo.PostDanmakuRequest) (*hongguo.PostDanmakuResult, error) {
		return nil, fmt.Errorf("upstream: %w", hongguo.ErrAccountExpired)
	}
	res, body = postReq("触发过期")
	if res.StatusCode != http.StatusUnauthorized || body["code"] != "AUTH_REQUIRED" {
		t.Fatalf("expired post: status=%d body=%+v", res.StatusCode, body)
	}
	if errMsg, _ := body["error"].(string); errMsg != hongguo.ErrAccountExpired.Error() || strings.Contains(errMsg, "player auth required") {
		t.Fatalf("expired error leaked internal prefix: %q", errMsg)
	}
	if a.playerAccountStatus().SignedIn {
		t.Fatal("expected snapshot cleared immediately on ErrAccountExpired")
	}
	if loadAccount() != nil {
		t.Fatal("expected account.json deleted on ErrAccountExpired")
	}
	waitForCondition(t, 2*time.Second, func() bool {
		evalMu.Lock()
		defer evalMu.Unlock()
		for _, s := range evals {
			if strings.Contains(s, "smovie.account") && strings.Contains(s, `"signedIn":false`) {
				return true
			}
		}
		return false
	}, "player notified of auto-logout on ErrAccountExpired")
}

// TestRefreshQRCodeAsyncUIDispatchStartsPolling verifies that when Window.Update
// dispatches asynchronously (as in a real MyGo window), refreshQRCode still
// starts pollQRCodeLoop without data races and completes QR confirmation.
func TestRefreshQRCodeAsyncUIDispatchStartsPolling(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()
	qrPollInterval = 15 * time.Millisecond

	pngData := makeTestQRPNG(t)
	uiQueue := make(chan func(), 32)
	uiDone := make(chan struct{})
	go func() {
		defer close(uiDone)
		for fn := range uiQueue {
			// Delay slightly to guarantee refreshQRCode's goroutine returns
			// before the UI callback runs, matching real asynchronous postMain.
			time.Sleep(15 * time.Millisecond)
			fn()
		}
	}()
	t.Cleanup(func() {
		close(uiQueue)
		<-uiDone
	})

	accountRunOnUI = func(a *app, fn func()) {
		uiQueue <- func() {
			a.uiTestMu.Lock()
			defer a.uiTestMu.Unlock()
			fn()
		}
	}

	var pollCalls atomic.Int32
	startQRLogin = func(ctx context.Context) (*hongguo.QRLoginChallenge, error) {
		return &hongguo.QRLoginChallenge{
			Token:     "async-tok-1",
			PNGData:   pngData,
			ExpiresAt: time.Now().Add(2 * time.Minute),
		}, nil
	}
	pollQRLogin = func(ctx context.Context, ch *hongguo.QRLoginChallenge) (*hongguo.QRPollResult, error) {
		if pollCalls.Add(1) == 1 {
			return &hongguo.QRPollResult{Status: hongguo.QRStatusScanned}, nil
		}
		return &hongguo.QRPollResult{
			Status: hongguo.QRStatusConfirmed,
			Session: &hongguo.AccountSession{
				Cookie:   "sessionid=async_confirmed",
				UserID:   "66778899",
				Nickname: "异步主线程用户",
			},
		}, nil
	}

	a := newApp()
	a.uiTestMu.Lock()
	a.openAccountDialog()
	a.uiTestMu.Unlock()

	waitForCondition(t, 3*time.Second, func() bool {
		st := a.playerAccountStatus()
		return st.SignedIn && st.Nickname == "异步主线程用户"
	}, "async UI dispatch starts polling and confirms login")

	if pollCalls.Load() < 2 {
		t.Fatalf("expected polling to run at least twice, got %d", pollCalls.Load())
	}
	if persisted := loadAccount(); persisted == nil || persisted.Cookie != "sessionid=async_confirmed" {
		t.Fatalf("expected async confirmed account persisted, got %+v", persisted)
	}
	a.uiTestMu.Lock()
	open := a.accountDialogOpen
	a.uiTestMu.Unlock()
	if open {
		t.Fatal("expected account dialog closed after async confirmation")
	}
}

// TestClearAccountIfCookiePreservesNewerSession verifies that a stale expiry
// handler never deletes an account.json overwritten by a fresh sign-in.
func TestClearAccountIfCookiePreservesNewerSession(t *testing.T) {
	saveAccountHooks(t)
	configOverride = t.TempDir()

	fresh := &hongguo.AccountSession{
		Cookie:   "sessionid=fresh_session",
		UserID:   "200001",
		Nickname: "新登录账号",
	}
	if err := saveAccount(fresh); err != nil {
		t.Fatal(err)
	}

	// Stale expiry for an older cookie must NOT delete fresh account.json.
	if err := clearAccountIfCookie("sessionid=old_expired_session"); err != nil {
		t.Fatalf("clearAccountIfCookie mismatch: %v", err)
	}
	if got := loadAccount(); got == nil || got.Cookie != fresh.Cookie {
		t.Fatalf("fresh session was unexpectedly removed: %+v", got)
	}

	// Also verify handleAccountExpired leaves fresh session intact in memory and on disk.
	a := newApp()
	a.setAccountSession(fresh)
	a.handleAccountExpired("sessionid=old_expired_session")
	if st := a.playerAccountStatus(); !st.SignedIn || st.Nickname != "新登录账号" {
		t.Fatalf("handleAccountExpired disturbed fresh session: %+v", st)
	}
	if got := loadAccount(); got == nil || got.Cookie != fresh.Cookie {
		t.Fatalf("handleAccountExpired deleted fresh account.json: %+v", got)
	}

	// Matching cookie is removed cleanly.
	if err := clearAccountIfCookie(fresh.Cookie); err != nil {
		t.Fatalf("clearAccountIfCookie match: %v", err)
	}
	if got := loadAccount(); got != nil {
		t.Fatalf("expected matching cookie removed, got %+v", got)
	}
}
