package hongguo

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/beilunyang/openhongguo/sdk"
)

func TestSearchUsesSignedAppAPIPrimaryWhenSiteReturns444(t *testing.T) {
	isolatePlaybackSession(t)
	oldHTTP, oldSite := httpClient, siteClient
	t.Cleanup(func() { httpClient, siteClient = oldHTTP, oldSite })

	siteCalls := 0
	siteClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		siteCalls++
		return &http.Response{
			StatusCode: 444,
			Header:     http.Header{"Content-Type": {"text/html"}},
			Body:       io.NopCloser(strings.NewReader("<h1>Access Denied</h1>")),
		}, nil
	})}

	var appCalls int
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/service/2/device_register/":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": {"application/json"},
					"Set-Cookie":   {"install_id=2345678901234567890; Path=/", "ttreq=1$mock; Path=/"},
				},
				Body: io.NopCloser(strings.NewReader(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`)),
			}, nil
		case appSearchPath:
			appCalls++
			q := req.URL.Query()
			if q.Get("query") != "重生" || q.Get("tab_type") != "11" {
				t.Fatalf("unexpected search query: %s", req.URL.RawQuery)
			}
			for _, h := range []string{"x-gorgon", "x-medusa", "x-khronos", "x-helios"} {
				if req.Header.Get(h) == "" {
					t.Fatalf("missing signature header %s", h)
				}
			}
			if !strings.Contains(req.Header.Get("Cookie"), "ttreq=1$mock") {
				t.Fatalf("expected device guest cookie on search request, got %q", req.Header.Get("Cookie"))
			}
			return jsonResponse(`{
				"code": 0,
				"search_tabs": [{
					"tab_type": 11,
					"has_more": false,
					"next_offset": 1,
					"data": [{
						"video_data": [{
							"series_id": "7707551399155862552",
							"cover": "https://p3-reading-sign.fqnovelpic.com/novel-pic/8d036e55c73703307a17adea344b7bdd~tplv-aifit:600:0.heic?x-signature=abc",
							"video_detail": {
								"series_id_str": "7707551399155862552",
								"series_title": "重生归来，我收回侯府一切荣华",
								"series_intro": "简介文本",
								"series_cover": "https://p3-reading-sign.fqnovelpic.com/novel-pic/8d036e55c73703307a17adea344b7bdd~tplv-aifit:600:0.heic?x-signature=abc",
								"series_cover_uri": "novel-pic/8d036e55c73703307a17adea344b7bdd",
								"episode_cnt": 80,
								"episode_right_text": "共80集",
								"category_schema": "[{\"name\":\"成长\"},{\"name\":\"重生\"},{\"name\":\"成长\"},{\"name\":\"古代\"},{\"name\":\"大女主\"},{\"name\":\"世家\"}]"
							}
						}]
					}]
				}]
			}`), nil
		default:
			t.Fatalf("unexpected request: %s", req.URL.String())
			return nil, nil
		}
	})}

	p, err := Search(context.Background(), "重生", 1)
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if siteCalls != 0 {
		t.Fatalf("expected legacy site search not to be called, got %d calls", siteCalls)
	}
	if appCalls != 1 || len(p.Items) != 1 {
		t.Fatalf("unexpected result: appCalls=%d items=%+v", appCalls, p.Items)
	}
	got := p.Items[0]
	wantCover := "https://p3-novel.byteimg.com/novel-pic/8d036e55c73703307a17adea344b7bdd~tplv-shrink:640:0.image"
	if got.ID != "7707551399155862552" || got.Title != "重生归来，我收回侯府一切荣华" || got.Cover != wantCover {
		t.Fatalf("unexpected item: %+v", got)
	}
	if got.Intro != "简介文本" || got.EpisodeCount != 80 || got.EpisodeLabel != "共80集" {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	if len(got.Tags) != 4 || strings.Join(got.Tags, ",") != "成长,重生,古代,大女主" {
		t.Fatalf("unexpected tags: %v", got.Tags)
	}
	if p.Page != 1 || p.TotalPages != 1 {
		t.Fatalf("unexpected paging: page=%d total=%d", p.Page, p.TotalPages)
	}
}

func TestSearchAppPaginationUsesPassbackAndFirstPageTopUp(t *testing.T) {
	isolatePlaybackSession(t)
	oldHTTP := httpClient
	t.Cleanup(func() { httpClient = oldHTTP })

	var offsets, passbacks, searchIDs []string
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/service/2/device_register/" {
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		}
		if req.URL.Path != appSearchPath {
			t.Fatalf("unexpected path: %s", req.URL.Path)
		}
		q := req.URL.Query()
		offsets = append(offsets, q.Get("offset"))
		passbacks = append(passbacks, q.Get("passback"))
		searchIDs = append(searchIDs, q.Get("search_id"))

		switch q.Get("offset") {
		case "0":
			return jsonResponse(`{
				"code": 0,
				"search_tabs": [{
					"tab_type": 11,
					"has_more": true,
					"next_offset": 6,
					"passback": "6",
					"search_id": "sid-1",
					"data": [{
						"video_data": [
							{"video_detail": {"series_id_str": "7700000000000000001", "series_title": "第一部", "episode_cnt": 50}},
							{"video_detail": {"series_id_str": "7700000000000000002", "series_title": "第二部", "episode_cnt": 60}}
						]
					}]
				}]
			}`), nil
		case "6":
			return jsonResponse(`{
				"code": 0,
				"search_tabs": [{
					"tab_type": 11,
					"has_more": true,
					"next_offset": 26,
					"passback": "26",
					"search_id": "sid-1",
					"data": [{
						"video_data": [
							{"video_detail": {"series_id_str": "7700000000000000002", "series_title": "第二部", "episode_cnt": 60}},
							{"video_detail": {"series_id_str": "7700000000000000003", "series_title": "第三部", "episode_cnt": 70}},
							{"video_detail": {"series_id_str": "7700000000000000004", "series_title": "第四部", "episode_cnt": 80}}
						]
					}]
				}]
			}`), nil
		case "26":
			return jsonResponse(`{
				"code": 0,
				"search_tabs": [{
					"tab_type": 11,
					"has_more": false,
					"next_offset": 26,
					"passback": "26",
					"data": [{
						"video_data": [
							{"video_detail": {"series_id_str": "7700000000000000005", "series_title": "第五部", "episode_cnt": 90}}
						]
					}]
				}]
			}`), nil
		default:
			t.Fatalf("unexpected offset: %s", q.Get("offset"))
			return nil, nil
		}
	})}

	p1, err := Search(context.Background(), "重生", 1)
	if err != nil {
		t.Fatalf("page 1 failed: %v", err)
	}
	if len(p1.Items) != 4 || p1.TotalPages != 2 {
		t.Fatalf("unexpected page 1: count=%d totalPages=%d", len(p1.Items), p1.TotalPages)
	}
	if p1.Items[0].ID != "7700000000000000001" || p1.Items[3].ID != "7700000000000000004" {
		t.Fatalf("unexpected page 1 items: %+v", p1.Items)
	}

	p2, err := Search(context.Background(), "重生", 2)
	if err != nil {
		t.Fatalf("page 2 failed: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].ID != "7700000000000000005" || p2.TotalPages != 2 {
		t.Fatalf("unexpected page 2: %+v", p2)
	}
	if strings.Join(offsets, ",") != "0,6,26" {
		t.Fatalf("unexpected offsets: %v", offsets)
	}
	if strings.Join(passbacks, ",") != ",6,26" {
		t.Fatalf("unexpected passbacks: %v", passbacks)
	}
	if strings.Join(searchIDs, ",") != ",sid-1,sid-1" {
		t.Fatalf("unexpected search_ids: %v", searchIDs)
	}
}

func TestSearchAppRefreshesDeviceOnEmptyResponse(t *testing.T) {
	isolatePlaybackSession(t)
	oldHTTP := httpClient
	t.Cleanup(func() { httpClient = oldHTTP })

	regCalls, searchCalls := 0, 0
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/service/2/device_register/":
			regCalls++
			if regCalls == 1 {
				return jsonResponse(`{"device_id_str":"1111111111111111111","install_id_str":"2222222222222222222"}`), nil
			}
			return jsonResponse(`{"device_id_str":"3333333333333333333","install_id_str":"4444444444444444444"}`), nil
		case appSearchPath:
			searchCalls++
			if searchCalls == 1 {
				return jsonResponse(""), nil
			}
			if req.URL.Query().Get("device_id") != "3333333333333333333" {
				t.Fatalf("expected refreshed device_id, got %q", req.URL.Query().Get("device_id"))
			}
			return jsonResponse(`{"code":0,"search_tabs":[{"tab_type":11,"has_more":false,"data":[{"video_data":[{"video_detail":{"series_id_str":"7700000000000000010","series_title":"重试成功","episode_cnt":40}}]}]}]}`), nil
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
			return nil, nil
		}
	})}

	p, err := Search(context.Background(), "重生", 1)
	if err != nil {
		t.Fatalf("expected recovery after device refresh, got %v", err)
	}
	if regCalls != 2 || searchCalls != 2 || len(p.Items) != 1 || p.Items[0].Title != "重试成功" {
		t.Fatalf("unexpected retry state: reg=%d search=%d items=%+v", regCalls, searchCalls, p.Items)
	}
}

func TestSearchFallsBackToOpenhongguoThenSite(t *testing.T) {
	t.Run("openhongguo_fallback", func(t *testing.T) {
		isolatePlaybackSession(t)
		oldHTTP := httpClient
		t.Cleanup(func() { httpClient = oldHTTP })

		httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/service/2/device_register/" {
				return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
			}
			return jsonResponse(""), nil
		})}

		ohgMu.Lock()
		ohgBackupEnabled = true
		ohgClient = nil
		ohgTransportOverride = funcSDKTransport(func(ctx context.Context, req *sdk.Request) (*sdk.Response, error) {
			if resp, ok := mockOpenhongguoRegister(req); ok {
				return resp, nil
			}
			if strings.Contains(req.URL, appSearchPath) {
				return &sdk.Response{
					StatusCode: 200,
					Body: []byte(`{"code":0,"search_tabs":[{"tab_type":11,"has_more":false,"next_offset":1,"data":[{"video_data":[{"series_id":"7700000000000000020","video_detail":{"series_title":"备份短剧","series_intro":"来自备份","episode_cnt":30}}]}]}]}`),
				}, nil
			}
			t.Fatalf("unexpected openhongguo url: %s", req.URL)
			return nil, nil
		})
		ohgMu.Unlock()

		p, err := Search(context.Background(), "重生", 1)
		if err != nil {
			t.Fatalf("expected openhongguo fallback to succeed, got %v", err)
		}
		if len(p.Items) != 1 || p.Items[0].ID != "7700000000000000020" || p.Items[0].Title != "备份短剧" {
			t.Fatalf("unexpected openhongguo fallback items: %+v", p.Items)
		}
	})

	t.Run("site_fallback", func(t *testing.T) {
		isolatePlaybackSession(t)
		oldHTTP, oldSite := httpClient, siteClient
		t.Cleanup(func() { httpClient, siteClient = oldHTTP, oldSite })

		httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/service/2/device_register/" {
				return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
			}
			return jsonResponse(""), nil
		})}
		siteClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/search/result" {
				return jsonResponse(`{"searchList":[{"keyword":"7700000000000000030","name":"官网兜底剧","video_data":{"series_id":"7700000000000000030","series_name":"官网兜底剧","episode_cnt":25}}],"totalPages":1,"hasMore":false}`), nil
			}
			t.Fatalf("unexpected site url: %s", req.URL.String())
			return nil, nil
		})}

		p, err := Search(context.Background(), "重生", 1)
		if err != nil {
			t.Fatalf("expected site fallback to succeed, got %v", err)
		}
		if len(p.Items) != 1 || p.Items[0].ID != "7700000000000000030" || p.Items[0].Title != "官网兜底剧" {
			t.Fatalf("unexpected site fallback items: %+v", p.Items)
		}
	})
}

func TestPublicCoverURLAndEmptyKeyword(t *testing.T) {
	if _, err := Search(context.Background(), "   ", 1); err == nil {
		t.Fatal("expected error for blank keyword")
	}
	if got, want := publicCoverURL("novel-pic/abc123_XYZ", ""), "https://p3-novel.byteimg.com/novel-pic/abc123_XYZ~tplv-shrink:640:0.image"; got != want {
		t.Fatalf("uri cover = %q, want %q", got, want)
	}
	if got := publicCoverURL("../escape", "https://example.com/a.webp"); got != "https://example.com/a.webp" {
		t.Fatalf("expected invalid uri to fall back to safe webp, got %q", got)
	}
	heic := "https://p3-reading-sign.fqnovelpic.com/novel-pic/7b44ccaaf995ce3cb19afda792c41b90~tplv-aifit:600:0.heic?x-signature=foo"
	if got, want := publicCoverURL("", heic), "https://p3-novel.byteimg.com/novel-pic/7b44ccaaf995ce3cb19afda792c41b90~tplv-shrink:640:0.image"; got != want {
		t.Fatalf("heic extraction = %q, want %q", got, want)
	}
	if got := publicCoverURL("", "https://example.com/other/file.heic"); got != "" {
		t.Fatalf("expected non-extractable heic to return empty, got %q", got)
	}
}
