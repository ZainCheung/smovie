package hongguo

import (
	"strings"
	"testing"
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
