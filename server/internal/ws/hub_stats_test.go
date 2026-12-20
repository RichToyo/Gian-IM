package ws

import (
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/model"
)

func TestHubConnectionStatsBreakdown(t *testing.T) {
	hub := NewHub(nil, 25*time.Second)

	hostClient := &client{deviceID: "dev-mac-1", memberID: "mem-1", platform: model.DevicePlatformMacOS, closedCh: make(chan struct{})}
	iosClient := &client{deviceID: "dev-ios-1", memberID: "mem-1", platform: model.DevicePlatformIOS, closedCh: make(chan struct{})}
	hub.register(hostClient)
	hub.register(iosClient)
	_, unsubWeb := hub.SubscribeWake("webdev_sess1", "mem-1")
	defer unsubWeb()

	stats := hub.ConnectionStats()
	if stats.Total != 3 || stats.Hosts != 1 || stats.IOS != 1 || stats.Web != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if !hub.IsDeviceConnected("dev-mac-1") || !hub.IsDeviceConnected("dev-ios-1") || !hub.IsDeviceConnected("webdev_sess1") {
		t.Fatal("expected connected devices to report true")
	}
	if !hub.IsMemberConnected("mem-1") || hub.IsMemberConnected("mem-2") {
		t.Fatal("unexpected IsMemberConnected state")
	}

	untrackV2 := hub.TrackConnection("dev-v2-ios", "mem-2", model.DevicePlatformIOS)
	if !hub.IsDeviceConnected("dev-v2-ios") || !hub.IsMemberConnected("mem-2") {
		t.Fatal("expected TrackConnection to mark device and member online")
	}
	statsV2 := hub.ConnectionStats()
	if statsV2.Total != 4 || statsV2.IOS != 2 {
		t.Fatalf("unexpected stats with external iOS connection: %+v", statsV2)
	}
	untrackV2()
	untrackV2() // idempotent
	if hub.IsDeviceConnected("dev-v2-ios") || hub.IsMemberConnected("mem-2") {
		t.Fatal("expected untracked connection to go offline")
	}

	hub.unregister(iosClient)
	unsubWeb()
	stats = hub.ConnectionStats()
	if stats.Total != 1 || stats.Hosts != 1 || stats.IOS != 0 || stats.Web != 0 {
		t.Fatalf("unexpected stats after disconnect: %+v", stats)
	}
	if !hub.IsMemberConnected("mem-1") {
		t.Fatal("expected mem-1 still online via dev-mac-1")
	}
	hub.unregister(hostClient)
	if hub.IsMemberConnected("mem-1") {
		t.Fatal("expected mem-1 offline after last device disconnects")
	}
}
