package sdk_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	"github.com/RichToyo/Gian-IM/pkg/store/sqlite"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var owner = c.Actor{ID: "owner", Kind: c.Human}

func setup(t *testing.T) (sdk.Client, string) {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	check(t, err)
	t.Cleanup(func() { db.Close() })
	client := sdk.NewLocal(core.New(db, nil, nil), sdk.LocalOptions{CompanyID: "co", LocalHostID: "here"})
	v, err := client.CreateConversation(t.Context(), c.CreateConversationCmd{Actor: owner, CompanyID: "co", Kind: c.DM, OpID: "create"})
	check(t, err)
	return client, v.ID
}

func TestDynamicPlacement(t *testing.T) {
	client, id := setup(t)
	ctx := t.Context()
	for i, host := range []string{"here", "away", "here"} {
		bot := c.Member{Actor: c.Actor{ID: "bot", Kind: c.Bot}, HostID: host}
		check(t, client.UpsertMember(ctx, c.UpsertMemberCmd{Actor: owner, ConversationID: id, Member: bot, OpID: fmt.Sprint(i)}))
		ok, err := client.CanSendOffline(ctx, id)
		check(t, err)
		if ok != (host == "here") {
			t.Fatal(host)
		}
	}
}

func TestFanout(t *testing.T) {
	client, id := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a, err := client.Subscribe(ctx)
	check(t, err)
	b, err := client.Subscribe(ctx)
	check(t, err)
	_, err = client.CreateConversation(ctx, c.CreateConversationCmd{Actor: owner, CompanyID: "other", Kind: c.Channel, OpID: "create"})
	check(t, err)
	// Neither subscriber reads until more than a page of events is committed.
	var seqs []int64
	for i := range 70 {
		cmd := c.SendMessageCmd{Actor: owner, ConversationID: id, ClientMsgID: fmt.Sprint(i), Body: "msg"}
		v, err := client.SendMessage(ctx, cmd)
		check(t, err)
		_, err = client.SendMessage(ctx, cmd)
		check(t, err)
		seqs = append(seqs, v.Seq)
	}
	for _, ch := range []<-chan c.Event{a, b} {
		for _, seq := range seqs {
			select {
			case e := <-ch:
				if e.Seq != seq || e.Type != c.MessageCreated || e.CompanyID != "co" {
					t.Fatalf("want seq %d, got %v", seq, e)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	cancel()
	for _, ch := range []<-chan c.Event{a, b} {
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("unexpected extra event")
			}
		case <-time.After(time.Second):
			t.Fatal("subscription not closed")
		}
	}
}

func TestRemoteRequiresConfiguration(t *testing.T) {
	client, err := sdk.NewRemote(sdk.RemoteConfig{})
	if client != nil || err == nil {
		t.Fatal(client, err)
	}
}

func TestLocalAttachments(t *testing.T) {
	db, err := sqlite.Open(":memory:")
	check(t, err)
	defer db.Close()
	client := sdk.NewLocal(core.New(db, nil, nil), sdk.LocalOptions{
		CompanyID:     "co",
		LocalHostID:   "here",
		AttachmentDir: t.TempDir(),
	})
	v, err := client.CreateConversation(t.Context(), c.CreateConversationCmd{Actor: owner, CompanyID: "co", Kind: c.Channel, OpID: "c1"})
	check(t, err)
	payload := []byte("hello local attachment")
	ref, err := client.UploadAttachment(t.Context(), v.ID, "note.txt", bytes.NewReader(payload))
	check(t, err)
	if ref.ID == "" || ref.Name != "note.txt" || ref.Size != int64(len(payload)) {
		t.Fatalf("unexpected ref: %+v", ref)
	}
	gotRef, rc, err := client.DownloadAttachment(t.Context(), v.ID, ref.ID)
	check(t, err)
	defer rc.Close()
	gotBytes, err := io.ReadAll(rc)
	check(t, err)
	if gotRef.Name != "note.txt" || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded mismatch: ref=%+v body=%q", gotRef, gotBytes)
	}
}
