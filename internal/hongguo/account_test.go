package hongguo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// setupAccountTestEnv redirects account endpoints, HTTP client, clock, and
// device registration to isolated test doubles and restores them on cleanup.
func setupAccountTestEnv(t *testing.T, srv *httptest.Server, fixedNow time.Time, regFn func(context.Context) (*device, error)) {
	t.Helper()
	oldWebBase := accountWebBase
	oldAPIHost := accountAPIHost
	oldProfileHost := accountProfileHost
	oldScheme := accountAPIScheme
	oldClient := accountHTTPClient
	oldNow := accountNow
	oldReg := accountRegisterDevice

	accountDeviceMu.Lock()
	oldDev := accountDevice
	accountDevice = nil
	accountDeviceMu.Unlock()

	if srv != nil {
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("parse test server url: %v", err)
		}
		accountWebBase = srv.URL
		accountAPIHost = u.Host
		accountProfileHost = u.Host
		accountAPIScheme = u.Scheme
		accountHTTPClient = srv.Client()
	}
	if !fixedNow.IsZero() {
		accountNow = func() time.Time { return fixedNow }
	}
	if regFn != nil {
		accountRegisterDevice = regFn
	} else {
		accountRegisterDevice = func(context.Context) (*device, error) {
			return &device{
				DeviceID: "7312345678901234567",
				IID:      "7312345678901234568",
				CDID:     "11111111-2222-4333-8444-555555555555",
			}, nil
		}
	}

	t.Cleanup(func() {
		accountWebBase = oldWebBase
		accountAPIHost = oldAPIHost
		accountProfileHost = oldProfileHost
		accountAPIScheme = oldScheme
		accountHTTPClient = oldClient
		accountNow = oldNow
		accountRegisterDevice = oldReg
		accountDeviceMu.Lock()
		accountDevice = oldDev
		accountDeviceMu.Unlock()
	})
}

func TestStartQRLogin(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02, 0x03}
	b64PNG := base64.StdEncoding.EncodeToString(pngBytes)
	fixedNow := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name       string
		qrcode     string
		expireTime any
		wantTTL    time.Duration
	}{
		{
			name:       "data URL and unix timestamp",
			qrcode:     "data:image/png;base64," + b64PNG,
			expireTime: fixedNow.Unix() + 240,
			wantTTL:    240 * time.Second,
		},
		{
			name:       "raw base64 and relative seconds clamped high",
			qrcode:     b64PNG,
			expireTime: 9999,
			wantTTL:    600 * time.Second,
		},
		{
			name:       "past unix timestamp clamped to 1s",
			qrcode:     "data:image/png;base64," + b64PNG,
			expireTime: fixedNow.Unix() - 50,
			wantTTL:    1 * time.Second,
		},
		{
			name:       "missing expire_time defaults to 180s",
			qrcode:     "data:image/png;base64," + b64PNG,
			expireTime: 0,
			wantTTL:    180 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotQuery url.Values
			var gotReferer, gotOrigin string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/passport/web/get_qrcode/" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				gotQuery = r.URL.Query()
				gotReferer = r.Header.Get("Referer")
				gotOrigin = r.Header.Get("Origin")
				http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "init-ttwid"})
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"message":"success","data":{"token":"qr-tok-123","qrcode":%q,"expire_time":%v}}`, tc.qrcode, tc.expireTime)
			}))
			defer srv.Close()
			setupAccountTestEnv(t, srv, fixedNow, nil)

			ch, err := StartQRLogin(context.Background())
			if err != nil {
				t.Fatalf("StartQRLogin error: %v", err)
			}
			if ch.Token != "qr-tok-123" {
				t.Fatalf("token = %q, want qr-tok-123", ch.Token)
			}
			if !bytes.Equal(ch.PNGData, pngBytes) {
				t.Fatalf("PNGData mismatch: got %x, want %x", ch.PNGData, pngBytes)
			}
			if gotTTL := ch.ExpiresAt.Sub(fixedNow); gotTTL != tc.wantTTL {
				t.Fatalf("TTL = %v, want %v", gotTTL, tc.wantTTL)
			}
			for _, kv := range accountWebCommonQuery {
				if got := gotQuery.Get(kv[0]); got != kv[1] {
					t.Errorf("query %s = %q, want %q", kv[0], got, kv[1])
				}
			}
			if gotQuery.Get("next") != srv.URL+"/" {
				t.Errorf("next = %q, want %q", gotQuery.Get("next"), srv.URL+"/")
			}
			if gotReferer != srv.URL+"/" || gotOrigin != srv.URL {
				t.Errorf("Referer=%q Origin=%q, want %q / %q", gotReferer, gotOrigin, srv.URL+"/", srv.URL)
			}
			if ch.cookies == nil || ch.cookies.get("ttwid") != "init-ttwid" {
				t.Errorf("expected initial Set-Cookie absorbed into challenge jar")
			}
		})
	}
}

func TestPollQRLoginStateMachine(t *testing.T) {
	fixedNow := time.Unix(1_700_000_000, 0)
	pngB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a})
	var pollStep atomic.Int32
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/passport/web/get_qrcode/":
			http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "step0"})
			fmt.Fprintf(w, `{"message":"success","data":{"token":"tok-flow","qrcode":"data:image/png;base64,%s","expire_time":180}}`, pngB64)
		case "/passport/web/check_qrconnect/":
			if got := r.URL.Query().Get("token"); got != "tok-flow" {
				t.Errorf("poll token = %q, want tok-flow", got)
			}
			if !strings.Contains(r.Header.Get("Cookie"), "ttwid=step0") {
				t.Errorf("missing initial cookie on poll: %q", r.Header.Get("Cookie"))
			}
			switch pollStep.Add(1) {
			case 1:
				fmt.Fprint(w, `{"message":"success","data":{"status":"1"}}`)
			case 2:
				fmt.Fprint(w, `{"message":"success","data":{"status":"2"}}`)
			default:
				fmt.Fprintf(w, `{"message":"success","data":{"status":"3","redirect_url":"%s/sso/step1"}}`, srvURL)
			}
		case "/sso/step1":
			http.SetCookie(w, &http.Cookie{Name: "passport_csrf_token", Value: "csrf-abc"})
			w.Header().Set("Location", "/sso/step2")
			w.WriteHeader(http.StatusFound)
		case "/sso/step2":
			if !strings.Contains(r.Header.Get("Cookie"), "passport_csrf_token=csrf-abc") {
				t.Errorf("redirect hop 2 missing hop 1 cookie: %q", r.Header.Get("Cookie"))
			}
			http.SetCookie(w, &http.Cookie{Name: "sessionid_ss", Value: "sess-xyz"})
			w.WriteHeader(http.StatusOK)
		case "/passport/account/info/v2/":
			if !strings.Contains(r.Header.Get("Cookie"), "sessionid_ss=sess-xyz") {
				t.Errorf("verify missing session cookie: %q", r.Header.Get("Cookie"))
			}
			// Large 64-bit integer user_id exceeding IEEE-754 float64 precision (2^53).
			fmt.Fprint(w, `{"message":"success","data":{"user_id":7312345678901234567,"screen_name":"用户987654"}}`)
		case "/reading/user/info/v1/":
			if r.Header.Get("x-tt-passport-csrf-token") != "csrf-abc" {
				t.Errorf("enrich csrf header = %q, want csrf-abc", r.Header.Get("x-tt-passport-csrf-token"))
			}
			fmt.Fprint(w, `{"code":0,"data":{"ugc_user":{"base_info":{"user_name":"红果影迷","user_avatar":"//p3-novel.byteimg.com/avatar.png"}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL
	setupAccountTestEnv(t, srv, fixedNow, nil)

	ch, err := StartQRLogin(context.Background())
	if err != nil {
		t.Fatalf("StartQRLogin: %v", err)
	}

	res1, err := PollQRLogin(context.Background(), ch)
	if err != nil || res1.Status != QRStatusPending {
		t.Fatalf("step 1 = (%+v, %v), want pending", res1, err)
	}

	res2, err := PollQRLogin(context.Background(), ch)
	if err != nil || res2.Status != QRStatusScanned {
		t.Fatalf("step 2 = (%+v, %v), want scanned", res2, err)
	}

	res3, err := PollQRLogin(context.Background(), ch)
	if err != nil {
		t.Fatalf("step 3 error: %v", err)
	}
	if res3.Status != QRStatusConfirmed || res3.Session == nil {
		t.Fatalf("step 3 = %+v, want confirmed with session", res3)
	}
	if res3.Session.UserID != "7312345678901234567" {
		t.Errorf("UserID = %q, want exact large integer 7312345678901234567", res3.Session.UserID)
	}
	if res3.Session.Nickname != "红果影迷" {
		t.Errorf("Nickname = %q, want enriched 红果影迷", res3.Session.Nickname)
	}
	if res3.Session.Avatar != "https://p3-novel.byteimg.com/avatar.png" {
		t.Errorf("Avatar = %q, want https://p3-novel.byteimg.com/avatar.png", res3.Session.Avatar)
	}
	if !strings.Contains(res3.Session.Cookie, "sessionid_ss=sess-xyz") {
		t.Errorf("Cookie = %q, expected sessionid_ss", res3.Session.Cookie)
	}
}

func TestPollQRLoginEnrichFailureDoesNotBlock(t *testing.T) {
	fixedNow := time.Unix(1_700_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/passport/web/check_qrconnect/":
			http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "s-ok"})
			fmt.Fprint(w, `{"message":"success","data":{"status":"confirmed"}}`)
		case "/passport/account/info/v2/":
			fmt.Fprint(w, `{"message":"success","data":{"user_id_str":"7312345678901234569","screen_name":"官网昵称"}}`)
		case "/reading/user/info/v1/":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setupAccountTestEnv(t, srv, fixedNow, nil)

	ch := &QRLoginChallenge{Token: "tok", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("")}
	res, err := PollQRLogin(context.Background(), ch)
	if err != nil {
		t.Fatalf("PollQRLogin should succeed despite enrich failure, got: %v", err)
	}
	if res.Status != QRStatusConfirmed || res.Session == nil || res.Session.Nickname != "官网昵称" {
		t.Fatalf("unexpected poll result: %+v", res)
	}
}

func TestPollQRLoginExpired(t *testing.T) {
	fixedNow := time.Unix(1_700_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"message":"success","data":{"status":"5"}}`)
	}))
	defer srv.Close()
	setupAccountTestEnv(t, srv, fixedNow, nil)

	// Local expiration short-circuits before hitting server.
	expiredLocal := &QRLoginChallenge{Token: "t1", ExpiresAt: fixedNow.Add(-time.Second)}
	res, err := PollQRLogin(context.Background(), expiredLocal)
	if err != nil || res.Status != QRStatusExpired {
		t.Fatalf("local expired = (%+v, %v), want QRStatusExpired", res, err)
	}

	// Server status=5 reports expired.
	validLocal := &QRLoginChallenge{Token: "t2", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("")}
	res, err = PollQRLogin(context.Background(), validLocal)
	if err != nil || res.Status != QRStatusExpired {
		t.Fatalf("server expired = (%+v, %v), want QRStatusExpired", res, err)
	}
}

func TestPollQRLoginRedirectSecurityAndLimit(t *testing.T) {
	// Unit check of production redirect allowlist.
	prodBase, _ := url.Parse(defaultAccountWebBase)
	allowed := []string{
		"https://hongguoduanju.com/callback",
		"https://hongguoduanju.com:443/callback",
		"https://sso.hongguoduanju.com/auth?ok=1",
		"https://a.b.hongguoduanju.com/",
	}
	for _, raw := range allowed {
		u, _ := url.Parse(raw)
		if !isAllowedQRRedirect(u, prodBase) {
			t.Errorf("expected %s to be allowed", raw)
		}
	}
	blocked := []string{
		"http://hongguoduanju.com/callback",
		"https://hongguoduanju.com:8443/callback",
		"https://user:pass@hongguoduanju.com/callback",
		"https://user@sso.hongguoduanju.com/callback",
		"https://evil.com/steal",
		"https://hongguoduanju.com.evil.com/steal",
		"https://fakehongguoduanju.com/steal",
		"javascript:alert(1)",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		u, _ := url.Parse(raw)
		if isAllowedQRRedirect(u, prodBase) {
			t.Errorf("expected %s to be blocked", raw)
		}
	}

	fixedNow := time.Unix(1_700_000_000, 0)

	t.Run("rejects external redirect host", func(t *testing.T) {
		evilHit := false
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer evilSrv.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"message":"success","data":{"status":"3","redirect_url":%q}}`, evilSrv.URL+"/steal")
		}))
		defer srv.Close()
		setupAccountTestEnv(t, srv, fixedNow, nil)

		ch := &QRLoginChallenge{Token: "tok", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("sessionid=secret")}
		_, err := PollQRLogin(context.Background(), ch)
		if err == nil {
			t.Fatal("expected error for untrusted redirect host")
		}
		if evilHit {
			t.Fatal("cookie leaked to untrusted redirect server")
		}
	})

	t.Run("allows 5 redirects and rejects 6th", func(t *testing.T) {
		maxHops := 5
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/passport/web/check_qrconnect/":
				fmt.Fprintf(w, `{"message":"success","data":{"status":"3","redirect_url":"/hop/0"}}`)
			case strings.HasPrefix(r.URL.Path, "/hop/"):
				n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
				if n < maxHops {
					w.Header().Set("Location", fmt.Sprintf("/hop/%d", n+1))
					w.WriteHeader(http.StatusFound)
					return
				}
				http.SetCookie(w, &http.Cookie{Name: "sessionid", Value: "after5"})
				w.WriteHeader(http.StatusOK)
			case r.URL.Path == "/passport/account/info/v2/":
				fmt.Fprint(w, `{"message":"success","data":{"user_id_str":"7312345678901234570","screen_name":"五跳成功"}}`)
			case r.URL.Path == "/reading/user/info/v1/":
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		setupAccountTestEnv(t, srv, fixedNow, nil)

		ch := &QRLoginChallenge{Token: "tok", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("")}
		res, err := PollQRLogin(context.Background(), ch)
		if err != nil || res.Status != QRStatusConfirmed {
			t.Fatalf("5 redirects should succeed, got (%+v, %v)", res, err)
		}

		maxHops = 6
		ch2 := &QRLoginChallenge{Token: "tok2", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("")}
		if _, err := PollQRLogin(context.Background(), ch2); err == nil || !strings.Contains(err.Error(), "跳转次数过多") {
			t.Fatalf("6 redirects should fail with redirect limit error, got: %v", err)
		}
	})
}

func TestVerifyAccountCookieErrorsAndPrecision(t *testing.T) {
	if _, err := VerifyAccountCookie(context.Background(), "   "); !errors.Is(err, ErrAccountNotSignedIn) {
		t.Fatalf("empty cookie err = %v, want ErrAccountNotSignedIn", err)
	}

	cases := []struct {
		name     string
		status   int
		body     string
		wantExp  bool
		wantUID  string
		wantNick string
	}{
		{
			name:     "prefer user_id_str over user_id",
			status:   http.StatusOK,
			body:     `{"message":"success","data":{"user_id":12345,"user_id_str":"7398765432109876543","screen_name":"<b>大号</b>"}}`,
			wantUID:  "7398765432109876543",
			wantNick: "大号",
		},
		{
			name:    "http 401 returns ErrAccountExpired",
			status:  http.StatusUnauthorized,
			body:    `{}`,
			wantExp: true,
		},
		{
			name:    "http 403 returns ErrAccountExpired",
			status:  http.StatusForbidden,
			body:    `{}`,
			wantExp: true,
		},
		{
			name:    "business code 1009 returns ErrAccountExpired",
			status:  http.StatusOK,
			body:    `{"message":"error","data":{"error_code":1009,"description":"session expired"}}`,
			wantExp: true,
		},
		{
			name:    "missing user_id returns ErrAccountExpired",
			status:  http.StatusOK,
			body:    `{"message":"success","data":{"screen_name":"匿名"}}`,
			wantExp: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			setupAccountTestEnv(t, srv, time.Unix(1_700_000_000, 0), nil)

			sess, err := VerifyAccountCookie(context.Background(), "sessionid=abc")
			if tc.wantExp {
				if !errors.Is(err, ErrAccountExpired) {
					t.Fatalf("err = %v, want ErrAccountExpired", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if sess.UserID != tc.wantUID || sess.Nickname != tc.wantNick {
				t.Fatalf("got (%q, %q), want (%q, %q)", sess.UserID, sess.Nickname, tc.wantUID, tc.wantNick)
			}
		})
	}
}

func TestEnrichAccountProfileSignedHeadersAndDeviceRetry(t *testing.T) {
	fixedNow := time.Unix(1_700_000_123, 456_000_000)
	var regCount atomic.Int32
	var reqCount atomic.Int32
	var capturedReq *http.Request

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			// Simulate empty response triggering single device reset + retry.
			w.WriteHeader(http.StatusOK)
			return
		}
		capturedReq = r.Clone(context.Background())
		fmt.Fprint(w, `{"code":0,"data":{"user_info":{"base_info":{"user_name":"真实昵称","avatar_url":"https://img.example.com/a.webp"}}}}`)
	}))
	defer srv.Close()

	setupAccountTestEnv(t, srv, fixedNow, func(context.Context) (*device, error) {
		c := regCount.Add(1)
		return &device{
			DeviceID: fmt.Sprintf("731234567890123456%d", c),
			IID:      fmt.Sprintf("731234567890123457%d", c),
			CDID:     "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		}, nil
	})

	sess := &AccountSession{
		Cookie:   "sessionid=s1; passport_csrf_token=csrf789",
		UserID:   "7312345678901234567",
		Nickname: "用户123456",
	}
	if err := EnrichAccountProfile(context.Background(), sess); err != nil {
		t.Fatalf("EnrichAccountProfile: %v", err)
	}
	if regCount.Load() != 2 || reqCount.Load() != 2 {
		t.Fatalf("regCount=%d reqCount=%d, want 2/2", regCount.Load(), reqCount.Load())
	}
	if sess.Nickname != "真实昵称" || sess.Avatar != "https://img.example.com/a.webp" {
		t.Fatalf("session not enriched: %+v", sess)
	}
	if capturedReq == nil {
		t.Fatal("missing captured request")
	}

	// Verify read profile uses 72232 / 7.2.2.32 and required signing headers.
	q := capturedReq.URL.Query()
	if q.Get("version_code") != "72232" || q.Get("version_name") != "7.2.2.32" {
		t.Errorf("read version = %s/%s, want 72232/7.2.2.32", q.Get("version_code"), q.Get("version_name"))
	}
	if capturedReq.Header.Get("x-ss-stub") != "" || capturedReq.Header.Get("Content-Type") != "" {
		t.Errorf("GET request should not set x-ss-stub or Content-Type")
	}
	ts := uint32(fixedNow.Unix())
	wantLadon := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, ts))
	wantArgus := base64.StdEncoding.EncodeToString(binary.LittleEndian.AppendUint32(nil, ts))
	if capturedReq.Header.Get("x-ladon") != wantLadon {
		t.Errorf("x-ladon = %q, want %q", capturedReq.Header.Get("x-ladon"), wantLadon)
	}
	if capturedReq.Header.Get("x-argus") != wantArgus {
		t.Errorf("x-argus = %q, want %q", capturedReq.Header.Get("x-argus"), wantArgus)
	}
	if capturedReq.Header.Get("x-tt-passport-csrf-token") != "csrf789" {
		t.Errorf("csrf = %q, want csrf789", capturedReq.Header.Get("x-tt-passport-csrf-token"))
	}
	if _, exists := capturedReq.Header["X-Tt-Dt"]; !exists {
		t.Errorf("expected x-tt-dt header present")
	}
	for _, h := range []string{"x-khronos", "x-gorgon", "x-helios", "x-medusa", "x-ss-req-ticket", "x-tt-request-tag", "sdk-version", "passport-sdk-version", "x-xs-from-web"} {
		if capturedReq.Header.Get(h) == "" {
			t.Errorf("missing required header %s", h)
		}
	}
}

func TestRedactAccountError(t *testing.T) {
	if got := RedactAccountError(nil); got != "" {
		t.Fatalf("RedactAccountError(nil) = %q, want empty", got)
	}
	raw := errors.New("GET https://hongguoduanju.com/passport?token=abc failed:\n" +
		"Cookie: sessionid=secret1; sessionid_ss=secret2; sid_tt=secret3; sid_guard=secret4\n" +
		"Authorization: Bearer topsecret\n" +
		"x-tt-token: ttsecret\n" +
		"uid_tt=u1; uid_tt_ss=u2; odin_tt=o1; passport_csrf_token=csrf1")
	got := RedactAccountError(raw)
	for _, leaked := range []string{
		"https://hongguoduanju.com",
		"secret1", "secret2", "secret3", "secret4",
		"topsecret", "ttsecret", "u1", "u2", "o1", "csrf1",
	} {
		if strings.Contains(got, leaked) {
			t.Errorf("redacted output still contains %q: %s", leaked, got)
		}
	}
	if !strings.Contains(got, "[地址]") || !strings.Contains(got, "[已隐藏]") {
		t.Errorf("expected redaction placeholders in %q", got)
	}
}

func TestAccountConcurrentPollAndEnrich(t *testing.T) {
	fixedNow := time.Unix(1_700_000_000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/passport/web/check_qrconnect/":
			http.SetCookie(w, &http.Cookie{Name: "ttwid", Value: "concurrent"})
			fmt.Fprint(w, `{"message":"success","data":{"status":"1"}}`)
		case "/reading/user/info/v1/":
			fmt.Fprint(w, `{"code":0,"data":{"user_name":"并发用户"}}`)
		}
	}))
	defer srv.Close()
	setupAccountTestEnv(t, srv, fixedNow, nil)

	ch := &QRLoginChallenge{Token: "tok", ExpiresAt: fixedNow.Add(time.Minute), cookies: newAccountCookieJar("")}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := PollQRLogin(context.Background(), ch); err != nil {
				t.Errorf("concurrent PollQRLogin: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			s := &AccountSession{Cookie: "sessionid=abc", UserID: "7312345678901234567"}
			if err := EnrichAccountProfile(context.Background(), s); err != nil {
				t.Errorf("concurrent EnrichAccountProfile: %v", err)
			}
		}()
	}
	wg.Wait()
}
