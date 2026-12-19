package hongguo

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
)

func TestUpcomingConstantsAndCoverConversion(t *testing.T) {
	if len(SubscribeBoards) < 4 {
		t.Fatalf("expected 4 subscribe boards, got %d", len(SubscribeBoards))
	}
	if len(FeedChannels) < 3 {
		t.Fatalf("expected 3 feed channels, got %d", len(FeedChannels))
	}
	if got := publicCoverURL("", "https://p3-reading-sign.fqnovelpic.com/novel-pic/bc7dd0c73318556f14e0a0337bebfe96~tplv-s85hriknmn-jpeg-v1:600:0.heic?x-expires=1802711783"); !strings.HasPrefix(got, publicCoverHost+"novel-pic/bc7dd0c73318556f14e0a0337bebfe96") {
		t.Fatalf("expected HEIC cover to convert to public byteimg URL, got %q", got)
	}
}

func TestParseSeasonPlanAndShortRankMeta(t *testing.T) {
	planRaw := []byte(`{"code":0,"data":[{"show_type":547,"video_data":[
		{
			"series_id":"7716813320824572952",
			"title":"符仙人：符道之祖第二十季",
			"video_desc":"张灵修飞升仙界",
			"sub_title_list":[{"content":"预计12月29日上线","highlight":true},{"content":"42万人预约","highlight":true}],
			"subscribe_item":{"item_id":7716813320824572952,"sub_title_list":[{"content":"预计12月29日上线"},{"content":"42万人预约"}]}
		}
	]}]}`)
	pm := parseSeasonPlanMeta(planRaw)
	gotPlan, ok := pm["7716813320824572952"]
	if !ok || gotPlan.ReleaseNote != "预计12月29日上线" || gotPlan.ReserveHeat != "42万人预约" || gotPlan.Intro != "张灵修飞升仙界" {
		t.Fatalf("unexpected season plan meta: ok=%v got=%+v", ok, gotPlan)
	}

	rankRaw := []byte(`{"code":0,"data":{"cell_view":{"cell_data":[{"video_data":[
		{
			"series_id":"7718069843617909785",
			"title":"聚宝仙盆之杂灵根才是真BOSS第十九季",
			"secondary_info_list":[{"content":"预告"},{"content":"231.7万人预约"},{"content":"预计12月26日上线"}]
		}
	]}]}}}`)
	rm := parseShortRankMeta(rankRaw)
	gotRank, ok := rm["7718069843617909785"]
	if !ok || gotRank.ReleaseNote != "预计12月26日上线" || gotRank.ReserveHeat != "231.7万人预约" {
		t.Fatalf("unexpected short rank meta: ok=%v got=%+v", ok, gotRank)
	}
}

func TestProbeReservationReplacementIDAndSchedule(t *testing.T) {
	isolatePlaybackSession(t)
	ohgMu.Lock()
	ohgBackupEnabled = true
	ohgClient = nil
	ohgTransportOverride = funcSDKTransport(func(ctx context.Context, req *sdk.Request) (*sdk.Response, error) {
		switch {
		case strings.Contains(req.URL, "/service/2/device_register/"):
			return &sdk.Response{
				StatusCode: 200,
				Body:       []byte(`{"device_id_str":"9876543210123456789","install_id_str":"8765432109876543210"}`),
				Cookies:    map[string]string{"ttreq": "1$mock", "install_id": "8765432109876543210"},
			}, nil
		case strings.Contains(req.URL, "search") && strings.Contains(req.URL, "%E4%B8%87%E5%A6%96"):
			// Replacement-ID live release alongside a noisy trailer title that must be ignored.
			return &sdk.Response{
				StatusCode: 200,
				Body: []byte(`{"code":0,"search_tabs":[{"tab_type":11,"data":[
					{"video_data":[
						{"series_id":"7718358331257242137","video_detail":{"series_title":"漫剧万妖图录传第十六季，新程启✨","episode_cnt":1}},
						{"series_id":"7719756167643155480","video_detail":{"series_title":"万妖图录传第十六季","episode_cnt":210,"series_cover":"https://p3-novel.byteimg.com/novel-pic/new.image"}}
					]}
				]}]}`),
			}, nil
		case strings.Contains(req.URL, "multi_video_detail"):
			return &sdk.Response{
				StatusCode: 200,
				Body: []byte(`{"code":0,"data":{"7719756167643155480":{"video_data":{
					"series_id_str":"7719756167643155480","series_title":"万妖图录传第十六季","episode_cnt":210,
					"episode_right_text":"全210集",
					"video_list":[{"vid":"7719756167643155481","vid_index":1},{"vid":"7719756167643155482","vid_index":2}]
				}}}}`),
			}, nil
		case strings.Contains(req.URL, "search"):
			// Unreleased drama carrying exact schedule_publish_time in subscribe_items.
			return &sdk.Response{
				StatusCode: 200,
				Body: []byte(`{"code":0,"search_tabs":[{"tab_type":11,"data":[
					{"subscribe_items":[{
						"item_id":7716813320824572952,
						"item_id_str":"7716813320824572952",
						"name":"符仙人：符道之祖第二十季",
						"sub_info":"预计12月29日上线",
						"schedule_publish_time":1798473600,
						"sub_title_list":[{"content":"42万人预约"},{"content":"仙侠"}],
						"item_desc":"张灵修飞升第一天"
					}]}
				]}]}`),
			}, nil
		default:
			return &sdk.Response{StatusCode: 200, Body: []byte(`{"code":0,"data":{}}`)}, nil
		}
	})
	ohgMu.Unlock()

	// Case 1: old placeholder ID retired (101001), replacement ID found with playable episodes.
	probe, err := ProbeReservation(context.Background(), "7712851906116193305", "万妖图录传第十六季")
	if err != nil {
		t.Fatalf("ProbeReservation replacement ID failed: %v", err)
	}
	if probe == nil || !probe.Released || probe.Detail == nil || probe.Detail.ID != "7719756167643155480" || len(probe.Detail.VIDs) != 2 {
		t.Fatalf("expected replacement ID 7719756167643155480 released, got %+v", probe)
	}

	// Case 2: unreleased drama enriched with exact schedule_publish_time and sub_info.
	probe2, err := ProbeReservation(context.Background(), "7716813320824572952", "符仙人：符道之祖第二十季")
	if err != nil {
		t.Fatalf("ProbeReservation schedule failed: %v", err)
	}
	wantTime := time.Unix(1798473600, 0).UTC()
	if probe2 == nil || probe2.Released || !probe2.PublishAt.Equal(wantTime) || probe2.ReleaseNote != "预计12月29日上线" || probe2.ReserveHeat != "42万人预约" || probe2.Intro != "张灵修飞升第一天" {
		t.Fatalf("unexpected schedule probe: %+v", probe2)
	}
}
