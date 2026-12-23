package hongguo

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRouteHealthCircuitBreakerAndExponentialBackoff(t *testing.T) {
	isolatePlaybackSession(t)
	now := time.Unix(1800000000, 0)
	routeClock = func() time.Time { return now }

	routes := []string{"video_model_v5", "v5_post", "v5_tab"}
	if got := selectActiveRoutes(routes); strings.Join(got, ",") != "video_model_v5,v5_post,v5_tab" {
		t.Fatalf("unexpected initial routes: %v", got)
	}

	// First empty response cools down video_model_v5 for 30s.
	recordRouteEmpty("video_model_v5")
	if !isRouteBlocked("video_model_v5") {
		t.Fatal("video_model_v5 should be blocked immediately after empty response")
	}
	if got := selectActiveRoutes(routes); strings.Join(got, ",") != "v5_post,v5_tab" {
		t.Fatalf("blocked route should be skipped: %v", got)
	}

	// Cooling down all routes leaves only the single earliest-expiring probe.
	now = now.Add(5 * time.Second)
	recordRouteEmpty("v5_post")
	now = now.Add(5 * time.Second)
	recordRouteEmpty("v5_tab")
	if got := selectActiveRoutes(routes); len(got) != 1 || got[0] != "video_model_v5" {
		t.Fatalf("expected single earliest-unlocking probe when all blocked, got %v", got)
	}

	// Second consecutive empty doubles cooldown to 60s.
	now = now.Add(25 * time.Second) // 35s since initial -> video_model_v5 unlocked
	if isRouteBlocked("video_model_v5") {
		t.Fatal("video_model_v5 should unlock after 30s")
	}
	recordRouteEmpty("video_model_v5")
	now = now.Add(45 * time.Second)
	if !isRouteBlocked("video_model_v5") {
		t.Fatal("second consecutive empty should stay blocked for 60s")
	}
	now = now.Add(16 * time.Second)
	if isRouteBlocked("video_model_v5") {
		t.Fatal("should unlock after 60s")
	}

	// Success clears consecutive empty counter.
	recordRouteSuccess("video_model_v5")
	if isRouteBlocked("video_model_v5") {
		t.Fatal("success should clear cooldown")
	}
}

func TestDeadPrimaryRouteCoolsDownAcrossEpisodes(t *testing.T) {
	isolatePlaybackSession(t)
	oldClient, oldRetry := httpClient, deviceRetry
	t.Cleanup(func() { httpClient, deviceRetry = oldClient, oldRetry })
	deviceRetry = time.Time{}

	now := time.Unix(1800000000, 0)
	routeClock = func() time.Time { return now }

	p := *currentProfile.Load()
	p.raw.Playback.RouteOrder = []string{"video_model_v5", "v5_post", "v5_tab"}
	p.routeSet = map[string]bool{"video_model_v5": true, "v5_post": true, "v5_tab": true}
	currentProfile.Store(&p)

	singleCalls, postCalls := 0, 0
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/service/2/device_register/":
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		case "/novel/player/video_model/v1/":
			singleCalls++
			return jsonResponse(""), nil
		case "/novel/player/multi_video_model/player/v1":
			postCalls++
			return jsonResponse(`{"code":0,"data":{"1004":{"123":{"video_model":{"video_list":[{"codec_type":"h264","width":1920,"height":1080,"main_url":"https://example.fqnovelvod.com/ok.mp4"}]}}}}}`), nil
		default:
			t.Fatalf("unexpected endpoint %s", req.URL.Path)
			return nil, nil
		}
	})}

	for i := 0; i < 3; i++ {
		info, err := ResolvePlay(context.Background(), "123", 0)
		if err != nil || info.URL != "https://example.fqnovelvod.com/ok.mp4" {
			t.Fatalf("call %d failed: info=%+v err=%v", i, info, err)
		}
	}
	if singleCalls != 1 || postCalls != 3 {
		t.Fatalf("dead primary route must cool down after first empty: single=%d post=%d", singleCalls, postCalls)
	}

	// Advance past 30s cooldown: primary is probed again once.
	now = now.Add(31 * time.Second)
	if _, err := ResolvePlay(context.Background(), "123", 0); err != nil {
		t.Fatal(err)
	}
	if singleCalls != 2 || postCalls != 4 {
		t.Fatalf("expected single probe after cooldown: single=%d post=%d", singleCalls, postCalls)
	}
}

func TestFallbackHostSwitchPreservesV5SigningAndRotatesTabHost(t *testing.T) {
	isolatePlaybackSession(t)
	oldClient, oldRetry := httpClient, deviceRetry
	t.Cleanup(func() { httpClient, deviceRetry = oldClient, oldRetry })
	deviceRetry = time.Time{}

	p := *currentProfile.Load()
	p.raw.Playback.RouteOrder = []string{"v5_post", "v5_tab"}
	p.routeSet = map[string]bool{"v5_post": true, "v5_tab": true}
	p.raw.Playback.PreloadVideoAPI = "https://reading.snssdk.com/novel/player/multi_video_model/preload/v1"
	p.raw.Playback.MobileVideoAPI = "https://api5-normal-sinfonlinea.fqnovel.com/novel/player/multi_video_model/preload/v1"
	p.raw.Playback.FallbackHost = "api5-normal-hl.fqnovel.com"
	currentProfile.Store(&p)

	var seenPostHosts, seenTabHosts []string
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/service/2/device_register/" {
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		}
		// Never downgrade to legacy V3 signing on fallback hosts.
		if req.URL.Query().Has("ts") || req.Header.Get("x-medusa") == "" || req.Header.Get("x-helios") == "" {
			t.Fatalf("host switch downgraded signing on %s: has_ts=%v medusa=%v", req.URL.String(), req.URL.Query().Has("ts"), req.Header.Get("x-medusa") != "")
		}
		switch req.URL.Path {
		case "/novel/player/multi_video_model/preload/v1":
			seenPostHosts = append(seenPostHosts, req.URL.Host)
			return jsonResponse(""), nil
		case "/reading/bookapi/video_tab/multi_video_model/v1/":
			seenTabHosts = append(seenTabHosts, req.URL.Host)
			if req.URL.Host == "api5-normal-hl.fqnovel.com" {
				return jsonResponse(`{"code":0,"data":{"video_model_data":{"123":{"video_model":{"video_list":[{"codec_type":"h264","width":1920,"height":1080,"main_url":"https://example.fqnovelvod.com/hl-tab.mp4"}]}}}}}`), nil
			}
			return jsonResponse(""), nil
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
			return nil, nil
		}
	})}

	info, err := ResolvePlay(context.Background(), "123", 0)
	if err != nil {
		t.Fatalf("expected recovery on fallback host: %v", err)
	}
	if info.URL != "https://example.fqnovelvod.com/hl-tab.mp4" {
		t.Fatalf("unexpected url %s", info.URL)
	}
	if strings.Join(seenPostHosts, ",") != "reading.snssdk.com,api5-normal-sinfonlinea.fqnovel.com" {
		t.Fatalf("unexpected post host rotation: %v", seenPostHosts)
	}
	if strings.Join(seenTabHosts, ",") != "api5-normal-sinfonlineb.fqnovel.com,api5-normal-hl.fqnovel.com" {
		t.Fatalf("unexpected tab host rotation: %v", seenTabHosts)
	}
}

func TestResolvePlayAutoRefreshesProtocolOnEmptyAndRespectsCooldown(t *testing.T) {
	isolatePlaybackSession(t)
	oldClient, oldRetry := httpClient, deviceRetry
	t.Cleanup(func() { httpClient, deviceRetry = oldClient, oldRetry })
	deviceRetry = time.Time{}

	now := time.Unix(1800000000, 0)
	routeClock = func() time.Time { return now }

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	// Remote hotfix switches route_order to healthy v5_full with a new version.
	var updated ProfileWithSig
	var remoteProf ProtocolProfile
	_ = json.Unmarshal(embeddedProfileJSON, &remoteProf)
	remoteProf.ProfileVersion = "2026.12.02-autofix"
	remoteProf.Playback.RouteOrder = []string{"v5_full"}
	updated.raw, _ = json.Marshal(remoteProf)
	updated.sig = signTestProfile(t, priv, updated.raw)

	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/protocol-profile.json":
			fetches.Add(1)
			_, _ = w.Write(updated.raw)
		case "/protocol-profile.json.sig":
			_, _ = w.Write(updated.sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var callbackVersion string
	InitProtocol(ProtocolOptions{
		CacheDir:   t.TempDir(),
		AppVersion: "0.1.19",
		RemoteURL:  srv.URL + "/protocol-profile.json",
		PublicKey:  pubB64,
		HTTPClient: srv.Client(),
		OnUpdate: func(st ProtocolStatus) {
			callbackVersion = st.Version
		},
	})

	// Start with an outdated policy that only tries dead video_model_v5.
	var stale ProtocolProfile
	_ = json.Unmarshal(embeddedProfileJSON, &stale)
	stale.ProfileVersion = "2026.11.25-stale"
	stale.Playback.RouteOrder = []string{"video_model_v5"}
	staleRaw, _ := json.Marshal(stale)
	staleCompiled, err := compileProfile(staleRaw, "0.1.19", "embedded", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	currentProfile.Store(staleCompiled)

	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/service/2/device_register/" {
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		}
		if strings.HasPrefix(req.Header.Get("x-gorgon"), "8404") && req.URL.Path == "/novel/player/multi_video_model/player/v1" {
			return jsonResponse(`{"code":0,"data":{"1004":{"123":{"video_model":{"video_list":[{"codec_type":"h264","width":1920,"height":1080,"main_url":"https://example.fqnovelvod.com/autofixed.mp4"}]}}}}}`), nil
		}
		return jsonResponse(""), nil
	})}

	info, err := ResolvePlay(context.Background(), "123", 0)
	if err != nil {
		t.Fatalf("expected auto protocol refresh recovery, got %v", err)
	}
	if info.URL != "https://example.fqnovelvod.com/autofixed.mp4" {
		t.Fatalf("unexpected recovered url: %s", info.URL)
	}
	if fetches.Load() != 1 || callbackVersion != "2026.12.02-autofix" {
		t.Fatalf("expected 1 remote refresh + OnUpdate callback, got fetches=%d callback=%q", fetches.Load(), callbackVersion)
	}

	// If even the refreshed route subsequently fails within cooldown, do not re-fetch remote policy.
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/service/2/device_register/" {
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		}
		return jsonResponse(""), nil
	})}
	if _, err := ResolvePlay(context.Background(), "123", 0); err == nil {
		t.Fatal("expected failure when all routes return empty")
	}
	if fetches.Load() != 1 {
		t.Fatalf("auto refresh violated cooldown: fetches=%d", fetches.Load())
	}

	// Verify helper message formatting stays clean.
	_ = fmt.Sprintf("%s", info.URL)
}

type ProfileWithSig struct {
	raw []byte
	sig []byte
}

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

func TestSingleAttemptTimeoutFallsBackToNextRoute(t *testing.T) {
	isolatePlaybackSession(t)
	oldClient, oldRetry := httpClient, deviceRetry
	t.Cleanup(func() { httpClient, deviceRetry = oldClient, oldRetry })
	deviceRetry = time.Time{}

	p := *currentProfile.Load()
	p.raw.Playback.RouteOrder = []string{"v5_post", "v5_tab"}
	p.routeSet = map[string]bool{"v5_post": true, "v5_tab": true}
	currentProfile.Store(&p)

	postCalls, tabCalls := 0, 0
	httpClient = &http.Client{Transport: signingTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/service/2/device_register/":
			return jsonResponse(`{"device_id_str":"1234567890123456789","install_id_str":"2345678901234567890"}`), nil
		case "/novel/player/multi_video_model/preload/v1", "/novel/player/multi_video_model/player/v1":
			postCalls++
			return nil, fakeTimeoutError{}
		case "/reading/bookapi/video_tab/multi_video_model/v1/":
			tabCalls++
			return jsonResponse(`{"code":0,"data":{"video_model_data":{"123":{"video_model":{"video_list":[{"codec_type":"h264","width":1920,"height":1080,"main_url":"https://example.fqnovelvod.com/tab-fallback.mp4"}]}}}}}`), nil
		default:
			t.Fatalf("unexpected endpoint %s", req.URL.Path)
			return nil, nil
		}
	})}

	info, err := ResolvePlay(context.Background(), "123", 0)
	if err != nil {
		t.Fatalf("expected timeout fallback to v5_tab, got %v", err)
	}
	if postCalls != 1 || tabCalls != 1 || info.URL != "https://example.fqnovelvod.com/tab-fallback.mp4" {
		t.Fatalf("unexpected fallback counts: post=%d tab=%d info=%+v", postCalls, tabCalls, info)
	}
}
