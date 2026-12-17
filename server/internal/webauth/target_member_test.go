package webauth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCompleteAccountReusesTargetMemberID(t *testing.T) {
	f := newWebFixture(t)
	ctx := context.Background()

	// Bootstrap owner reusing an existing unbound human desktop member.
	f.store.AddMember("mem_desktop_owner", "human", "active", "")
	f.store.CreateBootstrapToken("boot-tok", f.now.Add(15*time.Minute))
	sid := setupID(t, f.request(t, "POST", "/v1/web/auth/bootstrap/verify-token", map[string]string{"token": "boot-tok"}, nil, "", testOrigin))
	res := f.request(t, "POST", "/v1/web/auth/bootstrap", map[string]any{
		"setup_id":         sid,
		"company_name":     "Acme",
		"display_name":     "Owner",
		"handle":           "owner",
		"password":         "owner password 123",
		"target_member_id": "mem_desktop_owner",
	}, nil, "", testOrigin)
	requireStatus(t, res, http.StatusOK)

	owner, err := f.store.FindIdentityByID(ctx, "mem_desktop_owner")
	if err != nil || owner.MemberID != "mem_desktop_owner" {
		t.Fatalf("expected owner to reuse mem_desktop_owner, got %#v err=%v", owner, err)
	}
	companyID := owner.Company.ID

	// Register member reusing an unbound active human in the same company.
	f.store.AddMember("mem_alice", "human", "active", companyID)
	f.store.CreateInviteWithTarget(companyID, "INV-ALICE-0001", "mem_alice")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-ALICE-0001"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "Alice",
		"handle":       "alice",
		"password":     "alice password 123",
	}, nil, "", testOrigin)
	requireStatus(t, res, http.StatusOK)

	alice, err := f.store.FindIdentityByID(ctx, "mem_alice")
	if err != nil || alice.MemberID != "mem_alice" {
		t.Fatalf("expected alice to reuse mem_alice, got %#v err=%v", alice, err)
	}

	// Reject already-bound target_member_id.
	f.store.CreateInviteWithTarget(companyID, "INV-HIJACK-0002", "mem_alice")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-HIJACK-0002"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "Mallory",
		"handle":       "mallory",
		"password":     "mallory password 123",
	}, nil, "", testOrigin)
	requireError(t, res, http.StatusConflict, "CONFLICT")

	// Reject bot target_member_id.
	f.store.AddMember("mem_bot", "bot", "active", companyID)
	f.store.CreateInviteWithTarget(companyID, "INV-BOT-0003", "mem_bot")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-BOT-0003"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "BotUser",
		"handle":       "botuser",
		"password":     "botuser password 123",
	}, nil, "", testOrigin)
	requireError(t, res, http.StatusConflict, "CONFLICT")

	// Reject offboarded human target_member_id.
	f.store.AddMember("mem_gone", "human", "offboarded", companyID)
	f.store.CreateInviteWithTarget(companyID, "INV-GONE-0004", "mem_gone")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-GONE-0004"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "Gone",
		"handle":       "goneuser",
		"password":     "goneuser password 123",
	}, nil, "", testOrigin)
	requireError(t, res, http.StatusConflict, "CONFLICT")

	// Reject member belonging to a different company.
	f.store.AddMember("mem_other_co", "human", "active", "comp_other")
	f.store.CreateInviteWithTarget(companyID, "INV-OTHER-0005", "mem_other_co")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-OTHER-0005"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "Other",
		"handle":       "otheruser",
		"password":     "otheruser password 123",
	}, nil, "", testOrigin)
	requireError(t, res, http.StatusConflict, "CONFLICT")

	// Reject nonexistent target_member_id.
	f.store.CreateInviteWithTarget(companyID, "INV-MISS-0006", "mem_does_not_exist")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-MISS-0006"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":     sid,
		"display_name": "Missing",
		"handle":       "missuser",
		"password":     "missuser password 123",
	}, nil, "", testOrigin)
	requireError(t, res, http.StatusConflict, "CONFLICT")

	// Registration ignores caller-supplied target_member_id when invite has none.
	f.store.AddMember("mem_victim", "human", "active", companyID)
	f.store.CreateInvite(companyID, "INV-PLAIN-0007")
	sid = setupID(t, f.request(t, "POST", "/v1/web/auth/register/verify-invite", map[string]string{"invite": "INV-PLAIN-0007"}, nil, "", testOrigin))
	res = f.request(t, "POST", "/v1/web/auth/register", map[string]any{
		"setup_id":         sid,
		"display_name":     "Plain",
		"handle":           "plainuser",
		"password":         "plainuser password 123",
		"target_member_id": "mem_victim",
	}, nil, "", testOrigin)
	requireStatus(t, res, http.StatusOK)
	ident := "plainuser"
	plain, err := f.store.FindIdentity(ctx, "Acme", &ident)
	if err != nil {
		t.Fatal(err)
	}
	if plain.MemberID == "mem_victim" {
		t.Fatal("registration must not honor caller-supplied target_member_id")
	}
}
