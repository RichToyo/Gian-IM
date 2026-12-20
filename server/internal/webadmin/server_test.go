package webadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

type fakeSessions struct {
	mu             sync.Mutex
	items          map[string][]WebSession
	revoked        []string
	revokedMembers []string
	revokedAll     []string
}

func (f *fakeSessions) ListSessions(_ context.Context, companyID, memberID, currentID string) ([]WebSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []WebSession{}
	for _, item := range f.items[companyID] {
		if item.MemberID == memberID {
			item.Current = item.ID == currentID
			items = append(items, item)
		}
	}
	return items, nil
}
func (f *fakeSessions) RevokeSession(_ context.Context, companyID, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, item := range f.items[companyID] {
		if item.ID == sessionID {
			f.revoked = append(f.revoked, sessionID)
			return nil
		}
	}
	return ErrNotFound
}
func (f *fakeSessions) RevokeMemberSessions(_ context.Context, companyID, memberID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := false
	for _, item := range f.items[companyID] {
		if item.MemberID == memberID {
			found = true
			f.revokedMembers = append(f.revokedMembers, memberID)
		}
	}
	if !found {
		return ErrNotFound
	}
	return nil
}
func (f *fakeSessions) RevokeAllSessions(_ context.Context, companyID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokedAll = append(f.revokedAll, companyID)
	return nil
}

type fakeLogos struct {
	url         string
	contentType string
	data        []byte
	deleted     bool
}

func (f *fakeLogos) Save(_ context.Context, _, contentType string, data []byte) (string, error) {
	f.contentType = contentType
	f.data = append([]byte(nil), data...)
	return f.url, nil
}
func (f *fakeLogos) Delete(_ context.Context, _ string) error {
	f.deleted = true
	return nil
}

type fixture struct {
	server   *Server
	backend  *MemoryBackend
	sessions *fakeSessions
	logos    *fakeLogos
	identity Identity
	totpErr  error
	writeErr error
	codes    []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	backend := NewMemoryBackend()
	ownerRole, memberRole := RoleOwner, RoleMember
	backend.Members["company-a"] = []AdminMember{
		{Member: Member{ID: "owner-1", Kind: "human", Handle: "owner", DisplayName: "Owner", Role: &ownerRole, Status: "active"}, DeviceCount: 1, SessionCount: 1},
		{Member: Member{ID: "member-1", Kind: "human", Handle: "member", DisplayName: "Member", Role: &memberRole, Status: "active"}, DeviceCount: 1, SessionCount: 1},
	}
	backend.Members["company-b"] = []AdminMember{{Member: Member{ID: "owner-b", Kind: "human", Handle: "other", DisplayName: "Other", Role: &ownerRole, Status: "active"}}}
	backend.Devices["company-a"] = []Device{{ID: "device-1", MemberID: "member-1", Label: "Mac mini", Platform: "macos", EnrolledAt: formatTime(testNow)}}
	channelName := "general"
	backend.Channels["company-a"] = []ConversationSummary{{ID: "channel-1", Kind: "channel", Name: &channelName, Members: []Member{backend.Members["company-a"][0].Member}}}
	backend.Bots["company-a"] = []Bot{{Member: Member{ID: "bot-1", Kind: "bot", Handle: "pa", DisplayName: "Pa", Status: "active"}, OwnerMemberID: "member-1", HostDeviceID: "device-1", HostLabel: "Mac mini", Presence: "offline"}}
	sessions := &fakeSessions{items: map[string][]WebSession{"company-a": {{ID: "session-current", MemberID: "owner-1"}, {ID: "session-member", MemberID: "member-1"}}}}
	f := &fixture{
		backend: backend, sessions: sessions, logos: &fakeLogos{url: "/logos/company-a.svg"},
		identity: Identity{Authenticated: true, CompanyID: "company-a", MemberID: "owner-1", SessionID: "session-current", Role: RoleOwner},
		codes:    []string{"GIAN-AAAA-BBBB-7KQ2", "GIAN-CCCC-DDDD-9XYZ"},
	}
	f.server = NewServer(Deps{
		Backend: backend, Sessions: sessions, Logos: f.logos,
		Authenticate: func(*http.Request) (Identity, error) { return f.identity, nil },
		CheckWrite:   func(*http.Request, Identity) error { return f.writeErr },
		VerifyTOTP: func(_ context.Context, _ Identity, code string) error {
			if code != "123456" {
				return errors.New("bad code")
			}
			return f.totpErr
		},
		Now:   func() time.Time { return testNow },
		NewID: func() string { return fmt.Sprintf("id-%d", time.Now().UnixNano()) },
		NewCode: func() (string, error) {
			if len(f.codes) == 0 {
				return "", errors.New("no codes")
			}
			code := f.codes[0]
			f.codes = f.codes[1:]
			return code, nil
		},
	})
	return f
}

func (f *fixture) request(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else if raw, ok := body.([]byte); ok {
		reader = bytes.NewReader(raw)
	} else {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("User-Agent", "AdminTest/1.0")
	recorder := httptest.NewRecorder()
	f.server.ServeHTTP(recorder, req)
	return recorder
}

func requireStatus(t *testing.T, recorder *httptest.ResponseRecorder, status int) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status=%d want=%d body=%s", recorder.Code, status, recorder.Body.String())
	}
}

func decodeResponse[T any](t *testing.T, recorder *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %s: %v", recorder.Body.String(), err)
	}
	return value
}

func TestOwnerGuardRunsBeforeEveryAdminRoute(t *testing.T) {
	routes := []struct{ method, path string }{
		{"GET", "/v1/web/admin/members"}, {"GET", "/v1/web/admin/members/member-1/devices"},
		{"GET", "/v1/web/admin/members/member-1/sessions"}, {"POST", "/v1/web/admin/devices/device-1/revoke"},
		{"POST", "/v1/web/admin/sessions/session-member/revoke"}, {"POST", "/v1/web/admin/members/member-1/offboard"},
		{"POST", "/v1/web/admin/sessions/revoke-all"}, {"GET", "/v1/web/admin/invites"}, {"POST", "/v1/web/admin/invites"},
		{"POST", "/v1/web/admin/invites/invite-1/revoke"}, {"GET", "/v1/web/admin/channels"}, {"POST", "/v1/web/admin/channels"},
		{"PATCH", "/v1/web/admin/channels/channel-1"}, {"POST", "/v1/web/admin/channels/channel-1/archive"},
		{"DELETE", "/v1/web/admin/channels/channel-1"}, {"POST", "/v1/web/admin/channels/channel-1/members"},
		{"DELETE", "/v1/web/admin/channels/channel-1/members/member-1"}, {"GET", "/v1/web/admin/bots"},
		{"PATCH", "/v1/web/admin/bots/bot-1/external-channels"}, {"GET", "/v1/web/admin/audit"},
		{"GET", "/v1/web/admin/settings"}, {"PATCH", "/v1/web/admin/settings"},
		{"POST", "/v1/web/admin/settings/logo"}, {"DELETE", "/v1/web/admin/settings/logo"},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			f := newFixture(t)
			f.identity.Role = RoleMember
			requireStatus(t, f.request(t, route.method, route.path, nil), http.StatusForbidden)
			if len(f.backend.Audit["company-a"]) != 0 {
				t.Fatal("Member mutation reached handler")
			}
		})
	}
	f := newFixture(t)
	f.identity.Authenticated = false
	requireStatus(t, f.request(t, "GET", "/v1/web/admin/members", nil), http.StatusUnauthorized)
	f.identity = Identity{Authenticated: true, CompanyID: "company-a", MemberID: "owner-1", Role: RoleOwner}
	f.writeErr = errors.New("bad csrf")
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/settings", UpdateSettingsRequest{}), http.StatusForbidden)
}

func TestMembersDevicesSessionsAndCrossCompanyIsolation(t *testing.T) {
	f := newFixture(t)
	members := decodeResponse[AdminMembersResponse](t, f.request(t, "GET", "/v1/web/admin/members?q=mem&role=Member&status=active", nil))
	if len(members.Members) != 1 || members.Members[0].Member.ID != "member-1" {
		t.Fatalf("unexpected members: %+v", members)
	}
	all := decodeResponse[AdminMembersResponse](t, f.request(t, "GET", "/v1/web/admin/members", nil))
	for _, member := range all.Members {
		if member.Current != (member.Member.ID == "owner-1") {
			t.Fatalf("current member not marked: %+v", all.Members)
		}
	}
	devices := decodeResponse[DevicesResponse](t, f.request(t, "GET", "/v1/web/admin/members/member-1/devices", nil))
	if len(devices.Devices) != 1 || devices.Devices[0].ID != "device-1" {
		t.Fatalf("unexpected devices: %+v", devices)
	}
	sessions := decodeResponse[WebSessionsResponse](t, f.request(t, "GET", "/v1/web/admin/members/owner-1/sessions", nil))
	if len(sessions.Sessions) != 1 || !sessions.Sessions[0].Current {
		t.Fatalf("current session not marked: %+v", sessions)
	}
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/sessions/session-member/revoke", []byte(`{}`)), http.StatusOK)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/devices/device-1/revoke", []byte(`{}`)), http.StatusOK)
	for _, path := range []string{
		"/v1/web/admin/members/owner-b/devices", "/v1/web/admin/members/owner-b/sessions",
		"/v1/web/admin/members/owner-b/offboard",
	} {
		method := "GET"
		var body any
		if strings.HasSuffix(path, "offboard") {
			method, body = "POST", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "other"}
		}
		requireStatus(t, f.request(t, method, path, body), http.StatusNotFound)
	}
	requireStatus(t, f.request(t, "DELETE", "/v1/web/admin/channels/missing", DeleteChannelRequest{TOTPCode: "123456", ConfirmName: "general"}), http.StatusNotFound)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/bots/missing/external-channels", ExternalChannelsRequest{Allowed: true}), http.StatusNotFound)
	if len(f.backend.Members["company-b"]) != 1 || f.backend.Members["company-b"][0].Member.Status != "active" {
		t.Fatal("cross-company member changed")
	}
}

func TestDangerousActionsRequireTOTPAndAuditFailures(t *testing.T) {
	for _, test := range []struct {
		name, method, path string
		body               any
	}{
		{"revoke all", "POST", "/v1/web/admin/sessions/revoke-all", TOTPConfirmation{TOTPCode: "000000"}},
		{"offboard", "POST", "/v1/web/admin/members/member-1/offboard", OffboardRequest{TOTPCode: "000000", ConfirmHandle: "member"}},
		{"delete channel", "DELETE", "/v1/web/admin/channels/channel-1", DeleteChannelRequest{TOTPCode: "000000", ConfirmName: "general"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			requireStatus(t, f.request(t, test.method, test.path, test.body), http.StatusForbidden)
			if len(f.backend.Audit["company-a"]) != 1 || f.backend.Audit["company-a"][0].Result != "failure" {
				t.Fatalf("failed mutation not audited: %+v", f.backend.Audit)
			}
			encoded, _ := json.Marshal(f.backend.Audit["company-a"])
			if strings.Contains(string(encoded), "000000") {
				t.Fatal("TOTP code stored in audit")
			}
		})
	}
	f := newFixture(t)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/sessions/revoke-all", TOTPConfirmation{TOTPCode: "123"}), http.StatusBadRequest)
	if len(f.sessions.revokedAll) != 0 {
		t.Fatal("sessions revoked without valid TOTP")
	}
}

func TestOffboardProtectionsAndSuccess(t *testing.T) {
	f := newFixture(t)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/owner-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "owner"}), http.StatusConflict)
	if f.backend.Members["company-a"][0].Member.Status != "active" {
		t.Fatal("self offboard succeeded")
	}
	if err := f.backend.OffboardMember(context.Background(), "company-a", "another-owner", "owner-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("last Owner removal error=%v", err)
	}
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/member-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "wrong"}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/member-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "member"}), http.StatusOK)
	member, _ := f.backend.GetMember(context.Background(), "company-a", "member-1")
	if member.Status != "offboarded" {
		t.Fatal("member was not offboarded")
	}
	if f.backend.Devices["company-a"][0].RevokedAt == nil {
		t.Fatal("member device was not revoked")
	}
	if f.backend.Bots["company-a"][0].Member.Status != "offboarded" {
		t.Fatal("owned bot was not disabled")
	}
	if len(f.sessions.revokedMembers) != 1 || f.sessions.revokedMembers[0] != "member-1" {
		t.Fatalf("member sessions not revoked: %+v", f.sessions.revokedMembers)
	}
}

func TestOffboardBotSuccessAndProtections(t *testing.T) {
	f := newFixture(t)
	f.backend.Bots["company-b"] = []Bot{{Member: Member{ID: "bot-b", Kind: "bot", Handle: "otherbot", DisplayName: "OtherBot", Status: "active"}, OwnerMemberID: "owner-b"}}

	// Cross-company bot returns 404 and remains active.
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/bot-b/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "otherbot"}), http.StatusNotFound)
	if f.backend.Bots["company-b"][0].Member.Status != "active" {
		t.Fatal("cross-company bot changed")
	}

	// Wrong confirm_handle returns 400.
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/bot-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "wrong"}), http.StatusBadRequest)

	// Valid bot offboard succeeds with 200 OK, marks bot offboarded, and records an audit event.
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/bot-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "pa"}), http.StatusOK)
	if f.backend.Bots["company-a"][0].Member.Status != "offboarded" {
		t.Fatalf("expected bot-1 offboarded, got %+v", f.backend.Bots["company-a"][0])
	}
	if len(f.sessions.revokedMembers) != 0 {
		t.Fatalf("expected no session revocations for bot, got %+v", f.sessions.revokedMembers)
	}
	// Repeat offboard returns 409 Conflict.
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/members/bot-1/offboard", OffboardRequest{TOTPCode: "123456", ConfirmHandle: "pa"}), http.StatusConflict)
}

func TestRevokeAllIncludesCurrentCompanyOnly(t *testing.T) {
	f := newFixture(t)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/sessions/revoke-all", TOTPConfirmation{TOTPCode: "123456"}), http.StatusOK)
	if len(f.sessions.revokedAll) != 1 || f.sessions.revokedAll[0] != "company-a" {
		t.Fatalf("revoke all=%+v", f.sessions.revokedAll)
	}
}

func TestInvitePlaintextOncePurposeAndMaxUses(t *testing.T) {
	f := newFixture(t)
	createdRecorder := f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{Purpose: PurposeWebRegister, TTLSeconds: 3600, MaxUses: 2})
	requireStatus(t, createdRecorder, http.StatusCreated)
	created := decodeResponse[CreateInviteResponse](t, createdRecorder)
	if created.Code != "GIAN-AAAA-BBBB-7KQ2" || created.Invite.CodeSuffix != "7KQ2" || created.Invite.MaxUses != 2 {
		t.Fatalf("unexpected invite: %+v", created)
	}
	stored := f.backend.Invites["company-a"][0]
	encoded, _ := json.Marshal(stored)
	if strings.Contains(string(encoded), created.Code) || strings.Contains(f.backend.InviteHashes["company-a:"+stored.ID], created.Code) {
		t.Fatal("plaintext invite persisted")
	}
	if len(f.backend.InviteHashes["company-a:"+stored.ID]) != 64 {
		t.Fatal("invite was not SHA-256 hashed")
	}
	listed := f.request(t, "GET", "/v1/web/admin/invites?status=active", nil)
	if strings.Contains(listed.Body.String(), created.Code) || strings.Contains(listed.Body.String(), "code_hash") {
		t.Fatalf("plaintext/hash exposed in list: %s", listed.Body.String())
	}
	if _, err := f.server.ConsumeInvite(context.Background(), "company-a", created.Code, PurposeDesktopEnroll); err == nil {
		t.Fatal("web invite accepted for desktop enrollment")
	}
	first, err := f.server.ConsumeInvite(context.Background(), "company-a", created.Code, PurposeWebRegister)
	if err != nil || first.UseCount != 1 || first.Status != "active" {
		t.Fatalf("first consume=%+v err=%v", first, err)
	}
	second, err := f.server.ConsumeInvite(context.Background(), "company-a", created.Code, PurposeWebRegister)
	if err != nil || second.UseCount != 2 || second.Status != "used" {
		t.Fatalf("second consume=%+v err=%v", second, err)
	}
	if _, err := f.server.ConsumeInvite(context.Background(), "company-a", created.Code, PurposeWebRegister); err == nil {
		t.Fatal("invite exceeded max_uses")
	}
	desktop := decodeResponse[CreateInviteResponse](t, f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{Purpose: PurposeDesktopEnroll, TargetMemberID: stringPointer("member-1"), TTLSeconds: 3600}))
	if _, err := f.server.ConsumeInvite(context.Background(), "company-a", desktop.Code, PurposeWebRegister); err == nil {
		t.Fatal("desktop invite accepted for web registration")
	}
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/invites/"+desktop.Invite.ID+"/revoke", []byte(`{}`)), http.StatusOK)
	if _, err := f.server.ConsumeInvite(context.Background(), "company-a", desktop.Code, PurposeDesktopEnroll); err == nil {
		t.Fatal("revoked invite consumed")
	}
}

func TestInviteDesktopEnrollmentNormalizationAndEmptyFields(t *testing.T) {
	f := newFixture(t)
	empty := "   "
	// Canonical desktop_enrollment with empty optional strings -> target_name/target_handle nil, target_member_id defaults to owner
	rec := f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{
		Purpose:        "desktop_enrollment",
		TargetName:     &empty,
		TargetHandle:   &empty,
		TargetMemberID: &empty,
		TTLSeconds:     3600,
	})
	requireStatus(t, rec, http.StatusCreated)
	created := decodeResponse[CreateInviteResponse](t, rec)
	if created.Invite.Purpose != PurposeDesktopEnroll {
		t.Fatalf("want purpose %q, got %q", PurposeDesktopEnroll, created.Invite.Purpose)
	}
	if created.Invite.TargetName != nil || created.Invite.TargetHandle != nil {
		t.Fatalf("expected empty target_name/target_handle to be nil, got %+v", created.Invite)
	}
	if created.Invite.TargetMemberID == nil || *created.Invite.TargetMemberID != "owner-1" {
		t.Fatalf("expected empty target_member_id to default to owner-1, got %+v", created.Invite)
	}

	// Legacy desktop_enroll alias normalizes to canonical desktop_enrollment and defaults target_member_id to owner
	recLegacy := f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{
		Purpose:    "desktop_enroll",
		TTLSeconds: 3600,
	})
	requireStatus(t, recLegacy, http.StatusCreated)
	legacy := decodeResponse[CreateInviteResponse](t, recLegacy)
	if legacy.Invite.Purpose != PurposeDesktopEnroll {
		t.Fatalf("want legacy alias normalized to %q, got %q", PurposeDesktopEnroll, legacy.Invite.Purpose)
	}
	if legacy.Invite.TargetMemberID == nil || *legacy.Invite.TargetMemberID != "owner-1" {
		t.Fatalf("expected legacy alias target_member_id to default to owner-1, got %+v", legacy.Invite)
	}

	// status=unused maps cleanly to active invites
	listed := f.request(t, "GET", "/v1/web/admin/invites?status=unused", nil)
	requireStatus(t, listed, http.StatusOK)
	resp := decodeResponse[InvitesResponse](t, listed)
	if len(resp.Invites) != 2 {
		t.Fatalf("want 2 unused/active invites, got %d", len(resp.Invites))
	}
}

func TestChannelLifecycleAndMembership(t *testing.T) {
	f := newFixture(t)
	createdRecorder := f.request(t, "POST", "/v1/web/admin/channels", CreateConversationRequest{Name: "launch", MemberIDs: []string{"member-1"}, Discoverable: true})
	requireStatus(t, createdRecorder, http.StatusCreated)
	created := decodeResponse[ConversationResponse](t, createdRecorder)
	if len(created.Conversation.Members) != 2 {
		t.Fatalf("creator/member missing: %+v", created)
	}
	newName, newTopic, private := "launch-private", "Release", false
	updated := decodeResponse[ConversationResponse](t, f.request(t, "PATCH", "/v1/web/admin/channels/"+created.Conversation.ID, UpdateConversationRequest{Name: &newName, Topic: &newTopic, Discoverable: &private}))
	if *updated.Conversation.Name != newName || updated.Conversation.Discoverable {
		t.Fatalf("update failed: %+v", updated)
	}
	archived := decodeResponse[ArchiveChannelResponse](t, f.request(t, "POST", "/v1/web/admin/channels/"+created.Conversation.ID+"/archive", []byte(`{}`)))
	if archived.Conversation.ArchivedAt == nil {
		t.Fatal("archive failed")
	}
	restored := decodeResponse[ArchiveChannelResponse](t, f.request(t, "POST", "/v1/web/admin/channels/"+created.Conversation.ID+"/archive", []byte(`{}`)))
	if restored.Conversation.ArchivedAt != nil {
		t.Fatal("restore failed")
	}
	added := decodeResponse[AddMembersResponse](t, f.request(t, "POST", "/v1/web/admin/channels/channel-1/members", MembersRequest{MemberIDs: []string{"member-1"}}))
	if len(added.AddedMemberIDs) != 1 {
		t.Fatalf("add members=%+v", added)
	}
	removed := decodeResponse[RemoveMemberResponse](t, f.request(t, "DELETE", "/v1/web/admin/channels/channel-1/members/member-1", nil))
	if removed.RemovedMemberID != "member-1" {
		t.Fatalf("remove member=%+v", removed)
	}
	requireStatus(t, f.request(t, "DELETE", "/v1/web/admin/channels/channel-1", DeleteChannelRequest{TOTPCode: "123456", ConfirmName: "wrong"}), http.StatusBadRequest)
	requireStatus(t, f.request(t, "DELETE", "/v1/web/admin/channels/channel-1", DeleteChannelRequest{TOTPCode: "123456", ConfirmName: "general"}), http.StatusOK)
	requireStatus(t, f.request(t, "GET", "/v1/web/admin/channels/channel-1", nil), http.StatusNotFound)
}

func TestBotsAreOverviewOnlyAndExternalPolicyIsPending(t *testing.T) {
	f := newFixture(t)
	bots := decodeResponse[BotsResponse](t, f.request(t, "GET", "/v1/web/admin/bots", nil))
	if len(bots.Bots) != 1 || bots.Bots[0].Presence != "offline" || bots.Bots[0].ExternalChannelsPending {
		t.Fatalf("unexpected bots: %+v", bots)
	}
	updated := decodeResponse[BotResponse](t, f.request(t, "PATCH", "/v1/web/admin/bots/bot-1/external-channels", ExternalChannelsRequest{Allowed: true}))
	if !updated.Bot.ExternalChannelsAllowed || !updated.Bot.ExternalChannelsPending {
		t.Fatalf("pending sync not recorded: %+v", updated)
	}
	if _, err := f.backend.ConfirmBotExternalChannels(context.Background(), "company-a", "bot-1", false); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale Host confirmation error=%v", err)
	}
	confirmed, err := f.backend.ConfirmBotExternalChannels(context.Background(), "company-a", "bot-1", true)
	if err != nil || confirmed.ExternalChannelsPending {
		t.Fatalf("Host confirmation=%+v err=%v", confirmed, err)
	}
	for _, suffix := range []string{"prompt", "memory", "sessions", "plugins"} {
		requireStatus(t, f.request(t, "GET", "/v1/web/admin/bots/bot-1/"+suffix, nil), http.StatusNotFound)
	}
}

func TestSettingsRegistrationAndAttachmentLimit(t *testing.T) {
	f := newFixture(t)
	initial := decodeResponse[SettingsResponse](t, f.request(t, "GET", "/v1/web/admin/settings", nil))
	if !initial.Settings.AllowRegistration || initial.Settings.MaxAttachmentBytes != 25*1024*1024 {
		t.Fatalf("defaults=%+v", initial)
	}
	name, registration, devices, limit := "Richlogic", false, false, int64(50*1024*1024)
	updatedRecorder := f.request(t, "PATCH", "/v1/web/admin/settings", UpdateSettingsRequest{Name: &name, AllowRegistration: &registration, AllowNewDevices: &devices, MaxAttachmentBytes: &limit})
	requireStatus(t, updatedRecorder, http.StatusOK)
	updated := decodeResponse[SettingsResponse](t, updatedRecorder)
	if updated.Settings.Name != name || updated.Settings.AllowRegistration || updated.Settings.AllowNewDevices || updated.Settings.MaxAttachmentBytes != limit {
		t.Fatalf("settings=%+v", updated.Settings)
	}
	tooLarge := int64(101 * 1024 * 1024)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/settings", UpdateSettingsRequest{MaxAttachmentBytes: &tooLarge}), http.StatusBadRequest)
}

func TestAuditFiltersSummaryAndSecretRedaction(t *testing.T) {
	f := newFixture(t)
	invite := decodeResponse[CreateInviteResponse](t, f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{Purpose: PurposeWebRegister, TTLSeconds: 3600}))
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/sessions/revoke-all", TOTPConfirmation{TOTPCode: "123456"}), http.StatusOK)
	f.backend.Audit["company-a"] = append(f.backend.Audit["company-a"], AuditEvent{ID: "login-failure", Action: "auth.login", Result: "failure", CreatedAt: formatTime(testNow), Changes: json.RawMessage(`{"password":"do-not-store","totp_code":"123456","safe":true}`)})
	response := f.request(t, "GET", "/v1/web/admin/audit?action=invite.created&result=success&actor=owner-1&from=2030-01-01T00:00:00Z&to=2030-01-03T00:00:00Z", nil)
	requireStatus(t, response, http.StatusOK)
	if strings.Contains(response.Body.String(), invite.Code) || strings.Contains(response.Body.String(), "123456") || strings.Contains(response.Body.String(), "do-not-store") {
		t.Fatalf("secrets exposed in audit: %s", response.Body.String())
	}
	filtered := decodeResponse[AuditResponse](t, response)
	if len(filtered.Events) != 1 || filtered.Events[0].Action != "invite.created" || filtered.Summary.FailedLoginsToday != 1 {
		t.Fatalf("audit=%+v", filtered)
	}
	all := decodeResponse[AuditResponse](t, f.request(t, "GET", "/v1/web/admin/audit", nil))
	if len(all.Events) != 3 {
		t.Fatalf("all audit events=%d", len(all.Events))
	}
	for _, event := range all.Events {
		if !strings.Contains(string(event.Changes), "[redacted]") && event.ID == "login-failure" {
			t.Fatalf("secret fields not redacted: %s", event.Changes)
		}
	}
}

func TestLogoUploadValidationAndDelete(t *testing.T) {
	f := newFixture(t)
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	response := f.multipartLogo(t, "logo.png", pngBytes.Bytes())
	requireStatus(t, response, http.StatusOK)
	if f.logos.contentType != "image/png" || !bytes.Equal(f.logos.data, pngBytes.Bytes()) {
		t.Fatal("PNG was not stored")
	}
	settings := decodeResponse[SettingsResponse](t, response)
	if settings.Settings.LogoURL == nil || *settings.Settings.LogoURL != f.logos.url {
		t.Fatalf("logo settings=%+v", settings)
	}
	response = f.multipartLogo(t, "logo.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	requireStatus(t, response, http.StatusBadRequest)
	response = f.multipartLogo(t, "logo.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><path d="M0 0h10v10z"/></svg>`))
	requireStatus(t, response, http.StatusOK)
	requireStatus(t, f.request(t, "DELETE", "/v1/web/admin/settings/logo", []byte(`{}`)), http.StatusOK)
	if !f.logos.deleted {
		t.Fatal("logo was not deleted")
	}
}

func (f *fixture) multipartLogo(t *testing.T, filename string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("logo", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/web/admin/settings/logo", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	f.server.ServeHTTP(recorder, req)
	return recorder
}

func TestEverySuccessfulMutationIsAudited(t *testing.T) {
	f := newFixture(t)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/devices/device-1/revoke", []byte(`{}`)), http.StatusOK)
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/sessions/session-member/revoke", []byte(`{}`)), http.StatusOK)
	invite := decodeResponse[CreateInviteResponse](t, f.request(t, "POST", "/v1/web/admin/invites", CreateInviteRequest{Purpose: PurposeWebRegister, TTLSeconds: 3600}))
	requireStatus(t, f.request(t, "POST", "/v1/web/admin/invites/"+invite.Invite.ID+"/revoke", []byte(`{}`)), http.StatusOK)
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/bots/bot-1/external-channels", ExternalChannelsRequest{Allowed: true}), http.StatusOK)
	name := "New Name"
	requireStatus(t, f.request(t, "PATCH", "/v1/web/admin/settings", UpdateSettingsRequest{Name: &name}), http.StatusOK)
	if len(f.backend.Audit["company-a"]) != 6 {
		t.Fatalf("audit entries=%d want=6: %+v", len(f.backend.Audit["company-a"]), f.backend.Audit["company-a"])
	}
	for _, event := range f.backend.Audit["company-a"] {
		if event.Result != "success" || event.ActorID == nil || *event.ActorID != "owner-1" {
			t.Fatalf("bad audit entry: %+v", event)
		}
	}
}
