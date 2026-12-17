package webapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/attachments"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

type webTestContextKey struct{}

type webTestAttachmentRepository struct{ record attachments.Record }

func (r *webTestAttachmentRepository) IsMember(context.Context, string, string) (bool, error) {
	return true, nil
}
func (r *webTestAttachmentRepository) Create(_ context.Context, record attachments.Record) error {
	r.record = record
	return nil
}
func (r *webTestAttachmentRepository) Get(context.Context, string, string) (attachments.Record, error) {
	return r.record, nil
}
func (r *webTestAttachmentRepository) Bind(_ context.Context, _, _, messageID string, _ []string) ([]attachments.Record, error) {
	r.record.MessageID = &messageID
	return []attachments.Record{r.record}, nil
}
func (r *webTestAttachmentRepository) ListForMessage(context.Context, string) ([]attachments.Record, error) {
	return []attachments.Record{r.record}, nil
}
func (r *webTestAttachmentRepository) DeleteOrphans(context.Context, time.Time) ([]string, error) {
	return nil, nil
}

type webMessagingFixture struct {
	store        *store.MemoryStore
	server       *messagingServer
	mux          *http.ServeMux
	alice        string
	bob          string
	conversation model.Conversation
}

func newWebMessagingFixture(t *testing.T) *webMessagingFixture {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminService := admin.NewService(st, nil)
	enroll := func(handle string) string {
		_, plain, err := adminService.CreateNewHumanEnrollmentCode(ctx, handle, handle, time.Hour, "test")
		if err != nil {
			t.Fatal(err)
		}
		result, err := st.EnrollDevice(ctx, store.EnrollInput{CodeHash: id.HashEnrollmentCode(plain), PublicKey: base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)), DeviceLabel: "test", Platform: model.DevicePlatformUnknown})
		if err != nil {
			t.Fatal(err)
		}
		return result.Member.ID
	}
	alice := enroll("alice")
	_, plain, err := adminService.CreateNewHumanEnrollmentCode(ctx, "bob", "bob", time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	publicKey := make([]byte, 32)
	_, _ = rand.Read(publicKey)
	bobResult, err := st.EnrollDevice(ctx, store.EnrollInput{CodeHash: id.HashEnrollmentCode(plain), PublicKey: base64.RawURLEncoding.EncodeToString(publicKey), DeviceLabel: "test", Platform: model.DevicePlatformUnknown})
	if err != nil {
		t.Fatal(err)
	}
	bob := bobResult.Member.ID
	conversation, _, err := st.CreateChannel(ctx, store.CreateChannelInput{ActingMemberID: alice, Name: "general", MemberIDs: []string{bob}})
	if err != nil {
		t.Fatal(err)
	}
	server := &messagingServer{deps: Deps{Store: st}, messageExt: map[string]messageExtension{}, threadReads: map[string]model.ReadCursor{}}
	mux := http.NewServeMux()
	wrap := func(handler http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler(w, r.WithContext(context.WithValue(r.Context(), webTestContextKey{}, r.Header.Get("X-Test-Member"))))
		})
	}
	server.deps.MemberIDFromContext = func(ctx context.Context) (string, bool) {
		memberID, _ := ctx.Value(webTestContextKey{}).(string)
		return memberID, memberID != ""
	}
	mux.Handle("POST /v1/web/conversations/{id}/messages", wrap(server.sendMessage))
	mux.Handle("GET /v1/web/conversations/{id}/messages", wrap(server.listMessages))
	mux.Handle("GET /v1/web/conversations", wrap(server.listConversations))
	mux.Handle("POST /v1/web/conversations/{id}/read", wrap(server.markRead))
	mux.Handle("POST /v1/web/conversations/{id}/threads/{rootId}/read", wrap(server.markThreadRead))
	return &webMessagingFixture{store: st, server: server, mux: mux, alice: alice, bob: bob, conversation: *conversation}
}

func (f *webMessagingFixture) request(t *testing.T, memberID, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(raw))
	req.Header.Set("X-Test-Member", memberID)
	response := httptest.NewRecorder()
	f.mux.ServeHTTP(response, req)
	return response
}

func TestWebMessageIdempotencyAttachmentOnlyAndAlsoSend(t *testing.T) {
	fixture := newWebMessagingFixture(t)
	repository := &webTestAttachmentRepository{record: attachments.Record{ID: "attachment", ConversationID: fixture.conversation.ID, UploaderID: fixture.alice, Name: "note.txt", MIME: "text/plain"}}
	attachmentService, err := attachments.NewService(repository, attachments.Options{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	fixture.server.attachments = attachmentService
	target := "/v1/web/conversations/" + fixture.conversation.ID + "/messages"
	body := SendMessageRequest{ClientMsgID: "web-1", AttachmentIDs: []string{"attachment"}}
	first := fixture.request(t, fixture.alice, http.MethodPost, target, body)
	if first.Code != http.StatusCreated {
		t.Fatalf("attachment-only send: %d %s", first.Code, first.Body.String())
	}
	var created MessageResponse
	_ = json.Unmarshal(first.Body.Bytes(), &created)
	if created.Message.Body != "" || len(created.Message.Attachments) != 1 {
		t.Fatalf("unexpected attachment message: %+v", created.Message)
	}
	retry := fixture.request(t, fixture.alice, http.MethodPost, target, body)
	if retry.Code != http.StatusOK {
		t.Fatalf("idempotent retry: %d %s", retry.Code, retry.Body.String())
	}
	var retried MessageResponse
	_ = json.Unmarshal(retry.Body.Bytes(), &retried)
	if retried.Message.ID != created.Message.ID {
		t.Fatal("retry created a different message")
	}
	rootBody := SendMessageRequest{ClientMsgID: "root", Body: "root"}
	rootResponse := fixture.request(t, fixture.alice, http.MethodPost, target, rootBody)
	var root MessageResponse
	_ = json.Unmarshal(rootResponse.Body.Bytes(), &root)
	reply := SendMessageRequest{ClientMsgID: "reply", Body: "reply", RootID: &root.Message.ID, AlsoSend: true}
	if response := fixture.request(t, fixture.alice, http.MethodPost, target, reply); response.Code != http.StatusCreated {
		t.Fatalf("also_send reply: %d %s", response.Code, response.Body.String())
	}
	list := fixture.request(t, fixture.alice, http.MethodGet, target, nil)
	var messages MessagesResponse
	_ = json.Unmarshal(list.Body.Bytes(), &messages)
	found := false
	for _, message := range messages.Messages {
		if message.ClientMsgID == "reply" && message.AlsoSend {
			found = true
		}
	}
	if !found {
		t.Fatalf("also_send reply absent from main stream: %+v", messages.Messages)
	}
}

func TestWebUnreadMentionsAndMonotonicReadCursors(t *testing.T) {
	fixture := newWebMessagingFixture(t)
	target := "/v1/web/conversations/" + fixture.conversation.ID + "/messages"
	first := fixture.request(t, fixture.alice, http.MethodPost, target, SendMessageRequest{ClientMsgID: "one", Body: "one", Mentions: []string{fixture.bob}})
	var firstMessage MessageResponse
	_ = json.Unmarshal(first.Body.Bytes(), &firstMessage)
	fixture.request(t, fixture.alice, http.MethodPost, target, SendMessageRequest{ClientMsgID: "two", Body: "two"})
	list := fixture.request(t, fixture.bob, http.MethodGet, "/v1/web/conversations", nil)
	var conversations ConversationsResponse
	_ = json.Unmarshal(list.Body.Bytes(), &conversations)
	if len(conversations.Conversations) != 1 || conversations.Conversations[0].UnreadCount != 2 || conversations.Conversations[0].MentionCount != 1 {
		t.Fatalf("wrong unread summary: %+v", conversations.Conversations)
	}
	readTarget := "/v1/web/conversations/" + fixture.conversation.ID + "/read"
	if response := fixture.request(t, fixture.bob, http.MethodPost, readTarget, MarkReadRequest{LastReadMessageID: firstMessage.Message.ID}); response.Code != http.StatusOK {
		t.Fatalf("mark read: %d %s", response.Code, response.Body.String())
	}
	list = fixture.request(t, fixture.bob, http.MethodGet, "/v1/web/conversations", nil)
	_ = json.Unmarshal(list.Body.Bytes(), &conversations)
	if conversations.Conversations[0].UnreadCount != 1 || conversations.Conversations[0].MentionCount != 0 {
		t.Fatalf("wrong post-read summary: %+v", conversations.Conversations[0])
	}
	root := fixture.request(t, fixture.alice, http.MethodPost, target, SendMessageRequest{ClientMsgID: "root", Body: "root"})
	var rootMessage MessageResponse
	_ = json.Unmarshal(root.Body.Bytes(), &rootMessage)
	reply := fixture.request(t, fixture.alice, http.MethodPost, target, SendMessageRequest{ClientMsgID: "thread-reply", Body: "reply", RootID: &rootMessage.Message.ID})
	if reply.Code != http.StatusCreated {
		stored, _, listErr := fixture.store.ListMessages(context.Background(), store.ListMessagesInput{ConversationID: fixture.conversation.ID, VisibilityMemberIDs: []string{fixture.alice}, Limit: 100})
		t.Fatalf("thread reply: %d %s (root %q response %d %s; stored=%+v listErr=%v)", reply.Code, reply.Body.String(), rootMessage.Message.ID, root.Code, root.Body.String(), stored, listErr)
	}
	var replyMessage MessageResponse
	_ = json.Unmarshal(reply.Body.Bytes(), &replyMessage)
	threadRead := "/v1/web/conversations/" + fixture.conversation.ID + "/threads/" + rootMessage.Message.ID + "/read"
	if response := fixture.request(t, fixture.bob, http.MethodPost, threadRead, MarkReadRequest{LastReadMessageID: replyMessage.Message.ID}); response.Code != http.StatusOK {
		t.Fatalf("thread read: %d %s", response.Code, response.Body.String())
	}
}
