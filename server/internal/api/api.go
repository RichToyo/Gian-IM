package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/reactions"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

type AdminEnrollInput struct {
	EnrollmentCode string
	PublicKey      string
	DeviceLabel    string
	Platform       model.DevicePlatform
}

type AdminInviteEnroller func(ctx context.Context, in AdminEnrollInput) (*store.EnrollResult, error)

type CompanyResolver func(ctx context.Context, memberID string) (string, error)

type Options struct {
	EnrollRateLimitMax    int
	EnrollRateLimitWindow time.Duration
	TrustProxyHeaders     bool
	EnrollAdminInvite     AdminInviteEnroller
	Reactions             *reactions.Service
	CompanyResolver       CompanyResolver
	Avatars               *avatar.Store
}

type Server struct {
	store             store.Store
	verifier          *auth.Verifier
	hub               *ws.Hub
	enrollLimiter     *SlidingWindowLimiter
	idempLocks        *idempotencyLocks
	trustProxy        bool
	enrollAdminInvite AdminInviteEnroller
	reactions         *reactions.Service
	companyResolver   CompanyResolver
	avatars           *avatar.Store
}

func NewServer(s store.Store, verifier *auth.Verifier, hub *ws.Hub, opts Options) *Server {
	maxHits := opts.EnrollRateLimitMax
	if maxHits <= 0 {
		maxHits = 10
	}
	win := opts.EnrollRateLimitWindow
	if win <= 0 {
		win = 15 * time.Minute
	}
	return &Server{
		store:             s,
		verifier:          verifier,
		hub:               hub,
		enrollLimiter:     NewSlidingWindowLimiter(maxHits, win),
		idempLocks:        newIdempotencyLocks(),
		trustProxy:        opts.TrustProxyHeaders,
		enrollAdminInvite: opts.EnrollAdminInvite,
		reactions:         opts.Reactions,
		companyResolver:   opts.CompanyResolver,
		avatars:           opts.Avatars,
	}
}

func (s *Server) SetAvatarStore(st *avatar.Store) {
	s.avatars = st
}

func (s *Server) syncAvatar(member *model.Member) {
	if s.avatars == nil || member == nil {
		return
	}
	if _, _, err := s.avatars.SyncFromMetadata(member.ID, member.Metadata); err != nil {
		slog.Warn("sync member avatar to disk failed", "member_id", member.ID, "error", err)
	}
}

func (s *Server) SetAdminInviteEnroller(fn AdminInviteEnroller) {
	s.enrollAdminInvite = fn
}

func (s *Server) SetReactionService(svc *reactions.Service) {
	s.reactions = svc
}

func (s *Server) SetCompanyResolver(fn CompanyResolver) {
	s.companyResolver = fn
}

// RegisterRoutes mounts all 18 Gian-IM v0.1 protocol endpoints (17 REST + /v1/ws).
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	authed := func(h http.HandlerFunc) http.Handler {
		return s.verifier.Middleware(WriteError, h)
	}
	authedIdemp := func(h http.HandlerFunc) http.Handler {
		return s.verifier.Middleware(WriteError, s.withIdempotency(h))
	}

	// 1. Health
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	// 2. Device enrollment (unauthenticated, rate-limited)
	mux.HandleFunc("POST /v1/enroll", s.handleEnroll)

	// 3-4. Identity & Directory
	mux.Handle("GET /v1/me", authed(s.handleGetMe))
	mux.Handle("GET /v1/members", authed(s.handleListMembers))
	mux.Handle("GET /v1/members/{id}", authed(s.handleGetMember))
	mux.Handle("PATCH /v1/members/me", authed(s.handleUpdateProfile))

	// 4b. Device APNs Push Token Registration
	mux.Handle("POST /v1/devices/push-token", authed(s.handleUpsertPushToken))
	mux.Handle("DELETE /v1/devices/push-token", authed(s.handleDeletePushToken))

	// 5-6. Hosted Bot Lifecycle
	mux.Handle("POST /v1/bots", authedIdemp(s.handleOnboardBot))
	mux.Handle("PATCH /v1/bots/{botId}", authed(s.handleUpdateBot))
	mux.Handle("DELETE /v1/bots/{botId}", authed(s.handleOffboardBot))

	// 7-13. Conversations & Membership
	mux.Handle("GET /v1/conversations", authed(s.handleListConversations))
	mux.Handle("POST /v1/conversations", authedIdemp(s.handleCreateChannel))
	mux.Handle("POST /v1/conversations/dm", authedIdemp(s.handleGetOrCreateDM))
	mux.Handle("GET /v1/conversations/{id}", authed(s.handleGetConversation))
	mux.Handle("PATCH /v1/conversations/{id}", authed(s.handleUpdateConversation))
	mux.Handle("GET /v1/channels/discoverable", authed(s.handleListDiscoverableChannels))
	mux.Handle("POST /v1/conversations/{id}/members", authedIdemp(s.handleAddConversationMembers))
	mux.Handle("POST /v1/conversations/{id}/join", authedIdemp(s.handleJoinChannel))
	mux.Handle("DELETE /v1/conversations/{id}/members/{memberId}", authed(s.handleRemoveConversationMember))

	// 14-16. Messages & Read Cursors
	mux.Handle("GET /v1/conversations/{id}/messages", authed(s.handleListMessages))
	mux.Handle("POST /v1/conversations/{id}/messages", authed(s.handleSendMessage))
	mux.Handle("POST /v1/conversations/{id}/messages/import", authed(s.handleImportMessages))
	mux.Handle("PUT /v1/conversations/{id}/messages/{messageId}/reactions", authed(s.handleToggleReaction))
	mux.Handle("POST /v1/conversations/{id}/read", authed(s.handleMarkRead))

	// 17. Event Catch-Up
	mux.Handle("GET /v1/events", authed(s.handleListEvents))

	// 18. WebSocket Sync Stream
	mux.Handle("GET /v1/ws", authed(s.handleWS))
}

// --- 6.1 GET /healthz ---

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":  "degraded",
			"version": model.ProtocolVersion,
			"db":      "error",
		})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"version": model.ProtocolVersion,
		"db":      "ok",
	})
}

// --- 6.2 POST /v1/enroll ---

type enrollRequest struct {
	EnrollmentCode string               `json:"enrollment_code"`
	PublicKey      string               `json:"public_key"`
	DeviceLabel    string               `json:"device_label"`
	Platform       model.DevicePlatform `json:"platform"`
}

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	ip := ClientIP(r, s.trustProxy)
	if allowed, retryAfter := s.enrollLimiter.Allow(ip); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		WriteError(w, model.NewErrorWithDetails(model.CodeRateLimited, "Too many enrollment attempts. Please try again later.", map[string]any{
			"retry_after_seconds": retryAfter,
		}))
		return
	}

	var req enrollRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}

	if strings.TrimSpace(req.EnrollmentCode) == "" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "enrollment_code is required."))
		return
	}
	if _, err := model.ValidatePublicKey(req.PublicKey); err != nil {
		WriteError(w, err)
		return
	}
	if err := model.ValidateDeviceLabel(req.DeviceLabel); err != nil {
		WriteError(w, err)
		return
	}
	platform, err := model.ValidatePlatform(req.Platform)
	if err != nil {
		WriteError(w, err)
		return
	}

	label := strings.TrimSpace(req.DeviceLabel)
	res, err := s.store.EnrollDevice(r.Context(), store.EnrollInput{
		CodeHash:    id.HashEnrollmentCode(req.EnrollmentCode),
		PublicKey:   req.PublicKey,
		DeviceLabel: label,
		Platform:    platform,
	})
	if err != nil && s.enrollAdminInvite != nil {
		if ae, ok := model.AsAppError(err); ok && ae.Code == model.CodeEnrollmentCodeInvalid {
			res, err = s.enrollAdminInvite(r.Context(), AdminEnrollInput{
				EnrollmentCode: req.EnrollmentCode,
				PublicKey:      req.PublicKey,
				DeviceLabel:    label,
				Platform:       platform,
			})
		}
	}
	if err != nil {
		WriteError(w, err)
		return
	}

	if res.Event != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *res.Event)
	}

	WriteJSON(w, http.StatusCreated, map[string]any{
		"device_id": res.Device.ID,
		"member_id": res.Member.ID,
		"member":    res.Member,
		"device":    res.Device,
	})
}

// --- 6.3 GET /v1/me ---

func (s *Server) handleGetMe(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	res, err := s.store.GetMe(r.Context(), p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}
	if res.HostedBots == nil {
		res.HostedBots = []model.Member{}
	}
	hostedBots := res.HostedBots
	if !parseBoolQuery(r.URL.Query().Get("include_avatars")) {
		hostedBots = model.StripMembersInlineAvatars(hostedBots, model.DefaultMaxInlineDataURLBytes)
	}
	companyID := ""
	if s.companyResolver != nil {
		if id, err := s.companyResolver(r.Context(), p.Member.ID); err == nil {
			companyID = id
		}
	} else if cr, ok := s.store.(interface {
		ResolveCompanyID(context.Context, string) (string, error)
	}); ok {
		if id, err := cr.ResolveCompanyID(r.Context(), p.Member.ID); err == nil {
			companyID = id
		}
	}
	res.Member.Online = s.memberOnline(res.Member)
	for i := range hostedBots {
		hostedBots[i].Online = s.memberOnline(hostedBots[i])
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"company_id":  companyID,
		"member":      res.Member,
		"device":      res.Device,
		"hosted_bots": hostedBots,
		"latest_seq":  res.LatestSeq,
	})
}

func (s *Server) memberOnline(m model.Member) bool {
	if s.hub == nil || m.Status != model.MemberStatusActive {
		return false
	}
	if m.Kind == model.MemberKindBot {
		return m.HostDeviceID != nil && *m.HostDeviceID != "" && s.hub.IsDeviceConnected(*m.HostDeviceID)
	}
	return s.hub.IsMemberConnected(m.ID)
}

// --- 6.4 GET /v1/members ---

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var filter store.ListMembersFilter

	if kindStr := q.Get("kind"); kindStr != "" {
		k := model.MemberKind(kindStr)
		if k != model.MemberKindHuman && k != model.MemberKindBot {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "kind must be 'human' or 'bot'."))
			return
		}
		filter.Kind = &k
	}
	if statusStr := q.Get("status"); statusStr != "" {
		st := model.MemberStatus(statusStr)
		if st != model.MemberStatusActive && st != model.MemberStatusOffboarded {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "status must be 'active' or 'offboarded'."))
			return
		}
		filter.Status = &st
	}
	if hostDevID := strings.TrimSpace(q.Get("host_device_id")); hostDevID != "" {
		filter.HostDeviceID = &hostDevID
	}

	members, err := s.store.ListMembers(r.Context(), filter)
	if err != nil {
		WriteError(w, err)
		return
	}
	if members == nil {
		members = []model.Member{}
	}
	if !parseBoolQuery(q.Get("include_avatars")) {
		members = model.StripMembersInlineAvatars(members, model.DefaultMaxInlineDataURLBytes)
	}
	for i := range members {
		members[i].Online = s.memberOnline(members[i])
	}
	WriteJSON(w, http.StatusOK, map[string]any{"members": members})
}

// --- 6.4b GET /v1/members/:id ---

func (s *Server) handleGetMember(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	memberID := strings.TrimSpace(r.PathValue("id"))
	if memberID == "" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "member id is required."))
		return
	}
	if memberID == "me" {
		memberID = p.Member.ID
	}
	member, err := s.getMemberByID(r.Context(), memberID)
	if err != nil {
		WriteError(w, err)
		return
	}
	member.Online = s.memberOnline(*member)
	WriteJSON(w, http.StatusOK, map[string]any{"member": member})
}

// --- 6.4c POST/DELETE /v1/devices/push-token ---

type upsertPushTokenRequest struct {
	Token       string `json:"token"`
	Environment string `json:"environment,omitempty"`
	BundleID    string `json:"bundle_id,omitempty"`
}

func (s *Server) handleUpsertPushToken(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req upsertPushTokenRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	normalizedToken, err := model.ValidatePushToken(req.Token)
	if err != nil {
		WriteError(w, err)
		return
	}
	env := strings.ToLower(strings.TrimSpace(req.Environment))
	if env == "" {
		env = "production"
	}
	if env != "sandbox" && env != "production" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "environment must be 'sandbox' or 'production'."))
		return
	}
	bundleID := strings.TrimSpace(req.BundleID)
	if len(bundleID) > 255 {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "bundle_id must be at most 255 characters."))
		return
	}
	platform := string(p.Device.Platform)
	if platform == "" || platform == string(model.DevicePlatformUnknown) {
		platform = string(model.DevicePlatformIOS)
	}
	if err := s.store.UpsertDevicePushToken(r.Context(), model.DevicePushToken{
		DeviceID:    p.Device.ID,
		MemberID:    p.Member.ID,
		Platform:    platform,
		Token:       normalizedToken,
		Environment: env,
		BundleID:    bundleID,
		UpdatedAt:   model.Now(),
	}); err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeletePushToken(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	if err := s.store.DeleteDevicePushTokens(r.Context(), p.Device.ID); err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) getMemberByID(ctx context.Context, memberID string) (*model.Member, error) {
	if getter, ok := s.store.(interface {
		GetMember(context.Context, string) (*model.Member, error)
	}); ok {
		return getter.GetMember(ctx, memberID)
	}
	members, err := s.store.ListMembers(ctx, store.ListMembersFilter{})
	if err != nil {
		return nil, err
	}
	for i := range members {
		if members[i].ID == memberID {
			m := members[i]
			return &m, nil
		}
	}
	return nil, model.NewError(model.CodeNotFound, "Member not found.")
}

func parseBoolQuery(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

type updateProfileRequest struct {
	DisplayName string          `json:"display_name"`
	AvatarURL   *string         `json:"avatar_url"`
	Look        json.RawMessage `json:"look_json"`
}

func (s *Server) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req updateProfileRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if err := model.ValidateDisplayName(req.DisplayName); err != nil {
		WriteError(w, err)
		return
	}
	if req.AvatarURL != nil && len(*req.AvatarURL) > 512 {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "avatar_url must be at most 512 characters."))
		return
	}
	var look map[string]any
	if len(req.Look) == 0 || json.Unmarshal(req.Look, &look) != nil || look == nil {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "look_json must be a JSON object."))
		return
	}
	member, ev, err := s.store.UpdateMemberProfile(r.Context(), store.UpdateMemberProfileInput{
		MemberID: p.Member.ID, DisplayName: strings.TrimSpace(req.DisplayName), AvatarURL: req.AvatarURL, Look: req.Look,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	s.syncAvatar(member)
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"member": member})
}

// --- 6.5 POST /v1/bots ---

type onboardBotRequest struct {
	Handle      string          `json:"handle"`
	DisplayName string          `json:"display_name"`
	AvatarURL   *string         `json:"avatar_url"`
	HostLabel   *string         `json:"host_label"`
	Metadata    json.RawMessage `json:"metadata"`
}

func (s *Server) handleOnboardBot(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req onboardBotRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}

	if err := model.ValidateHandle(req.Handle); err != nil {
		WriteError(w, err)
		return
	}
	if err := model.ValidateDisplayName(req.DisplayName); err != nil {
		WriteError(w, err)
		return
	}
	if req.AvatarURL != nil && len(*req.AvatarURL) > 512 {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "avatar_url must be at most 512 characters."))
		return
	}

	hostLabel := p.Device.DeviceLabel
	if req.HostLabel != nil {
		trimmed := strings.TrimSpace(*req.HostLabel)
		if len(trimmed) > 128 {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "host_label must be at most 128 characters."))
			return
		}
		if trimmed != "" {
			hostLabel = trimmed
		}
	}

	var meta json.RawMessage
	if len(req.Metadata) > 0 {
		trimmed := bytes.TrimSpace(req.Metadata)
		if !bytes.Equal(trimmed, []byte("null")) {
			var obj map[string]any
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				WriteError(w, model.NewError(model.CodeInvalidArgument, "metadata must be a JSON object or null."))
				return
			}
			meta = trimmed
		}
	}

	bot, ev, err := s.store.OnboardBot(r.Context(), store.OnboardBotInput{
		OwnerMemberID: p.Member.ID,
		HostDeviceID:  p.Device.ID,
		Handle:        req.Handle,
		DisplayName:   strings.TrimSpace(req.DisplayName),
		AvatarURL:     req.AvatarURL,
		HostLabel:     hostLabel,
		Metadata:      meta,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	s.syncAvatar(bot)
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"bot": bot})
}

// --- 6.5b PATCH /v1/bots/:botId ---

type updateBotRequest struct {
	DisplayName optionalNullableString `json:"display_name"`
	AvatarURL   optionalNullableString `json:"avatar_url"`
	HostLabel   optionalNullableString `json:"host_label"`
	Metadata    json.RawMessage        `json:"metadata"`
}

func (s *Server) handleUpdateBot(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req updateBotRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	hasMetadata := len(bytes.TrimSpace(req.Metadata)) > 0
	if !req.DisplayName.Set && !req.AvatarURL.Set && !req.HostLabel.Set && !hasMetadata {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "At least one of display_name, avatar_url, host_label, or metadata must be provided."))
		return
	}

	in := store.UpdateBotInput{
		BotID:        r.PathValue("botId"),
		HostDeviceID: p.Device.ID,
	}
	if req.DisplayName.Set {
		if req.DisplayName.Value == nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "display_name cannot be null."))
			return
		}
		if err := model.ValidateDisplayName(*req.DisplayName.Value); err != nil {
			WriteError(w, err)
			return
		}
		in.HasDisplayName = true
		in.DisplayName = strings.TrimSpace(*req.DisplayName.Value)
	}
	if req.AvatarURL.Set {
		if req.AvatarURL.Value != nil && len(*req.AvatarURL.Value) > 512 {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "avatar_url must be at most 512 characters."))
			return
		}
		in.HasAvatarURL = true
		in.AvatarURL = req.AvatarURL.Value
	}
	if req.HostLabel.Set {
		if req.HostLabel.Value == nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "host_label cannot be null."))
			return
		}
		trimmed := strings.TrimSpace(*req.HostLabel.Value)
		if trimmed == "" || len(trimmed) > 128 {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "host_label must be between 1 and 128 characters."))
			return
		}
		in.HasHostLabel = true
		in.HostLabel = trimmed
	}
	if hasMetadata {
		trimmed := bytes.TrimSpace(req.Metadata)
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "metadata must be a JSON object."))
			return
		}
		in.HasMetadata = true
		in.Metadata = trimmed
	}

	bot, ev, err := s.store.UpdateBot(r.Context(), in)
	if err != nil {
		WriteError(w, err)
		return
	}
	s.syncAvatar(bot)
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"bot": bot})
}

// --- 6.6 DELETE /v1/bots/:botId ---

func (s *Server) handleOffboardBot(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	botID := r.PathValue("botId")
	bot, ev, err := s.store.OffboardBot(r.Context(), botID, p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"bot": bot})
}

// --- 6.7 GET /v1/conversations ---

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	vis, err := s.store.GetVisibilityMemberIDs(r.Context(), p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}
	convs, err := s.store.ListConversations(r.Context(), vis, p.Member.ID)
	if err != nil {
		WriteError(w, err)
		return
	}
	if convs == nil {
		convs = []model.ConversationSummary{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"conversations": convs})
}

func (s *Server) handleListDiscoverableChannels(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	channels, err := s.store.ListDiscoverableChannels(r.Context(), p.Member.ID, r.URL.Query().Get("q"))
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"channels": channels})
}

func (s *Server) handleJoinChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	conversation, added, ev, err := s.store.AddConversationMembers(r.Context(), store.AddMembersInput{
		ConversationID: r.PathValue("id"), ActingMemberID: p.Member.ID, MemberIDs: []string{p.Member.ID},
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"conversation": conversation, "added_member_ids": added})
}

// --- 6.8 POST /v1/conversations ---

type createChannelRequest struct {
	Name         string   `json:"name"`
	Topic        *string  `json:"topic"`
	MemberIDs    []string `json:"member_ids"`
	AsBotID      *string  `json:"as_bot_id"`
	Discoverable bool     `json:"discoverable"`
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req createChannelRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}

	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	name, err := model.ValidateChannelName(req.Name)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err := model.ValidateTopic(req.Topic); err != nil {
		WriteError(w, err)
		return
	}

	conv, ev, err := s.store.CreateChannel(r.Context(), store.CreateChannelInput{
		ActingMemberID: actingID,
		Name:           name,
		Topic:          req.Topic,
		MemberIDs:      req.MemberIDs,
		Discoverable:   req.Discoverable,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"conversation": conv})
}

// --- 6.9 POST /v1/conversations/dm ---

type getOrCreateDMRequest struct {
	PeerMemberID string  `json:"peer_member_id"`
	AsBotID      *string `json:"as_bot_id"`
}

func (s *Server) handleGetOrCreateDM(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req getOrCreateDMRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if strings.TrimSpace(req.PeerMemberID) == "" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "peer_member_id is required."))
		return
	}
	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	conv, created, ev, err := s.store.GetOrCreateDM(r.Context(), actingID, req.PeerMemberID)
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	WriteJSON(w, status, map[string]any{
		"conversation": conv,
		"created":      created,
	})
}

// --- 6.10 GET /v1/conversations/:id ---

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	vis, err := s.store.GetVisibilityMemberIDs(r.Context(), p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}
	res, err := s.store.GetConversation(r.Context(), r.PathValue("id"), vis)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"conversation": res.Conversation,
		"members":      res.Members,
		"read_cursors": res.ReadCursors,
	})
}

// --- 6.11 PATCH /v1/conversations/:id ---

type optionalNullableString struct {
	Set   bool
	Value *string
}

func (o *optionalNullableString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

type updateConversationRequest struct {
	Name    optionalNullableString `json:"name"`
	Topic   optionalNullableString `json:"topic"`
	AsBotID *string                `json:"as_bot_id"`
}

func (s *Server) handleUpdateConversation(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req updateConversationRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if !req.Name.Set && !req.Topic.Set {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "At least one of name or topic must be provided."))
		return
	}

	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	in := store.UpdateConversationInput{
		ConversationID: r.PathValue("id"),
		ActingMemberID: actingID,
	}
	if req.Name.Set {
		if req.Name.Value == nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "Channel name cannot be null."))
			return
		}
		validName, err := model.ValidateChannelName(*req.Name.Value)
		if err != nil {
			WriteError(w, err)
			return
		}
		in.HasName = true
		in.Name = validName
	}
	if req.Topic.Set {
		if err := model.ValidateTopic(req.Topic.Value); err != nil {
			WriteError(w, err)
			return
		}
		in.HasTopic = true
		in.Topic = req.Topic.Value
	}

	conv, ev, err := s.store.UpdateConversation(r.Context(), in)
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"conversation": conv})
}

// --- 6.12 POST /v1/conversations/:id/members ---

type addMembersRequest struct {
	MemberIDs []string `json:"member_ids"`
	AsBotID   *string  `json:"as_bot_id"`
}

func (s *Server) handleAddConversationMembers(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req addMembersRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if len(req.MemberIDs) == 0 {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "member_ids must be a non-empty array."))
		return
	}
	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	conv, added, ev, err := s.store.AddConversationMembers(r.Context(), store.AddMembersInput{
		ConversationID: r.PathValue("id"),
		ActingMemberID: actingID,
		MemberIDs:      req.MemberIDs,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	if added == nil {
		added = []string{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"conversation":     conv,
		"added_member_ids": added,
	})
}

// --- 6.13 DELETE /v1/conversations/:id/members/:memberId ---

func (s *Server) handleRemoveConversationMember(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var asBotID *string
	if v := strings.TrimSpace(r.URL.Query().Get("as_bot_id")); v != "" {
		asBotID = &v
	}
	actingID, err := s.resolveActingMemberID(r, p, asBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	targetID := r.PathValue("memberId")
	conv, ev, err := s.store.RemoveConversationMember(r.Context(), store.RemoveMemberInput{
		ConversationID: r.PathValue("id"),
		ActingMemberID: actingID,
		TargetMemberID: targetID,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"conversation":      conv,
		"removed_member_id": targetID,
	})
}

// --- 6.14 GET /v1/conversations/:id/messages ---

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	q := r.URL.Query()

	var rootID, beforeID, afterID *string
	if v := strings.TrimSpace(q.Get("root_id")); v != "" {
		rootID = &v
	}
	if v := strings.TrimSpace(q.Get("before_id")); v != "" {
		beforeID = &v
	}
	if v := strings.TrimSpace(q.Get("after_id")); v != "" {
		afterID = &v
	}
	if beforeID != nil && afterID != nil {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "before_id and after_id are mutually exclusive."))
		return
	}

	limit := 50
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 || n > 100 {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "limit must be an integer between 1 and 100."))
			return
		}
		limit = n
	}

	vis, err := s.store.GetVisibilityMemberIDs(r.Context(), p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}

	msgs, hasMore, err := s.store.ListMessages(r.Context(), store.ListMessagesInput{
		ConversationID:      r.PathValue("id"),
		VisibilityMemberIDs: vis,
		RootID:              rootID,
		BeforeID:            beforeID,
		AfterID:             afterID,
		Limit:               limit,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if msgs == nil {
		msgs = []model.Message{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"has_more": hasMore,
	})
}

// --- 6.15 POST /v1/conversations/:id/messages ---

type sendMessageRequest struct {
	ClientMsgID string   `json:"client_msg_id"`
	Body        string   `json:"body"`
	RootID      *string  `json:"root_id"`
	Mentions    []string `json:"mentions"`
	AsBotID     *string  `json:"as_bot_id"`
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req sendMessageRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}

	if err := model.ValidateClientMsgID(req.ClientMsgID); err != nil {
		WriteError(w, err)
		return
	}
	if err := model.ValidateMessageBody(req.Body); err != nil {
		WriteError(w, err)
		return
	}
	if len(req.Mentions) > model.MaxMentionsPerMsg {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "mentions exceeds maximum of 64 entries."))
		return
	}
	if req.RootID != nil && strings.TrimSpace(*req.RootID) == "" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "root_id must be null or a valid message ID."))
		return
	}

	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	msg, created, ev, err := s.store.SendMessage(r.Context(), store.SendMessageInput{
		ConversationID: r.PathValue("id"),
		SenderMemberID: actingID,
		SenderDeviceID: p.Device.ID,
		ClientMsgID:    req.ClientMsgID,
		RootID:         req.RootID,
		Body:           req.Body,
		Mentions:       req.Mentions,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	WriteJSON(w, status, map[string]any{"message": msg})
}

const maxImportMessagesBatch = 100

type importMessageRequestItem struct {
	ClientMsgID string   `json:"client_msg_id"`
	Body        string   `json:"body"`
	RootID      *string  `json:"root_id"`
	Mentions    []string `json:"mentions"`
	AsBotID     *string  `json:"as_bot_id"`
	CreatedAt   string   `json:"created_at"`
}

type importMessagesRequest struct {
	Items []importMessageRequestItem `json:"items"`
}

func (s *Server) handleImportMessages(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req importMessagesRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if len(req.Items) < 1 || len(req.Items) > maxImportMessagesBatch {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "items must contain between 1 and 100 entries."))
		return
	}

	maxCreatedAt := time.Now().UTC().Add(time.Duration(model.TimestampSkewSeconds) * time.Second)
	botCache := make(map[string]string)
	storeItems := make([]store.ImportMessageItem, 0, len(req.Items))

	for _, item := range req.Items {
		if err := model.ValidateClientMsgID(item.ClientMsgID); err != nil {
			WriteError(w, err)
			return
		}
		if err := model.ValidateMessageBody(item.Body); err != nil {
			WriteError(w, err)
			return
		}
		if len(item.Mentions) > model.MaxMentionsPerMsg {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "mentions exceeds maximum of 64 entries."))
			return
		}
		if item.RootID != nil && strings.TrimSpace(*item.RootID) == "" {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "root_id must be null or a valid message ID."))
			return
		}
		rawCreatedAt := strings.TrimSpace(item.CreatedAt)
		if rawCreatedAt == "" {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "created_at is required."))
			return
		}
		parsedCreatedAt, err := time.Parse(time.RFC3339Nano, rawCreatedAt)
		if err != nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "created_at must be a valid RFC 3339 timestamp."))
			return
		}
		if parsedCreatedAt.UTC().After(maxCreatedAt) {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "created_at must not be more than 60 seconds in the future."))
			return
		}

		actingID := p.Member.ID
		if item.AsBotID != nil && strings.TrimSpace(*item.AsBotID) != "" {
			botKey := strings.TrimSpace(*item.AsBotID)
			if cached, ok := botCache[botKey]; ok {
				actingID = cached
			} else {
				resolved, err := s.resolveActingMemberID(r, p, item.AsBotID)
				if err != nil {
					WriteError(w, err)
					return
				}
				botCache[botKey] = resolved
				actingID = resolved
			}
		}

		storeItems = append(storeItems, store.ImportMessageItem{
			SenderMemberID: actingID,
			SenderDeviceID: p.Device.ID,
			ClientMsgID:    item.ClientMsgID,
			RootID:         item.RootID,
			Body:           item.Body,
			Mentions:       item.Mentions,
			CreatedAt:      parsedCreatedAt.UTC().Truncate(time.Millisecond),
		})
	}

	results, err := s.store.ImportMessages(r.Context(), r.PathValue("id"), storeItems)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"results": results})
}

// --- 6.15b PUT /v1/conversations/:id/messages/:messageId/reactions ---

type toggleReactionRequest struct {
	Emoji   string  `json:"emoji"`
	On      bool    `json:"on"`
	AsBotID *string `json:"as_bot_id"`
}

type reactionWire struct {
	Emoji     string   `json:"emoji"`
	Count     int      `json:"count"`
	Mine      bool     `json:"mine"`
	MemberIDs []string `json:"member_ids"`
}

func (s *Server) handleToggleReaction(w http.ResponseWriter, r *http.Request) {
	if s.reactions == nil {
		WriteError(w, model.NewError(model.CodeServiceUnavailable, "Reactions are not configured."))
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	var req toggleReactionRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}
	items, err := s.reactions.Toggle(r.Context(), r.PathValue("id"), r.PathValue("messageId"), actingID, req.Emoji, req.On)
	if err != nil {
		switch {
		case errors.Is(err, reactions.ErrNotFound), errors.Is(err, sql.ErrNoRows):
			WriteError(w, model.NewError(model.CodeNotFound, "Message not found."))
		case errors.Is(err, reactions.ErrForbidden):
			WriteError(w, model.NewError(model.CodeNotConversationMember, "Caller is not an active member of this conversation."))
		case errors.Is(err, reactions.ErrInvalid):
			WriteError(w, model.NewError(model.CodeInvalidArgument, err.Error()))
		default:
			WriteError(w, model.WrapError(model.CodeInternalError, "Could not update reaction.", err))
		}
		return
	}
	out := make([]reactionWire, 0, len(items))
	for _, item := range items {
		out = append(out, reactionWire{
			Emoji:     item.Emoji,
			Count:     item.Count,
			Mine:      item.Mine,
			MemberIDs: append([]string{}, item.MemberIDs...),
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"reactions": out})
}

// --- 6.16 POST /v1/conversations/:id/read ---

type markReadRequest struct {
	LastReadMessageID string  `json:"last_read_message_id"`
	AsBotID           *string `json:"as_bot_id"`
}

func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	var req markReadRequest
	if err := decodeStrictJSON(r.Body, &req); err != nil {
		WriteError(w, err)
		return
	}
	if strings.TrimSpace(req.LastReadMessageID) == "" {
		WriteError(w, model.NewError(model.CodeInvalidArgument, "last_read_message_id is required."))
		return
	}

	actingID, err := s.resolveActingMemberID(r, p, req.AsBotID)
	if err != nil {
		WriteError(w, err)
		return
	}

	cursor, ev, err := s.store.MarkRead(r.Context(), store.MarkReadInput{
		ConversationID:    r.PathValue("id"),
		ActingMemberID:    actingID,
		LastReadMessageID: req.LastReadMessageID,
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	if ev != nil && s.hub != nil {
		s.hub.Publish(r.Context(), *ev)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"read_cursor": cursor})
}

// --- 6.17 GET /v1/events ---

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.PrincipalFromContext(r.Context())
	q := r.URL.Query()

	var afterSeq uint64
	if raw := strings.TrimSpace(q.Get("after_seq")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "after_seq must be an unsigned 64-bit integer."))
			return
		}
		afterSeq = v
	}

	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "limit must be an integer between 1 and 500."))
			return
		}
		limit = n
	}

	vis, err := s.store.GetVisibilityMemberIDs(r.Context(), p.Device.ID)
	if err != nil {
		WriteError(w, err)
		return
	}

	res, err := s.store.ListVisibleEvents(r.Context(), vis, afterSeq, limit)
	if err != nil {
		WriteError(w, err)
		return
	}
	if res.Events == nil {
		res.Events = []model.Event{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"events":     res.Events,
		"next_seq":   res.NextSeq,
		"latest_seq": res.LatestSeq,
		"has_more":   res.HasMore,
	})
}

// --- 7. GET /v1/ws ---

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		WriteError(w, model.NewError(model.CodeServiceUnavailable, "WebSocket hub is not available."))
		return
	}
	s.hub.ServeWS(w, r, WriteError)
}

// --- Shared helpers ---

func (s *Server) resolveActingMemberID(r *http.Request, p auth.Principal, asBotID *string) (string, error) {
	if asBotID == nil || strings.TrimSpace(*asBotID) == "" {
		return p.Member.ID, nil
	}
	bot, err := s.store.ResolveBotActor(r.Context(), strings.TrimSpace(*asBotID), p.Device.ID)
	if err != nil {
		return "", err
	}
	return bot.ID, nil
}

func decodeStrictJSON(body io.Reader, dst any) error {
	if body == nil {
		return model.NewError(model.CodeInvalidArgument, "Request body is required.")
	}
	raw, err := io.ReadAll(io.LimitReader(body, auth.MaxRequestBodyBytes+1))
	if err != nil {
		return model.WrapError(model.CodeInvalidArgument, "Failed to read request body.", err)
	}
	if len(raw) > auth.MaxRequestBodyBytes {
		return model.NewError(model.CodePayloadTooLarge, "Request body exceeds maximum allowed size.")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return model.NewError(model.CodeInvalidArgument, "Request JSON body must not be empty.")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return model.NewError(model.CodeInvalidArgument, "Invalid JSON request body: "+err.Error())
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return model.NewError(model.CodeInvalidArgument, "Request body must contain a single JSON object.")
	}
	return nil
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func WriteError(w http.ResponseWriter, err error) {
	ae, ok := model.AsAppError(err)
	if !ok {
		ae = model.WrapError(model.CodeInternalError, "Internal server error.", err)
	}
	WriteJSON(w, ae.HTTPStatus(), ae.Envelope())
}
