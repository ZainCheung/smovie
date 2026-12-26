package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"smovie/internal/hongguo"
)

// Testable seams for account operations and QR login polling.
var (
	startQRLogin         = hongguo.StartQRLogin
	pollQRLogin          = hongguo.PollQRLogin
	verifyAccountCookie  = hongguo.VerifyAccountCookie
	enrichAccountProfile = hongguo.EnrichAccountProfile
	postAccountDanmaku   = hongguo.PostDanmaku
	qrPollInterval       = 2 * time.Second
	accountClock         = time.Now
	accountRunOnUI       = func(a *app, fn func()) { a.runOnUI(fn) }
)

// playerAuthError wraps errPlayerAuthRequired for errors.Is checks while
// exposing only clean Chinese user-facing text via Error().
type playerAuthError struct {
	msg string
}

func (e playerAuthError) Error() string { return e.msg }
func (e playerAuthError) Unwrap() error { return errPlayerAuthRequired }

const qrMaxTransientErrors = 3

var accountFileMu sync.Mutex

func accountFilePath() string {
	return filepath.Join(configDir(), "account.json")
}

func cloneAccountSession(s *hongguo.AccountSession) *hongguo.AccountSession {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func loadAccount() *hongguo.AccountSession {
	accountFileMu.Lock()
	defer accountFileMu.Unlock()
	data, err := os.ReadFile(accountFilePath())
	if err != nil {
		return nil
	}
	var s hongguo.AccountSession
	if err := json.Unmarshal(data, &s); err != nil {
		return nil
	}
	s.Cookie = strings.TrimSpace(s.Cookie)
	if s.Cookie == "" {
		return nil
	}
	s.UserID = strings.TrimSpace(s.UserID)
	s.Nickname = strings.TrimSpace(s.Nickname)
	s.Avatar = strings.TrimSpace(s.Avatar)
	if s.Nickname == "" {
		s.Nickname = "红果用户"
	}
	return &s
}

func saveAccount(s *hongguo.AccountSession) error {
	if s == nil || strings.TrimSpace(s.Cookie) == "" {
		return clearAccount()
	}
	accountFileMu.Lock()
	defer accountFileMu.Unlock()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := accountFilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(p, 0o600)
	return nil
}

func clearAccount() error {
	accountFileMu.Lock()
	defer accountFileMu.Unlock()
	err := os.Remove(accountFilePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// clearAccountIfCookie removes account.json only if its persisted cookie still
// matches expiredCookie, preventing a stale expiry handler from deleting a
// freshly signed-in session written concurrently.
func clearAccountIfCookie(expiredCookie string) error {
	target := strings.TrimSpace(expiredCookie)
	if target == "" {
		return nil
	}
	accountFileMu.Lock()
	defer accountFileMu.Unlock()
	p := accountFilePath()
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var cur hongguo.AccountSession
	if err := json.Unmarshal(data, &cur); err == nil {
		if c := strings.TrimSpace(cur.Cookie); c != "" && c != target {
			return nil
		}
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (a *app) currentAccountSnapshot() *hongguo.AccountSession {
	a.accountMu.RLock()
	defer a.accountMu.RUnlock()
	return cloneAccountSession(a.accountSnapshot)
}

func (a *app) setAccountSnapshot(s *hongguo.AccountSession) {
	a.accountMu.Lock()
	a.accountSnapshot = cloneAccountSession(s)
	a.accountMu.Unlock()
}

func accountStateFromSession(s *hongguo.AccountSession) playerAccountState {
	if s == nil || strings.TrimSpace(s.Cookie) == "" {
		return playerAccountState{SignedIn: false}
	}
	nick := strings.TrimSpace(s.Nickname)
	if nick == "" {
		nick = "红果用户"
	}
	return playerAccountState{
		SignedIn: true,
		Nickname: nick,
	}
}

// playerAccountStatus is called from mediaServer HTTP goroutines.
func (a *app) playerAccountStatus() playerAccountState {
	return accountStateFromSession(a.currentAccountSnapshot())
}

// setAccountSession updates UI-thread account state, the thread-safe snapshot,
// and notifies the embedded player. Must be called on the UI thread.
func (a *app) setAccountSession(s *hongguo.AccountSession) {
	a.account = cloneAccountSession(s)
	a.setAccountSnapshot(s)
	a.tellPlayer("smovie.account", accountStateFromSession(s))
	if a.win != nil {
		a.win.Invalidate()
	}
}

// restoreAccount loads persisted credentials on startup, immediately reflects
// signed-in state, then verifies and enriches the profile in the background.
// Only ErrAccountExpired clears the cached session; transient network failures
// preserve it.
func (a *app) restoreAccount() {
	cached := loadAccount()
	if cached == nil {
		a.setAccountSession(nil)
		return
	}
	a.accountGen++
	gen := a.accountGen
	cookie := cached.Cookie
	a.setAccountSession(cached)

	verifyFn := verifyAccountCookie
	enrichFn := enrichAccountProfile
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		verified, err := verifyFn(ctx, cookie)
		if err != nil {
			if errors.Is(err, hongguo.ErrAccountExpired) {
				a.handleAccountExpired(cookie)
			}
			return
		}
		if verified == nil {
			return
		}
		if enrichFn != nil {
			enrichCtx, enrichCancel := context.WithTimeout(context.Background(), 8*time.Second)
			_ = enrichFn(enrichCtx, verified)
			enrichCancel()
		}
		accountRunOnUI(a, func() {
			if a.accountGen != gen {
				return
			}
			_ = saveAccount(verified)
			a.setAccountSession(verified)
		})
	}()
}

// handleAccountExpired clears the stored session immediately if it still
// matches expiredCookie, then updates UI state and notifies the player.
func (a *app) handleAccountExpired(expiredCookie string) {
	cleared := false
	a.accountMu.Lock()
	if a.accountSnapshot != nil && a.accountSnapshot.Cookie == expiredCookie {
		a.accountSnapshot = nil
		cleared = true
	}
	a.accountMu.Unlock()
	if cleared {
		_ = clearAccountIfCookie(expiredCookie)
	}
	accountRunOnUI(a, func() {
		if a.account != nil && a.account.Cookie != expiredCookie {
			return
		}
		if !cleared && a.account == nil {
			return
		}
		_ = clearAccountIfCookie(expiredCookie)
		a.accountGen++
		a.setAccountSession(nil)
		a.pendingToast = "红果账号登录已过期，请重新扫码登录"
	})
}

// openLoginFromPlayer is invoked from mediaServer when the player requests
// login. Full-screen playback is exited first so the native dialog is visible.
func (a *app) openLoginFromPlayer() {
	accountRunOnUI(a, func() {
		if a.playerFull {
			a.setPlayerFull(false)
		} else {
			a.tellPlayer("smovie.exitFullScreen", nil)
		}
		a.openAccountDialog()
	})
}

// postDanmakuFromPlayer is called from mediaServer HTTP goroutines.
func (a *app) postDanmakuFromPlayer(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
	snap := a.currentAccountSnapshot()
	if snap == nil || strings.TrimSpace(snap.Cookie) == "" {
		return hongguo.Danmaku{}, "", playerAuthError{msg: hongguo.ErrAccountNotSignedIn.Error()}
	}
	res, err := postAccountDanmaku(ctx, snap.Cookie, hongguo.PostDanmakuRequest{
		SeriesID:   req.SeriesID,
		VID:        req.VID,
		Text:       req.Text,
		OffsetMS:   req.OffsetMS,
		DurationMS: req.DurationMS,
	})
	if err != nil {
		if errors.Is(err, hongguo.ErrAccountExpired) {
			a.handleAccountExpired(snap.Cookie)
			return hongguo.Danmaku{}, "", playerAuthError{msg: hongguo.ErrAccountExpired.Error()}
		}
		msg := hongguo.RedactAccountError(err)
		if msg == "" {
			msg = "发送弹幕失败"
		}
		return hongguo.Danmaku{}, "", errors.New(msg)
	}
	if res == nil {
		return hongguo.Danmaku{}, "", errors.New("发送弹幕失败")
	}
	return res.Item, res.CommentID, nil
}

func (a *app) releaseQRBitmap() {
	// Drop our reference so GC reclaims the bitmap once any in-flight frame
	// finishes rasterizing it; mutating pixels in place can race with raster.
	a.qrBitmap = nil
}

func (a *app) openAccountDialog() {
	a.accountDialogOpen = true
	a.refreshQRCode()
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *app) closeAccountDialog() {
	a.accountDialogOpen = false
	a.loginGen++
	if a.loginCancel != nil {
		a.loginCancel()
		a.loginCancel = nil
	}
	a.releaseQRBitmap()
	a.qrChallenge = nil
	a.qrLoading = false
	a.qrStatus = ""
	a.qrErr = ""
	if a.win != nil {
		a.win.Invalidate()
	}
}

func (a *app) logoutAccount() {
	a.accountGen++
	if a.accountDialogOpen || a.loginCancel != nil || a.qrBitmap != nil {
		a.closeAccountDialog()
	}
	_ = clearAccount()
	a.setAccountSession(nil)
	a.pendingToast = "已退出红果账号"
}

func (a *app) refreshQRCode() {
	if a.loginCancel != nil {
		a.loginCancel()
		a.loginCancel = nil
	}
	a.loginGen++
	gen := a.loginGen
	a.releaseQRBitmap()
	a.qrChallenge = nil
	a.qrLoading = true
	a.qrStatus = ""
	a.qrErr = ""

	ctx, cancel := context.WithCancel(context.Background())
	a.loginCancel = cancel

	startFn := startQRLogin
	pollFn := pollQRLogin
	interval := qrPollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}

	go func() {
		reqCtx, reqCancel := context.WithTimeout(ctx, 15*time.Second)
		ch, err := startFn(reqCtx)
		reqCancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			msg := hongguo.RedactAccountError(err)
			if msg == "" {
				msg = "获取登录二维码失败，请重试"
			}
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrLoading = false
				a.qrErr = msg
			})
			return
		}
		if ch == nil || len(ch.PNGData) == 0 {
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrLoading = false
				a.qrErr = "未获取到有效的二维码图像，请重试"
			})
			return
		}
		bmp, err := ui.DecodeBitmap(ch.PNGData)
		if err != nil {
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrLoading = false
				a.qrErr = "二维码图像解码失败，请重试"
			})
			return
		}
		bmp.Pixelated()

		// Start polling from inside the UI callback because Window.Update is
		// asynchronous: only after UI state accepts this generation do we spawn
		// the polling goroutine.
		accountRunOnUI(a, func() {
			if gen != a.loginGen || !a.accountDialogOpen || ctx.Err() != nil {
				return
			}
			a.releaseQRBitmap()
			a.qrChallenge = ch
			a.qrBitmap = bmp
			a.qrLoading = false
			a.qrStatus = hongguo.QRStatusPending
			a.qrErr = ""
			go a.pollQRCodeLoop(ctx, gen, ch, pollFn, interval)
		})
	}()
}

func (a *app) pollQRCodeLoop(
	ctx context.Context,
	gen int,
	ch *hongguo.QRLoginChallenge,
	pollFn func(context.Context, *hongguo.QRLoginChallenge) (*hongguo.QRPollResult, error),
	interval time.Duration,
) {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	consecutiveErrs := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		pollCtx, pollCancel := context.WithTimeout(ctx, 10*time.Second)
		res, err := pollFn(pollCtx, ch)
		pollCancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			consecutiveErrs++
			if consecutiveErrs < qrMaxTransientErrors {
				timer.Reset(interval)
				continue
			}
			msg := hongguo.RedactAccountError(err)
			if msg == "" {
				msg = "登录状态轮询失败，请重试"
			}
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrErr = msg
			})
			return
		}
		consecutiveErrs = 0
		if res == nil {
			timer.Reset(interval)
			continue
		}

		switch res.Status {
		case hongguo.QRStatusPending:
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrStatus = hongguo.QRStatusPending
			})
			timer.Reset(interval)
		case hongguo.QRStatusScanned:
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrStatus = hongguo.QRStatusScanned
			})
			timer.Reset(interval)
		case hongguo.QRStatusExpired:
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.qrStatus = hongguo.QRStatusExpired
			})
			return
		case hongguo.QRStatusConfirmed:
			if res.Session == nil || strings.TrimSpace(res.Session.Cookie) == "" {
				accountRunOnUI(a, func() {
					if gen != a.loginGen || !a.accountDialogOpen {
						return
					}
					a.qrErr = "未获取到有效登录态，请重新扫码"
				})
				return
			}
			sess := cloneAccountSession(res.Session)
			if strings.TrimSpace(sess.Nickname) == "" {
				sess.Nickname = "红果用户"
			}
			accountRunOnUI(a, func() {
				if gen != a.loginGen || !a.accountDialogOpen {
					return
				}
				a.accountGen++
				_ = saveAccount(sess)
				a.setAccountSession(sess)
				a.closeAccountDialog()
				a.pendingToast = "已登录红果账号：" + sess.Nickname
			})
			return
		default:
			timer.Reset(interval)
		}
	}
}

func accountInitial(nickname string) string {
	s := strings.TrimSpace(nickname)
	if s == "" {
		return "果"
	}
	r, _ := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return "果"
	}
	return string(r)
}

func (a *app) navAccountButton(c *ui.Context) {
	signedIn := a.account != nil && strings.TrimSpace(a.account.Cookie) != ""
	if !signedIn {
		btn := ui.ButtonBase(c.Key("nav-account")).Size(32, 32).Radius(16).Center().
			Label("登录红果账号").Tooltip("登录红果账号")
		btn.Background(withAlpha(colorWhite, uint8(30*b2f(btn.Hovered()))))
		btn.Children(func() {
			ui.Icon(c, iconUser).Size(20, 20).TextColor(map[bool]ui.Color{true: colorWhite, false: colorMuted}[a.accountDialogOpen || btn.Hovered()])
		})
		if btn.Clicked() {
			a.openAccountDialog()
		}
		return
	}

	nick := strings.TrimSpace(a.account.Nickname)
	if nick == "" {
		nick = "红果用户"
	}
	btn := ui.ButtonBase(c.Key("nav-account")).Size(32, 32).Radius(16).Center().
		Label("红果账号").Tooltip("红果账号：" + nick)
	if btn.Hovered() {
		btn.Border(1.5, colorWhite)
	} else {
		btn.Border(1, rgba(255, 255, 255, 70))
	}
	btn.Children(func() {
		ui.Box(c).Size(30, 30).Radius(15).Clip().Center().Background(rgba(229, 9, 20, 190)).Children(func() {
			var shownImg ui.ImageSource
			var fade float32 = 1
			if a.account.Avatar != "" && a.images != nil {
				pic := a.images.Get(c, a.account.Avatar, imgSmall, true)
				if pic.Img != nil {
					shownImg = pic.Img
					fade = pic.Fade
				}
			}
			if shownImg != nil {
				ui.Image(c, shownImg).Fill().Fit(ui.Cover).Opacity(fade)
			} else {
				ui.Text(c, accountInitial(nick)).FontSize(13).FontWeight(800).TextColor(colorWhite).SingleLine()
			}
		})
		ui.Box(c).Absolute().Right(0).Bottom(0).Size(8, 8).Radius(4).
			Background(rgba(52, 199, 89, 255)).Border(1.5, colorBG)
	})
	if btn.Clicked() {
		a.go_("settings")
		a.scroll("settings").Y = 0
	}
}

func (a *app) accountDialog(c *ui.Context) {
	if !a.accountDialogOpen {
		if a.loginCancel != nil || a.qrBitmap != nil {
			a.closeAccountDialog()
		}
		return
	}

	w, _ := c.Size()
	pw := min(max(w-48, 320), 400)

	// Check local expiry against clock so the countdown updates cleanly.
	expired := a.qrStatus == hongguo.QRStatusExpired
	remSec := 0
	if !a.qrLoading && a.qrErr == "" && !expired && a.qrChallenge != nil && !a.qrChallenge.ExpiresAt.IsZero() {
		rem := a.qrChallenge.ExpiresAt.Sub(accountClock())
		if rem <= 0 {
			expired = true
			a.qrStatus = hongguo.QRStatusExpired
		} else {
			remSec = int((rem + time.Second - 1) / time.Second)
			c.After(time.Second)
		}
	}

	ui.DialogBase(c.Key("account-login"), &a.accountDialogOpen, func(backdrop, panel ui.Element) {
		backdrop.Background(rgba(0, 0, 0, 180))
		panel.Width(pw).Radius(16).Clip().Background(rgba(24, 24, 28, 255)).
			Border(1, rgba(255, 255, 255, 28)).Shadow(0, 24, 70, 0, rgba(0, 0, 0, 210)).Label("扫码登录红果账号")

		ui.Column(c).Width(pw).Children(func() {
			// Header
			ui.Row(c).Width(pw).Height(56).Padding(0, 20).Gap(10).AlignItems(ui.Center).
				Background(rgba(255, 255, 255, 8)).Children(func() {
				ui.Icon(c, iconUser).Size(19, 19).TextColor(colorRed)
				ui.Text(c, "扫码登录红果账号").FontSize(16).FontWeight(800)
				ui.Spacer(c)
				closeBtn := ui.ButtonBase(c.Key("account-dialog-close")).Size(32, 32).Radius(16).Center().
					Label("关闭").Tooltip("关闭 (Esc)")
				closeBtn.Background(rgba(255, 255, 255, 14+24*b2f(closeBtn.Hovered())))
				closeBtn.Children(func() { ui.Icon(c, iconClose).Size(16, 16).TextColor(colorWhite) })
				if closeBtn.Clicked() {
					a.closeAccountDialog()
				}
			})

			// Body
			ui.Column(c).Width(pw).Padding(24, 24, 22, 24).Gap(16).AlignItems(ui.Center).Children(func() {
				// Pure white rounded card for crisp dark-theme QR scanning.
				ui.Box(c.Key("account-qr-box")).Size(220, 220).Radius(14).Padding(12).Center().Clip().
					Background(colorWhite).Children(func() {
					switch {
					case a.qrLoading:
						ui.Column(c).Center().Gap(10).Children(func() {
							ui.Spinner(c).FontSize(26).TextColor(rgba(40, 40, 48, 255))
							ui.Text(c, "正在获取二维码…").FontSize(12).TextColor(rgba(90, 90, 98, 255))
						})
					case a.qrErr != "":
						ui.Column(c).Center().Gap(8).Padding(12).Children(func() {
							ui.Icon(c, iconInfo).Size(28, 28).TextColor(colorRed)
							ui.Text(c, "二维码加载失败").FontSize(13).FontWeight(700).TextColor(rgba(30, 30, 36, 255))
						})
					case a.qrBitmap != nil:
						ui.Image(c, a.qrBitmap).Size(196, 196).Fit(ui.Contain)
						if expired {
							ui.Column(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Center().Gap(6).
								Background(rgba(20, 20, 24, 215)).Children(func() {
								ui.Text(c, "二维码已过期").FontSize(15).FontWeight(700).TextColor(colorWhite)
								ui.Text(c, "请点击下方刷新").FontSize(12).TextColor(colorMuted)
							})
						}
					default:
						ui.Spinner(c).FontSize(24).TextColor(rgba(40, 40, 48, 255))
					}
				})

				// Status text
				ui.Column(c).Gap(6).AlignItems(ui.Center).Children(func() {
					switch {
					case a.qrLoading:
						ui.Text(c, "正在连接红果官网获取登录二维码…").FontSize(13).TextColor(colorMuted).TextAlign(ui.Center)
					case a.qrErr != "":
						ui.Text(c, a.qrErr).FontSize(13).TextColor(rgba(255, 130, 135, 255)).TextAlign(ui.Center)
					case expired:
						ui.Text(c, "二维码已过期，请刷新后重新扫码").FontSize(13).TextColor(rgba(255, 190, 120, 255)).TextAlign(ui.Center)
					case a.qrStatus == hongguo.QRStatusScanned:
						ui.Text(c, "已扫码，请在手机端确认登录").FontSize(14).FontWeight(700).
							TextColor(rgba(120, 230, 150, 255)).TextAlign(ui.Center)
					default:
						ui.Text(c, "请使用红果短剧 App 或抖音扫码登录").FontSize(14).FontWeight(600).
							TextColor(colorWhite).TextAlign(ui.Center)
						if remSec > 0 {
							ui.Textf(c, "有效期剩余 %d 秒", remSec).FontSize(12).TextColor(colorFaint).TextAlign(ui.Center)
						}
					}
				})

				// Action button row
				ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
					switch {
					case a.qrErr != "":
						if ui.Button(c.Key("account-qr-retry"), "重试").Clicked() {
							a.refreshQRCode()
						}
					case expired:
						if ui.Button(c.Key("account-qr-refresh"), "刷新二维码").Clicked() {
							a.refreshQRCode()
						}
					case !a.qrLoading:
						if ui.Button(c.Key("account-qr-refresh-now"), "刷新二维码").Clicked() {
							a.refreshQRCode()
						}
					}
				})

				ui.Text(c, "登录后可在播放器内发送红果官方时间轴弹幕，会话仅保存在本机").
					FontSize(11).TextColor(colorFaint).TextAlign(ui.Center)
			})
		})
	})

	// Handle backdrop click or Escape dismissal cleanly.
	if !a.accountDialogOpen {
		a.closeAccountDialog()
	}
}
