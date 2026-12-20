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

	hub.unregister(iosClient)
	unsubWeb()
	stats = hub.ConnectionStats()
	if stats.Total != 1 || stats.Hosts != 1 || stats.IOS != 0 || stats.Web != 0 {
		t.Fatalf("unexpected stats after disconnect: %+v", stats)
	}
}
