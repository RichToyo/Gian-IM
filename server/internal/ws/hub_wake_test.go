package ws

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestHubSubscribeWakeDeliveryAndCleanup(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)

	enroll := func(handle string, seed byte) (string, string) {
		_, plain, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, handle, handle, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		res, err := st.EnrollDevice(ctx, store.EnrollInput{
			CodeHash:    id.HashEnrollmentCode(plain),
			PublicKey:   base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{seed}, 32)),
			DeviceLabel: handle + "-dev",
			Platform:    model.DevicePlatformUnknown,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Device.ID, res.Member.ID
	}

	aliceDev, aliceID := enroll("alice", 1)
	bobDev, bobID := enroll("bob", 2)

	conv, _, err := st.CreateChannel(ctx, store.CreateChannelInput{
		ActingMemberID: aliceID,
		Name:           "alice-private",
	})
	if err != nil {
		t.Fatal(err)
	}

	hub := NewHub(st, 25*time.Second)
	aliceCh, unsubAlice := hub.SubscribeWake(aliceDev, aliceID)
	bobCh, unsubBob := hub.SubscribeWake(bobDev, bobID)
	if hub.WakeSubscriberCount() != 2 {
		t.Fatalf("subscriber count = %d, want 2", hub.WakeSubscriberCount())
	}

	// Publish event in Alice's private channel -> only Alice receives wake.
	convID := conv.ID
	hub.Publish(ctx, model.Event{
		Seq:            10,
		Type:           model.EventMessageCreated,
		ConversationID: &convID,
	})
	select {
	case <-aliceCh:
	case <-time.After(time.Second):
		t.Fatal("expected immediate wake for Alice")
	}
	select {
	case <-bobCh:
		t.Fatal("did not expect wake for Bob on Alice's private channel")
	default:
	}

	// Publish member.updated -> both Alice and Bob receive wake.
	hub.Publish(ctx, model.Event{
		Seq:  11,
		Type: model.EventMemberUpdated,
	})
	for name, ch := range map[string]<-chan struct{}{"alice": aliceCh, "bob": bobCh} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("expected immediate member.updated wake for %s", name)
		}
	}

	// Unsubscribe cleans up cleanly and is idempotent.
	unsubAlice()
	unsubAlice()
	if hub.WakeSubscriberCount() != 1 {
		t.Fatalf("subscriber count = %d, want 1", hub.WakeSubscriberCount())
	}
	unsubBob()
	if hub.WakeSubscriberCount() != 0 {
		t.Fatalf("subscriber count = %d, want 0", hub.WakeSubscriberCount())
	}
}

func TestHubIsDeviceConnected(t *testing.T) {
	var nilHub *Hub
	if nilHub.IsDeviceConnected("dev-1") {
		t.Fatal("nil hub should report false")
	}

	hub := NewHub(store.NewMemoryStore(), 25*time.Second)
	if hub.IsDeviceConnected("") || hub.IsDeviceConnected("dev-1") {
		t.Fatal("empty/unknown device should be offline")
	}

	c := &client{deviceID: "dev-1", memberID: "mem-1", closedCh: make(chan struct{})}
	hub.register(c)
	if !hub.IsDeviceConnected("dev-1") {
		t.Fatal("registered desktop client should be online")
	}
	hub.unregister(c)
	if hub.IsDeviceConnected("dev-1") {
		t.Fatal("unregistered desktop client should be offline")
	}

	_, unsub := hub.SubscribeWake("webdev_sess1", "mem-1")
	if !hub.IsDeviceConnected("webdev_sess1") {
		t.Fatal("active wake subscriber should be online")
	}
	unsub()
	if hub.IsDeviceConnected("webdev_sess1") {
		t.Fatal("unsubscribed wake subscriber should be offline")
	}
}
