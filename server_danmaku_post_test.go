package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smovie/internal/hongguo"
)

func TestServerAccountStatusAndLogin(t *testing.T) {
	t.Run("nil callbacks degrade gracefully", func(t *testing.T) {
		srv, err := startMediaServer(nil, playerEvents{})
		if err != nil {
			t.Fatal(err)
		}

		res, err := http.Get(srv.base + "/account/status")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /account/status status = %d, want 200", res.StatusCode)
		}
		var st playerAccountState
		if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		if st.SignedIn || st.Nickname != "" {
			t.Fatalf("got %+v, want signed out state", st)
		}

		loginRes, err := http.Post(srv.base+"/account/login", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer loginRes.Body.Close()
		if loginRes.StatusCode != http.StatusNoContent {
			t.Fatalf("POST /account/login status = %d, want 204", loginRes.StatusCode)
		}
	})

	t.Run("wired callbacks return state and invoke login", func(t *testing.T) {
		var loginCalls atomic.Int32
		srv, err := startMediaServer(nil, playerEvents{
			accountStatus: func() playerAccountState {
				return playerAccountState{SignedIn: true, Nickname: "红果观众"}
			},
			openLogin: func() {
				loginCalls.Add(1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := http.Get(srv.base + "/account/status")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var st playerAccountState
		if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		if !st.SignedIn || st.Nickname != "红果观众" {
			t.Fatalf("got %+v, want signed in with nickname", st)
		}

		loginRes, err := http.Post(srv.base+"/account/login", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer loginRes.Body.Close()
		if loginRes.StatusCode != http.StatusNoContent || loginCalls.Load() != 1 {
			t.Fatalf("status=%d calls=%d", loginRes.StatusCode, loginCalls.Load())
		}
	})
}

func TestServerPostDanmakuSuccessAndOrderedCacheAppend(t *testing.T) {
	oldFetch := fetchDanmaku
	t.Cleanup(func() { fetchDanmaku = oldFetch })

	fetchDanmaku = func(ctx context.Context, sid, vid string) ([]hongguo.Danmaku, error) {
		return []hongguo.Danmaku{
			{Time: 2.0, Text: "前排", Color: "#FFFFFF"},
			{Time: 10.5, Text: "高能", Color: "#FFFFFF"},
		}, nil
	}

	var gotReq playerDanmakuPost
	srv, err := startMediaServer(nil, playerEvents{
		postDanmaku: func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("expected context deadline on postDanmaku")
			}
			gotReq = req
			return hongguo.Danmaku{
				Time:  5.25,
				Text:  req.Text,
				Color: "#FFFFFF",
			}, "cmt-998877", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Prime the danmaku cache for vid=200001.
	initial, err := srv.episodeDanmaku("100001", "200001")
	if err != nil || len(initial) != 2 {
		t.Fatalf("initial danmaku: len=%d err=%v", len(initial), err)
	}

	payload := `{"seriesId":"100001","vid":"200001","text":"  反转太绝了  ","offsetMs":5250,"durationMs":60000}`
	res, err := http.Post(srv.base+"/danmaku", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("POST /danmaku status=%d body=%s", res.StatusCode, b)
	}

	var resp struct {
		OK        bool            `json:"ok"`
		CommentID string          `json:"commentId"`
		Item      hongguo.Danmaku `json:"item"`
	}
	if err := json.NewDecoder(res.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.CommentID != "cmt-998877" || resp.Item.Text != "反转太绝了" || resp.Item.Time != 5.25 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if gotReq.Text != "反转太绝了" || gotReq.SeriesID != "100001" || gotReq.VID != "200001" || gotReq.OffsetMS != 5250 || gotReq.DurationMS != 60000 {
		t.Fatalf("unexpected forwarded request: %+v", gotReq)
	}

	// Verify the cached danmaku list now contains the posted item in ascending Time order.
	getRes, err := http.Get(srv.base + "/danmaku?s=100001&v=200001")
	if err != nil {
		t.Fatal(err)
	}
	defer getRes.Body.Close()
	var listResp struct {
		Items []hongguo.Danmaku `json:"items"`
	}
	if err := json.NewDecoder(getRes.Body).Decode(&listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 3 {
		t.Fatalf("got %d items, want 3: %+v", len(listResp.Items), listResp.Items)
	}
	wantTexts := []string{"前排", "反转太绝了", "高能"}
	for i, want := range wantTexts {
		if listResp.Items[i].Text != want {
			t.Fatalf("item[%d] = %+v, want text %q", i, listResp.Items[i], want)
		}
	}
}

func TestServerPostDanmakuValidationAndErrors(t *testing.T) {
	t.Run("invalid payloads return 400 INVALID", func(t *testing.T) {
		var called atomic.Int32
		srv, err := startMediaServer(nil, playerEvents{
			postDanmaku: func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
				called.Add(1)
				return hongguo.Danmaku{}, "", nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		longText := strings.Repeat("赞", 51)
		oversized := fmt.Sprintf(`{"seriesId":"123456","vid":"654321","text":"%s"}`, strings.Repeat("a", 9000))
		cases := []struct {
			name string
			body string
		}{
			{name: "bad json", body: `{not-json`},
			{name: "bad seriesId", body: `{"seriesId":"abc","vid":"654321","text":"好看"}`},
			{name: "bad vid", body: `{"seriesId":"123456","vid":"","text":"好看"}`},
			{name: "empty text", body: `{"seriesId":"123456","vid":"654321","text":"   "}`},
			{name: "too many runes", body: fmt.Sprintf(`{"seriesId":"123456","vid":"654321","text":%q}`, longText)},
			{name: "control char", body: "{\"seriesId\":\"123456\",\"vid\":\"654321\",\"text\":\"hi\\u0007\"}"},
			{name: "body over 8192 bytes", body: oversized},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res, err := http.Post(srv.base+"/danmaku", "application/json", strings.NewReader(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusBadRequest {
					t.Fatalf("status=%d, want 400", res.StatusCode)
				}
				var out struct {
					OK    bool   `json:"ok"`
					Code  string `json:"code"`
					Error string `json:"error"`
				}
				if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
					t.Fatal(err)
				}
				if out.OK || out.Code != "INVALID" || out.Error == "" {
					t.Fatalf("unexpected body: %+v", out)
				}
			})
		}
		if called.Load() != 0 {
			t.Fatalf("postDanmaku was called %d times on invalid inputs", called.Load())
		}
	})

	t.Run("nil postDanmaku returns 401 AUTH_REQUIRED", func(t *testing.T) {
		srv, err := startMediaServer(nil, playerEvents{})
		if err != nil {
			t.Fatal(err)
		}
		body := `{"seriesId":"123456","vid":"654321","text":"测试弹幕","offsetMs":1000,"durationMs":30000}`
		res, err := http.Post(srv.base+"/danmaku", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status=%d, want 401", res.StatusCode)
		}
		var out struct {
			OK    bool   `json:"ok"`
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.OK || out.Code != "AUTH_REQUIRED" || out.Error == "" {
			t.Fatalf("unexpected response: %+v", out)
		}
	})

	t.Run("errPlayerAuthRequired strips prefix and redacts secrets", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			err     error
			want    string
			forbids []string
		}{
			{
				name:    "bare sentinel falls back to chinese default",
				err:     errPlayerAuthRequired,
				want:    "请先登录红果账号",
				forbids: []string{"player auth required"},
			},
			{
				name:    "wrapped prefix is stripped cleanly",
				err:     fmt.Errorf("%w: 红果账号会话已过期，请重新扫码登录", errPlayerAuthRequired),
				want:    "红果账号会话已过期，请重新扫码登录",
				forbids: []string{"player auth required"},
			},
			{
				name:    "auth error redacts cookie and url",
				err:     fmt.Errorf("%w: https://hongguoduanju.com/check sessionid=secret123", errPlayerAuthRequired),
				want:    "[地址] sessionid=[已隐藏]",
				forbids: []string{"player auth required", "secret123", "hongguoduanju.com"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, err := startMediaServer(nil, playerEvents{
					postDanmaku: func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
						return hongguo.Danmaku{}, "", tc.err
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				body := `{"seriesId":"123456","vid":"654321","text":"测试弹幕","offsetMs":1000,"durationMs":30000}`
				res, err := http.Post(srv.base+"/danmaku", "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusUnauthorized {
					t.Fatalf("status=%d, want 401", res.StatusCode)
				}
				var out struct {
					OK    bool   `json:"ok"`
					Code  string `json:"code"`
					Error string `json:"error"`
				}
				if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
					t.Fatal(err)
				}
				if out.OK || out.Code != "AUTH_REQUIRED" || out.Error != tc.want {
					t.Fatalf("got %+v, want error %q", out, tc.want)
				}
				for _, f := range tc.forbids {
					if strings.Contains(out.Error, f) {
						t.Errorf("error %q leaked forbidden substring %q", out.Error, f)
					}
				}
			})
		}
	})

	t.Run("upstream error returns 502 ERROR and redacts credentials", func(t *testing.T) {
		srv, err := startMediaServer(nil, playerEvents{
			postDanmaku: func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
				return hongguo.Danmaku{}, "", errors.New("POST https://api5-normal-sinfonlinea.fqnovel.com/add failed: Cookie: sessionid_ss=topsecret99; passport_csrf_token=csrf88")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		body := `{"seriesId":"123456","vid":"654321","text":"测试弹幕","offsetMs":1000,"durationMs":30000}`
		res, err := http.Post(srv.base+"/danmaku", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusBadGateway {
			t.Fatalf("status=%d, want 502", res.StatusCode)
		}
		var out struct {
			OK    bool   `json:"ok"`
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.OK || out.Code != "ERROR" || out.Error == "" {
			t.Fatalf("unexpected response: %+v", out)
		}
		for _, leaked := range []string{"topsecret99", "csrf88", "fqnovel.com"} {
			if strings.Contains(out.Error, leaked) {
				t.Fatalf("502 error leaked %q: %q", leaked, out.Error)
			}
		}
	})
}

func TestServerDanmakuConcurrentReadAndAppend(t *testing.T) {
	oldFetch := fetchDanmaku
	t.Cleanup(func() { fetchDanmaku = oldFetch })

	fetchDanmaku = func(ctx context.Context, sid, vid string) ([]hongguo.Danmaku, error) {
		return []hongguo.Danmaku{{Time: 1.0, Text: "init", Color: "#FFFFFF"}}, nil
	}

	srv, err := startMediaServer(nil, playerEvents{
		postDanmaku: func(ctx context.Context, req playerDanmakuPost) (hongguo.Danmaku, string, error) {
			return hongguo.Danmaku{Time: float64(req.OffsetMS) / 1000.0, Text: req.Text, Color: "#FFFFFF"}, "id", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.episodeDanmaku("100", "200"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			payload, _ := json.Marshal(playerDanmakuPost{
				SeriesID:   "100",
				VID:        "200",
				Text:       fmt.Sprintf("并发弹幕%d", n),
				OffsetMS:   int64((n + 1) * 1000),
				DurationMS: 60000,
			})
			res, err := http.Post(srv.base+"/danmaku", "application/json", bytes.NewReader(payload))
			if err != nil {
				t.Errorf("post failed: %v", err)
				return
			}
			res.Body.Close()
		}(i)
		go func() {
			defer wg.Done()
			items, err := srv.episodeDanmaku("100", "200")
			if err != nil || len(items) == 0 {
				t.Errorf("read failed: len=%d err=%v", len(items), err)
			}
		}()
	}
	wg.Wait()

	items, err := srv.episodeDanmaku("100", "200")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 11 {
		t.Fatalf("got %d items, want 11", len(items))
	}
	for i := 1; i < len(items); i++ {
		if items[i].Time < items[i-1].Time {
			t.Fatalf("items not sorted at %d: %+v", i, items)
		}
	}

	// Ensure appending while a load is still in flight does not race or panic.
	block := make(chan struct{})
	fetchDanmaku = func(ctx context.Context, sid, vid string) ([]hongguo.Danmaku, error) {
		<-block
		return []hongguo.Danmaku{{Time: 3.0, Text: "loaded", Color: "#FFFFFF"}}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = srv.episodeDanmaku("100", "201")
	}()
	time.Sleep(20 * time.Millisecond)
	srv.appendDanmaku("201", hongguo.Danmaku{Time: 1.0, Text: "early", Color: "#FFFFFF"})
	close(block)
	<-done
}

func TestPlayerHTMLContainsDanmakuComposeAndHooks(t *testing.T) {
	srv, err := startMediaServer(nil, playerEvents{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(srv.playerURL())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /player status = %d, want 200", res.StatusCode)
	}
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)

	mustContain := []string{
		`<div id="dm-bar">`,
		`<i class="dm-sep" aria-hidden="true"></i>`,
		`<form id="dm-form" autocomplete="off">`,
		`<input id="dm-input" type="text" maxlength="50"`,
		`<button type="submit" id="dm-send">`,
		`class="dm-ico"`,
		`class="dm-lbl"`,
		`#dm-form:focus-within,#dm-form.has-text{width:236px}`,
		`#dm-form.has-text #dm-send:not([disabled]){background:#e50914;color:#fff}`,
		`syncDanmakuText()`,
		`dmTyping()`,
		`compositionstart`,
		`compositionend`,
		`isComposing`,
		`fetch('/account/status')`,
		`post('/account/login')`,
		`fetch('/danmaku'`,
		`account: st => applyAccount(st)`,
		`dm-mine`,
		`AUTH_REQUIRED`,
		`body.feed #dm-form{display:none}`,
		`@media (max-width:740px){`,
		`if (Date.now() - dmCompAt < 80) {`,
		`if (dmTyping()) dmInput.blur();`,
		`document.body.classList.remove('dm-typing');`,
	}
	for _, needle := range mustContain {
		if !strings.Contains(html, needle) {
			t.Errorf("GET /player HTML missing expected fragment %q", needle)
		}
	}
}
