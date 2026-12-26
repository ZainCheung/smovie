package hongguo

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPostDanmakuSuccessAndSignature(t *testing.T) {
	fixedNow := time.Unix(1_700_123_456, 789_000_000)
	var gotMethod, gotPath, gotRawQuery string
	var gotHeaders http.Header
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotRawQuery = r.URL.RawQuery
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"comment":{"comment_id":7498765432109876543}}}`)
	}))
	defer srv.Close()
	setupAccountTestEnv(t, srv, fixedNow, nil)

	res, err := PostDanmaku(context.Background(), "sessionid=my-sess; passport_csrf_token=csrf-xyz", PostDanmakuRequest{
		SeriesID:   "7312345678901234567",
		VID:        "7312345678901234568",
		Text:       "  这段反转太精彩了！  ",
		OffsetMS:   12345,
		DurationMS: 60000,
	})
	if err != nil {
		t.Fatalf("PostDanmaku error: %v", err)
	}
	if res.CommentID != "7498765432109876543" {
		t.Errorf("CommentID = %q, want 7498765432109876543", res.CommentID)
	}
	if res.Item.Text != "这段反转太精彩了！" || res.Item.Color != "#FFFFFF" || res.Item.Time != 12.345 {
		t.Errorf("Item = %+v, want {Time:12.345 Text:这段反转太精彩了！ Color:#FFFFFF}", res.Item)
	}
	if gotMethod != http.MethodPost || gotPath != "/novel/commentapi/comment/add/v1/" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}

	// Verify write signing profile 73932 / 7.3.9.32 and Medusa branch 0.
	q, err := urlParseQueryStrict(gotRawQuery)
	if err != nil {
		t.Fatalf("parse query: %v", err)
	}
	for k, want := range map[string]string{
		"version_code":          "73932",
		"version_name":          "7.3.9.32",
		"manifest_version_code": "73932",
		"update_version_code":   "73932",
		"pv_player":             "73932",
		"device_id":             "7312345678901234567",
		"iid":                   "7312345678901234568",
		"cdid":                  "11111111-2222-4333-8444-555555555555",
	} {
		if got := q[k]; got != want {
			t.Errorf("query %s = %q, want %q", k, got, want)
		}
	}

	ts := uint32(fixedNow.Unix())
	bodyHash := md5.Sum(gotBody)
	if branch := signingBranch(sm3([]byte(gotRawQuery)), bodyHash[:], ts); branch != 0 {
		t.Errorf("signingBranch = %d, want 0", branch)
	}

	wantStub := strings.ToUpper(hex.EncodeToString(bodyHash[:]))
	wantLadon := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, ts))
	wantArgus := base64.StdEncoding.EncodeToString(binary.LittleEndian.AppendUint32(nil, ts))
	for k, want := range map[string]string{
		"Content-Type":             "application/json; charset=utf-8",
		"x-ss-stub":                wantStub,
		"x-khronos":                fmt.Sprint(ts),
		"x-ladon":                  wantLadon,
		"x-argus":                  wantArgus,
		"x-tt-request-tag":         "t=0;n=0",
		"sdk-version":              "2",
		"passport-sdk-version":     "50561",
		"x-xs-from-web":            "0",
		"comment-source":           "4",
		"server-channel":           "18",
		"Cookie":                   "sessionid=my-sess; passport_csrf_token=csrf-xyz",
		"x-tt-passport-csrf-token": "csrf-xyz",
	} {
		if got := gotHeaders.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if !strings.Contains(gotHeaders.Get("User-Agent"), "com.phoenix.read/73932") {
		t.Errorf("User-Agent = %q, want com.phoenix.read/73932", gotHeaders.Get("User-Agent"))
	}
	if g := gotHeaders.Get("x-gorgon"); len(g) != 52 || !strings.HasPrefix(g, "8404") {
		t.Errorf("unexpected x-gorgon = %q", g)
	}
	if gotHeaders.Get("x-helios") == "" || gotHeaders.Get("x-medusa") == "" || gotHeaders.Get("x-ss-req-ticket") == "" {
		t.Errorf("missing dynamic signature headers")
	}
	if _, ok := gotHeaders["X-Tt-Dt"]; !ok {
		t.Errorf("expected x-tt-dt header")
	}

	// Verify JSON payload shape and field types.
	var payload map[string]any
	dec := json.NewDecoder(strings.NewReader(string(gotBody)))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if jsonString(payload["aid"]) != "8662" ||
		jsonString(payload["group_id"]) != "7312345678901234568" ||
		jsonString(payload["group_type"]) != "30" ||
		jsonString(payload["data_type"]) != "20" ||
		jsonString(payload["commit_source"]) != "1500" ||
		jsonString(payload["text"]) != "这段反转太精彩了！" {
		t.Errorf("unexpected top-level payload: %+v", payload)
	}
	bp, ok := payload["business_param"].(map[string]any)
	if !ok {
		t.Fatalf("missing business_param: %+v", payload)
	}
	if jsonString(bp["book_id"]) != "7312345678901234567" ||
		bp["ignore_urge_rule"] != false ||
		jsonString(bp["offset"]) != "12345" {
		t.Errorf("unexpected business_param: %+v", bp)
	}
}

func urlParseQueryStrict(raw string) (map[string]string, error) {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, "&") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("invalid pair %q", part)
		}
		out[k] = v
	}
	return out, nil
}

func TestPostDanmakuValidationAndOffsetClamp(t *testing.T) {
	var hits atomic.Int32
	var lastOffset int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var body struct {
			BusinessParam struct {
				Offset int64 `json:"offset"`
			} `json:"business_param"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastOffset = body.BusinessParam.Offset
		fmt.Fprint(w, `{"code":0,"data":{"comment_id":"999999"}}`)
	}))
	defer srv.Close()
	setupAccountTestEnv(t, srv, time.Unix(1_700_000_000, 0), nil)

	validSID := "7312345678901234567"
	validVID := "7312345678901234568"

	if _, err := PostDanmaku(context.Background(), "", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "hi"}); !errors.Is(err, ErrAccountNotSignedIn) {
		t.Errorf("empty cookie err = %v, want ErrAccountNotSignedIn", err)
	}

	invalidCases := []struct {
		name string
		req  PostDanmakuRequest
	}{
		{"leading zero seriesID", PostDanmakuRequest{SeriesID: "0123456", VID: validVID, Text: "ok"}},
		{"short vid", PostDanmakuRequest{SeriesID: validSID, VID: "12345", Text: "ok"}},
		{"non-numeric id", PostDanmakuRequest{SeriesID: "abc123456", VID: validVID, Text: "ok"}},
		{"empty text", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "   "}},
		{"51 runes", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: strings.Repeat("好", 51)}},
		{"null byte control char", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "abc\x00def"}},
		{"tab control char", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "abc\tdef"}},
		{"CR control char", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "abc\rdef"}},
		{"DEL control char", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "abc\x7fdef"}},
		{"C1 control char", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "abc\u0085def"}},
		{"negative offset", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "ok", OffsetMS: -1}},
		{"offset far beyond duration", PostDanmakuRequest{SeriesID: validSID, VID: validVID, Text: "ok", OffsetMS: 65001, DurationMS: 60000}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PostDanmaku(context.Background(), "sessionid=abc", tc.req); err == nil {
				t.Errorf("expected validation error for %s", tc.name)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("validation failures should not make network requests, got %d hits", hits.Load())
	}

	// Exact 50 runes (48 CJK + newline + punctuation) with offset clamped from [duration, duration+5000] to duration-1.
	fifty := strings.Repeat("赞", 48) + "\n！"
	res, err := PostDanmaku(context.Background(), "sessionid=abc", PostDanmakuRequest{
		SeriesID:   validSID,
		VID:        validVID,
		Text:       fifty,
		OffsetMS:   62000,
		DurationMS: 60000,
	})
	if err != nil {
		t.Fatalf("valid 50-rune clamped request failed: %v", err)
	}
	if lastOffset != 59999 {
		t.Errorf("clamped offset sent = %d, want 59999", lastOffset)
	}
	if res.Item.Time != 59.999 {
		t.Errorf("Item.Time = %v, want 59.999", res.Item.Time)
	}
}

func TestPostDanmakuErrorsAndRetry(t *testing.T) {
	validReq := PostDanmakuRequest{
		SeriesID:   "7312345678901234567",
		VID:        "7312345678901234568",
		Text:       "测试弹幕",
		OffsetMS:   5000,
		DurationMS: 60000,
	}

	cases := []struct {
		name        string
		status      int
		body        string
		wantExpired bool
	}{
		{"http 401", http.StatusUnauthorized, `{}`, true},
		{"http 403", http.StatusForbidden, `{}`, true},
		{"top code 1009", http.StatusOK, `{"code":1009,"message":"not login"}`, true},
		{"data error_code 1009", http.StatusOK, `{"code":0,"data":{"error_code":1009,"description":"请先登录"}}`, true},
		{"expired message", http.StatusOK, `{"code":2001,"message":"登录态已过期"}`, true},
		{"non-auth business error", http.StatusOK, `{"code":10001,"message":"发送太频繁，请稍后再试"}`, false},
		{"missing code empty object", http.StatusOK, `{}`, false},
		{"missing code message error", http.StatusOK, `{"message":"error"}`, false},
		{"null code", http.StatusOK, `{"code":null,"data":{}}`, false},
		{"missing code with expired text", http.StatusOK, `{"message":"登录态失效，请重新登录"}`, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			setupAccountTestEnv(t, srv, time.Unix(1_700_000_000, 0), nil)

			_, err := PostDanmaku(context.Background(), "sessionid=abc", validReq)
			if err == nil {
				t.Fatal("expected error")
			}
			if got := errors.Is(err, ErrAccountExpired); got != tc.wantExpired {
				t.Fatalf("errors.Is(err, ErrAccountExpired) = %v, want %v (err=%v)", got, tc.wantExpired, err)
			}
		})
	}

	t.Run("retries once after empty response with fresh device", func(t *testing.T) {
		var regCount, reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reqCount.Add(1) == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"comment_id":"7400000000000000001"}}`)
		}))
		defer srv.Close()
		setupAccountTestEnv(t, srv, time.Unix(1_700_000_000, 0), func(context.Context) (*device, error) {
			n := regCount.Add(1)
			return &device{
				DeviceID: fmt.Sprintf("731234567890123450%d", n),
				IID:      fmt.Sprintf("731234567890123460%d", n),
				CDID:     "11111111-2222-4333-8444-555555555555",
			}, nil
		})

		res, err := PostDanmaku(context.Background(), "sessionid=abc", validReq)
		if err != nil {
			t.Fatalf("retry should succeed: %v", err)
		}
		if res.CommentID != "7400000000000000001" {
			t.Errorf("CommentID = %q", res.CommentID)
		}
		if regCount.Load() != 2 || reqCount.Load() != 2 {
			t.Errorf("regCount=%d reqCount=%d, want 2/2", regCount.Load(), reqCount.Load())
		}
	})
}
