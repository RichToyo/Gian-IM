package webadmin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/push"
)

type Server struct {
	deps     Deps
	now      func() time.Time
	backupMu sync.Mutex
}

func NewServer(deps Deps) *Server {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	if deps.NewID == nil {
		deps.NewID = id.NewULID
	}
	if deps.NewCode == nil {
		deps.NewCode = id.NewEnrollmentCode
	}
	if strings.TrimSpace(deps.Version) == "" {
		deps.Version = "v0.1.0"
	}
	if strings.TrimSpace(deps.Commit) == "" {
		deps.Commit = "dev"
	}
	if deps.StartedAt.IsZero() {
		deps.StartedAt = deps.Now().UTC()
	}
	if len(deps.EncryptionKey) != 32 {
		deps.EncryptionKey = DeriveEncryptionKey("")
	}
	if strings.TrimSpace(deps.BackupDir) == "" {
		deps.BackupDir = DefaultBackupDir
	}
	if deps.BackupRetention <= 0 {
		deps.BackupRetention = DefaultBackupRetention
	}
	if deps.Limits.WSHeartbeatSeconds <= 0 {
		deps.Limits.WSHeartbeatSeconds = 25
	}
	if deps.Limits.EnrollRateLimitMax <= 0 {
		deps.Limits.EnrollRateLimitMax = 10
	}
	if deps.Limits.EnrollRateLimitWindowSeconds <= 0 {
		deps.Limits.EnrollRateLimitWindowSeconds = 900
	}
	if deps.Limits.AdminLoginMaxAttempts <= 0 {
		deps.Limits.AdminLoginMaxAttempts = 5
	}
	if deps.Limits.AdminLoginWindowSeconds <= 0 {
		deps.Limits.AdminLoginWindowSeconds = 900
	}
	return &Server{deps: deps, now: deps.Now}
}

func Register(mux *http.ServeMux, deps Deps) {
	s := NewServer(deps)
	mux.Handle("/v1/web/admin/", s)
}

type apiError struct {
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details,omitempty"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

type httpError struct {
	status int
	code   string
	text   string
}

func (e *httpError) Error() string { return e.text }

func fail(status int, code, text string) error {
	return &httpError{status: status, code: code, text: text}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error) {
	var he *httpError
	if errors.As(err, &he) {
		writeJSON(w, he.status, errorEnvelope{Error: apiError{Code: he.code, Message: he.text}})
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, fail(http.StatusNotFound, "NOT_FOUND", "The requested resource was not found."))
	case errors.Is(err, ErrConflict):
		writeError(w, fail(http.StatusConflict, "CONFLICT", "The requested change conflicts with the current state."))
	case errors.Is(err, ErrValidation):
		writeError(w, fail(http.StatusBadRequest, "VALIDATION_ERROR", "The request contains invalid fields."))
	default:
		writeJSON(w, http.StatusInternalServerError, errorEnvelope{Error: apiError{Code: "INTERNAL_ERROR", Message: "The admin operation could not be completed."}})
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.deps.Authenticate == nil || s.deps.Backend == nil {
		writeError(w, fail(http.StatusServiceUnavailable, "ADMIN_NOT_CONFIGURED", "Company Admin is not configured."))
		return
	}
	identity, err := s.deps.Authenticate(r)
	if err != nil || !identity.Authenticated {
		writeError(w, fail(http.StatusUnauthorized, "INVALID_CREDENTIALS", "Authentication is required."))
		return
	}
	if identity.CompanyID == "" || identity.MemberID == "" || identity.Role != RoleOwner {
		writeError(w, fail(http.StatusForbidden, "FORBIDDEN", "Company Owner access is required."))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if s.deps.CheckWrite == nil {
			writeError(w, fail(http.StatusForbidden, "FORBIDDEN", "Write protection is not configured."))
			return
		}
		if err := s.deps.CheckWrite(r, identity); err != nil {
			writeError(w, fail(http.StatusForbidden, "FORBIDDEN", "Origin or CSRF validation failed."))
			return
		}
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && s.tryServeMemberAvatar(w, r, identity) {
		return
	}
	status, response, err := s.route(r, identity)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status, response)
}

func (s *Server) avatarStore() *avatar.Store {
	if s.deps.Avatars != nil {
		return s.deps.Avatars
	}
	if strings.TrimSpace(s.deps.AttachmentRoot) != "" {
		return avatar.NewStore(filepath.Join(s.deps.AttachmentRoot, "avatars"))
	}
	return nil
}

func (s *Server) tryServeMemberAvatar(w http.ResponseWriter, r *http.Request, identity Identity) bool {
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/web/admin"), "/")
	if !strings.HasPrefix(trimmed, "members/") || !strings.HasSuffix(trimmed, "/avatar") {
		return false
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 3 || parts[0] != "members" || parts[2] != "avatar" {
		return false
	}
	safeID, err := avatar.SanitizeMemberID(parts[1])
	if err != nil {
		writeError(w, fail(http.StatusNotFound, "NOT_FOUND", "Avatar not found."))
		return true
	}
	src, err := s.deps.Backend.GetMemberAvatarSource(r.Context(), identity.CompanyID, safeID)
	if err != nil {
		writeError(w, err)
		return true
	}
	av, ok, err := s.avatarStore().EnsureFromSource(safeID, src.Metadata, src.AvatarURL)
	if err != nil || !ok {
		writeError(w, fail(http.StatusNotFound, "NOT_FOUND", "Avatar not found."))
		return true
	}
	etag := `"` + av.ETag + `"`
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	w.Header().Set("Content-Type", av.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(av.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(av.Data)
	}
	return true
}

func etagMatches(headerValue, etag string) bool {
	if strings.TrimSpace(headerValue) == "" {
		return false
	}
	for _, part := range strings.Split(headerValue, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

func (s *Server) route(r *http.Request, identity Identity) (int, any, error) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/web/admin"), "/")
	parts := []string{}
	if path != "" {
		parts = strings.Split(path, "/")
	}
	method := r.Method

	if len(parts) == 2 && parts[0] == "server" && parts[1] == "status" && method == http.MethodGet {
		return s.handleServerStatus(r)
	}
	if len(parts) == 2 && parts[0] == "server" && parts[1] == "logs" && method == http.MethodGet {
		return s.handleServerLogs(r)
	}
	if len(parts) == 2 && parts[0] == "push" && parts[1] == "apns" {
		switch method {
		case http.MethodGet:
			return s.handleGetAPNs(r, identity)
		case http.MethodPut:
			return s.handleUpdateAPNs(r, identity)
		}
	}
	if len(parts) == 3 && parts[0] == "push" && parts[1] == "apns" && parts[2] == "test" && method == http.MethodPost {
		return s.handleTestAPNs(r, identity)
	}
	if len(parts) == 1 && parts[0] == "storage" && method == http.MethodGet {
		return s.handleGetStorage(r, identity)
	}
	if len(parts) == 2 && parts[0] == "storage" && parts[1] == "cleanup" && method == http.MethodPost {
		return s.handleStorageCleanup(r, identity)
	}
	if len(parts) == 1 && parts[0] == "backups" {
		switch method {
		case http.MethodGet:
			return s.handleListBackups()
		case http.MethodPost:
			return s.handleCreateBackup(r, identity)
		}
	}

	if len(parts) == 1 && parts[0] == "members" && method == http.MethodGet {
		filter, err := memberFilter(r)
		if err != nil {
			return 0, nil, err
		}
		members, next, err := s.deps.Backend.ListMembers(r.Context(), identity.CompanyID, filter)
		for i := range members {
			members[i].Current = members[i].Member.ID == identity.MemberID
		}
		return 200, AdminMembersResponse{Members: nonNilAdminMembers(members), NextCursor: next}, err
	}
	if len(parts) == 3 && parts[0] == "members" && parts[2] == "devices" && method == http.MethodGet {
		if _, err := s.deps.Backend.GetMember(r.Context(), identity.CompanyID, parts[1]); err != nil {
			return 0, nil, err
		}
		devices, err := s.deps.Backend.ListDevices(r.Context(), identity.CompanyID, parts[1])
		return 200, DevicesResponse{Devices: nonNilDevices(devices)}, err
	}
	if len(parts) == 3 && parts[0] == "members" && parts[2] == "sessions" && method == http.MethodGet {
		if s.deps.Sessions == nil {
			return 0, nil, fail(503, "SESSIONS_NOT_CONFIGURED", "Web session administration is not configured.")
		}
		if _, err := s.deps.Backend.GetMember(r.Context(), identity.CompanyID, parts[1]); err != nil {
			return 0, nil, err
		}
		sessions, err := s.deps.Sessions.ListSessions(r.Context(), identity.CompanyID, parts[1], identity.SessionID)
		return 200, WebSessionsResponse{Sessions: nonNilSessions(sessions)}, err
	}
	if len(parts) == 2 && parts[0] == "devices" && method == http.MethodPatch {
		var req RenameDeviceRequest
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		label := strings.TrimSpace(req.Label)
		if label == "" || utf8.RuneCountInString(label) > 80 {
			return 0, nil, fail(400, "VALIDATION_ERROR", "label must contain 1..80 characters.")
		}
		return s.mutate(r, identity, "device.renamed", "device", parts[1], map[string]any{"label": label}, func() (any, error) {
			device, err := s.deps.Backend.RenameDevice(r.Context(), identity.CompanyID, parts[1], label)
			return DeviceResponse{Device: device}, err
		})
	}
	if len(parts) == 3 && parts[0] == "devices" && parts[2] == "revoke" && method == http.MethodPost {
		return s.mutate(r, identity, "device.revoked", "device", parts[1], nil, func() (any, error) {
			if err := s.deps.Backend.RevokeDevice(r.Context(), identity.CompanyID, parts[1]); err != nil {
				return nil, err
			}
			if s.deps.OnDeviceRevoked != nil {
				s.deps.OnDeviceRevoked(r.Context(), parts[1])
			}
			return EmptyResponse{OK: true}, nil
		})
	}
	if len(parts) == 3 && parts[0] == "sessions" && parts[2] == "revoke" && method == http.MethodPost {
		if s.deps.Sessions == nil {
			return 0, nil, fail(503, "SESSIONS_NOT_CONFIGURED", "Web session administration is not configured.")
		}
		return s.mutate(r, identity, "web_session.revoked", "web_session", parts[1], nil, func() (any, error) {
			return EmptyResponse{OK: true}, s.deps.Sessions.RevokeSession(r.Context(), identity.CompanyID, parts[1])
		})
	}
	if len(parts) == 2 && parts[0] == "sessions" && parts[1] == "revoke-all" && method == http.MethodPost {
		var req TOTPConfirmation
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		if s.deps.Sessions == nil {
			return 0, nil, fail(503, "SESSIONS_NOT_CONFIGURED", "Web session administration is not configured.")
		}
		return s.mutate(r, identity, "web_sessions.revoked_all", "company", identity.CompanyID, nil, func() (any, error) {
			if err := s.verifyTOTP(r.Context(), identity, req.TOTPCode); err != nil {
				return nil, err
			}
			return EmptyResponse{OK: true}, s.deps.Sessions.RevokeAllSessions(r.Context(), identity.CompanyID)
		})
	}
	if len(parts) == 3 && parts[0] == "members" && parts[2] == "offboard" && method == http.MethodPost {
		var req OffboardRequest
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		return s.mutate(r, identity, "member.offboarded", "member", parts[1], nil, func() (any, error) {
			member, err := s.deps.Backend.GetMember(r.Context(), identity.CompanyID, parts[1])
			if err != nil {
				return nil, err
			}
			if req.ConfirmHandle != member.Handle {
				return nil, fail(400, "VALIDATION_ERROR", "confirm_handle must exactly match the member handle.")
			}
			if err := s.verifyTOTP(r.Context(), identity, req.TOTPCode); err != nil {
				return nil, err
			}
			if err := s.deps.Backend.OffboardMember(r.Context(), identity.CompanyID, identity.MemberID, parts[1]); err != nil {
				return nil, err
			}
			if s.deps.Sessions != nil && member.Kind != "bot" {
				if err := s.deps.Sessions.RevokeMemberSessions(r.Context(), identity.CompanyID, parts[1]); err != nil {
					return nil, err
				}
			}
			return EmptyResponse{OK: true}, nil
		})
	}

	if len(parts) == 1 && parts[0] == "invites" {
		switch method {
		case http.MethodGet:
			filter, err := inviteFilter(r)
			if err != nil {
				return 0, nil, err
			}
			invites, next, err := s.deps.Backend.ListInvites(r.Context(), identity.CompanyID, filter)
			return 200, InvitesResponse{Invites: nonNilInvites(invites), NextCursor: next}, err
		case http.MethodPost:
			var req CreateInviteRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			return s.createInvite(r, identity, req)
		}
	}
	if len(parts) == 3 && parts[0] == "invites" && parts[2] == "revoke" && method == http.MethodPost {
		return s.mutate(r, identity, "invite.revoked", "invite", parts[1], nil, func() (any, error) {
			return EmptyResponse{OK: true}, s.deps.Backend.RevokeInvite(r.Context(), identity.CompanyID, parts[1])
		})
	}

	if len(parts) == 1 && parts[0] == "conversations" && method == http.MethodGet {
		kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
		if kind == "" {
			kind = "all"
		}
		if kind != "all" && kind != "channel" && kind != "dm" {
			return 0, nil, fail(400, "VALIDATION_ERROR", "kind must be all, channel, or dm.")
		}
		limit, err := queryLimit(r, 50)
		if err != nil {
			return 0, nil, err
		}
		convs, next, err := s.deps.Backend.ListConversations(r.Context(), identity.CompanyID, kind, r.URL.Query().Get("cursor"), limit)
		return 200, AdminConversationsResponse{Conversations: nonNilChannels(convs), NextCursor: next}, err
	}

	if len(parts) == 1 && parts[0] == "channels" {
		switch method {
		case http.MethodGet:
			limit, err := queryLimit(r, 50)
			if err != nil {
				return 0, nil, err
			}
			channels, next, err := s.deps.Backend.ListChannels(r.Context(), identity.CompanyID, r.URL.Query().Get("cursor"), limit)
			return 200, AdminChannelsResponse{Channels: nonNilChannels(channels), NextCursor: next}, err
		case http.MethodPost:
			var req CreateConversationRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			return s.mutateStatus(r, identity, 201, "channel.created", "channel", "", map[string]any{"name": req.Name, "discoverable": req.Discoverable}, func() (any, error) {
				channel, err := s.deps.Backend.CreateChannel(r.Context(), identity.CompanyID, identity.MemberID, req)
				return ConversationResponse{Conversation: channel, Members: nonNilMembers(channel.Members)}, err
			})
		}
	}
	if len(parts) >= 2 && parts[0] == "channels" {
		channelID := parts[1]
		if len(parts) == 2 && method == http.MethodPatch {
			var req UpdateConversationRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			return s.mutate(r, identity, "channel.updated", "channel", channelID, conversationChanges(req), func() (any, error) {
				channel, err := s.deps.Backend.UpdateChannel(r.Context(), identity.CompanyID, channelID, req)
				return ConversationResponse{Conversation: channel, Members: nonNilMembers(channel.Members)}, err
			})
		}
		if len(parts) == 2 && method == http.MethodDelete {
			var req DeleteChannelRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			return s.mutate(r, identity, "channel.deleted", "channel", channelID, nil, func() (any, error) {
				channel, err := s.deps.Backend.GetChannel(r.Context(), identity.CompanyID, channelID)
				if err != nil {
					return nil, err
				}
				if channel.Name != nil && *channel.Name != "" {
					if req.ConfirmName != *channel.Name {
						return nil, fail(400, "VALIDATION_ERROR", "confirm_name must exactly match the channel name.")
					}
				} else if req.ConfirmName != channel.ID {
					return nil, fail(400, "VALIDATION_ERROR", "confirm_name must exactly match the conversation ID.")
				}
				if err := s.verifyTOTP(r.Context(), identity, req.TOTPCode); err != nil {
					return nil, err
				}
				return EmptyResponse{OK: true}, s.deps.Backend.DeleteChannel(r.Context(), identity.CompanyID, channelID)
			})
		}
		if len(parts) == 3 && parts[2] == "archive" && method == http.MethodPost {
			return s.mutate(r, identity, "channel.archive_toggled", "channel", channelID, nil, func() (any, error) {
				channel, err := s.deps.Backend.GetChannel(r.Context(), identity.CompanyID, channelID)
				if err != nil {
					return nil, err
				}
				channel, err = s.deps.Backend.SetChannelArchived(r.Context(), identity.CompanyID, channelID, channel.ArchivedAt == nil)
				return ArchiveChannelResponse{Conversation: channel}, err
			})
		}
		if len(parts) == 3 && parts[2] == "members" && method == http.MethodPost {
			var req MembersRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			if len(req.MemberIDs) == 0 || len(req.MemberIDs) > 100 {
				return 0, nil, fail(400, "VALIDATION_ERROR", "member_ids must contain 1..100 IDs.")
			}
			return s.mutate(r, identity, "channel.members_added", "channel", channelID, map[string]any{"member_ids": req.MemberIDs}, func() (any, error) {
				channel, added, err := s.deps.Backend.AddChannelMembers(r.Context(), identity.CompanyID, channelID, identity.MemberID, req.MemberIDs)
				return AddMembersResponse{Conversation: channel, AddedMemberIDs: nonNilStrings(added)}, err
			})
		}
		if len(parts) == 4 && parts[2] == "members" && method == http.MethodDelete {
			return s.mutate(r, identity, "channel.member_removed", "channel", channelID, map[string]any{"member_id": parts[3]}, func() (any, error) {
				channel, err := s.deps.Backend.RemoveChannelMember(r.Context(), identity.CompanyID, channelID, parts[3])
				return RemoveMemberResponse{Conversation: channel, RemovedMemberID: parts[3]}, err
			})
		}
	}

	if len(parts) == 1 && parts[0] == "bots" && method == http.MethodGet {
		bots, err := s.deps.Backend.ListBots(r.Context(), identity.CompanyID)
		return 200, BotsResponse{Bots: nonNilBots(bots)}, err
	}
	if len(parts) == 3 && parts[0] == "bots" && parts[2] == "external-channels" && method == http.MethodPatch {
		var req ExternalChannelsRequest
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		return s.mutate(r, identity, "bot.external_channels_updated", "bot", parts[1], map[string]any{"allowed": req.Allowed, "pending": true}, func() (any, error) {
			bot, err := s.deps.Backend.SetBotExternalChannels(r.Context(), identity.CompanyID, parts[1], identity.MemberID, req.Allowed)
			return BotResponse{Bot: bot}, err
		})
	}
	if len(parts) == 3 && parts[0] == "bots" && parts[2] == "dm-visibility" && method == http.MethodPatch {
		var req DMVisibilityRequest
		if err := decodeJSON(r, &req); err != nil {
			return 0, nil, err
		}
		visibility := strings.ToLower(strings.TrimSpace(req.DMVisibility))
		if visibility != "private" && visibility != "public" {
			return 0, nil, fail(400, "VALIDATION_ERROR", "dm_visibility must be private or public.")
		}
		return s.mutate(r, identity, "bot.dm_visibility_updated", "bot", parts[1], map[string]any{"dm_visibility": visibility}, func() (any, error) {
			bot, err := s.deps.Backend.SetBotDMVisibility(r.Context(), identity.CompanyID, parts[1], visibility)
			return BotResponse{Bot: bot}, err
		})
	}

	if len(parts) == 1 && parts[0] == "audit" && method == http.MethodGet {
		filter, err := auditFilter(r, s.now())
		if err != nil {
			return 0, nil, err
		}
		events, next, err := s.deps.Backend.ListAudit(r.Context(), identity.CompanyID, filter)
		if err != nil {
			return 0, nil, err
		}
		start := time.Date(s.now().Year(), s.now().Month(), s.now().Day(), 0, 0, 0, 0, time.UTC)
		failed, err := s.deps.Backend.CountAudit(r.Context(), identity.CompanyID, "auth.login", "failure", start, start.Add(24*time.Hour))
		return 200, AuditResponse{Events: redactEvents(nonNilAudit(events)), NextCursor: next, Summary: AuditSummary{FailedLoginsToday: failed}}, err
	}

	if len(parts) == 1 && parts[0] == "settings" {
		switch method {
		case http.MethodGet:
			settings, err := s.deps.Backend.GetSettings(r.Context(), identity.CompanyID)
			return 200, SettingsResponse{Settings: settings}, err
		case http.MethodPatch:
			var req UpdateSettingsRequest
			if err := decodeJSON(r, &req); err != nil {
				return 0, nil, err
			}
			if err := validateSettings(req); err != nil {
				return 0, nil, err
			}
			return s.mutate(r, identity, "settings.updated", "company", identity.CompanyID, settingsChanges(req), func() (any, error) {
				settings, err := s.deps.Backend.UpdateSettings(r.Context(), identity.CompanyID, req)
				return SettingsResponse{Settings: settings}, err
			})
		}
	}
	if len(parts) == 2 && parts[0] == "settings" && parts[1] == "logo" {
		switch method {
		case http.MethodPost:
			return s.uploadLogo(r, identity)
		case http.MethodDelete:
			if s.deps.Logos == nil {
				return 0, nil, fail(503, "LOGOS_NOT_CONFIGURED", "Logo storage is not configured.")
			}
			return s.mutate(r, identity, "settings.logo_deleted", "company", identity.CompanyID, nil, func() (any, error) {
				if err := s.deps.Logos.Delete(r.Context(), identity.CompanyID); err != nil {
					return nil, err
				}
				empty := ""
				settings, err := s.deps.Backend.UpdateSettings(r.Context(), identity.CompanyID, UpdateSettingsRequest{Name: nil, LogoURL: &empty})
				return SettingsResponse{Settings: settings}, err
			})
		}
	}
	return 0, nil, fail(http.StatusNotFound, "NOT_FOUND", "The requested admin endpoint was not found.")
}

func normalizeInvitePurpose(purpose string) (string, bool) {
	switch strings.TrimSpace(purpose) {
	case PurposeWebRegister:
		return PurposeWebRegister, true
	case PurposeDesktopEnroll, "desktop_enroll":
		return PurposeDesktopEnroll, true
	default:
		return "", false
	}
}

func (s *Server) createInvite(r *http.Request, identity Identity, req CreateInviteRequest) (int, any, error) {
	purpose, ok := normalizeInvitePurpose(req.Purpose)
	if !ok {
		return 0, nil, fail(400, "VALIDATION_ERROR", "purpose must be web_register or desktop_enrollment.")
	}
	req.Purpose = purpose
	if req.TTLSeconds < 60 || req.TTLSeconds > 7*24*60*60 {
		return 0, nil, fail(400, "VALIDATION_ERROR", "ttl_seconds must be between 60 and 604800.")
	}
	if req.MaxUses == 0 {
		req.MaxUses = 1
	}
	if req.MaxUses < 1 || req.MaxUses > 1000 {
		return 0, nil, fail(400, "VALIDATION_ERROR", "max_uses must be between 1 and 1000.")
	}
	if req.TargetName != nil {
		name := strings.TrimSpace(*req.TargetName)
		if name == "" {
			req.TargetName = nil
		} else if utf8.RuneCountInString(name) > 128 {
			return 0, nil, fail(400, "VALIDATION_ERROR", "target_name must be at most 128 characters.")
		} else {
			req.TargetName = &name
		}
	}
	if req.TargetMemberID != nil {
		memberID := strings.TrimSpace(*req.TargetMemberID)
		if memberID == "" {
			req.TargetMemberID = nil
		} else {
			req.TargetMemberID = &memberID
		}
	}
	if req.Purpose == PurposeDesktopEnroll && req.TargetMemberID == nil {
		ownerID := identity.MemberID
		req.TargetMemberID = &ownerID
	}
	if req.Purpose == PurposeDesktopEnroll && req.TargetMemberID != nil {
		member, err := s.deps.Backend.GetMember(r.Context(), identity.CompanyID, *req.TargetMemberID)
		if err != nil {
			return 0, nil, err
		}
		if member.Kind != "human" || member.Status != "active" {
			return 0, nil, fail(400, "VALIDATION_ERROR", "desktop enrollment target must be an active human member.")
		}
	}
	if req.TargetHandle != nil {
		handle := strings.TrimSpace(strings.ToLower(*req.TargetHandle))
		if handle == "" {
			req.TargetHandle = nil
		} else if len(handle) > 64 {
			return 0, nil, fail(400, "VALIDATION_ERROR", "target_handle is invalid.")
		} else {
			req.TargetHandle = &handle
		}
	}
	code, err := s.deps.NewCode()
	if err != nil {
		return 0, nil, err
	}
	normalized := strings.ToUpper(strings.TrimSpace(code))
	sum := sha256.Sum256([]byte(normalized))
	suffix := normalized
	if len(suffix) > 4 {
		suffix = suffix[len(suffix)-4:]
	}
	now := s.now().UTC()
	invite := Invite{
		ID: s.deps.NewID(), Purpose: req.Purpose, TargetName: req.TargetName,
		TargetHandle: req.TargetHandle, TargetMemberID: req.TargetMemberID,
		CodeSuffix: suffix, IssuedBy: identity.MemberID, CreatedAt: formatTime(now),
		ExpiresAt: formatTime(now.Add(time.Duration(req.TTLSeconds) * time.Second)),
		Status:    "active", MaxUses: req.MaxUses,
	}
	changes := map[string]any{"purpose": req.Purpose, "expires_at": invite.ExpiresAt, "max_uses": req.MaxUses}
	return s.mutateStatus(r, identity, 201, "invite.created", "invite", invite.ID, changes, func() (any, error) {
		if err := s.deps.Backend.CreateInvite(r.Context(), identity.CompanyID, invite, hex.EncodeToString(sum[:])); err != nil {
			return nil, err
		}
		return CreateInviteResponse{Invite: invite, Code: code}, nil
	})
}

func (s *Server) ConsumeInvite(ctx context.Context, companyID, plaintext, purpose string) (Invite, error) {
	canonical, ok := normalizeInvitePurpose(purpose)
	if !ok {
		return Invite{}, fail(400, "INVITE_INVALID", "The invite purpose is invalid.")
	}
	normalized := strings.ToUpper(strings.TrimSpace(plaintext))
	sum := sha256.Sum256([]byte(normalized))
	return s.deps.Backend.ConsumeInvite(ctx, companyID, hex.EncodeToString(sum[:]), canonical, s.now().UTC())
}

func (s *Server) verifyTOTP(ctx context.Context, identity Identity, code string) error {
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return fail(400, "VALIDATION_ERROR", "totp_code must contain exactly six digits.")
	}
	if s.deps.VerifyTOTP == nil {
		return fail(503, "TOTP_NOT_CONFIGURED", "TOTP verification is not configured.")
	}
	if err := s.deps.VerifyTOTP(ctx, identity, code); err != nil {
		return fail(403, "FORBIDDEN", "TOTP re-verification failed.")
	}
	return nil
}

func (s *Server) mutate(r *http.Request, identity Identity, action, targetType, targetID string, changes map[string]any, fn func() (any, error)) (int, any, error) {
	return s.mutateStatus(r, identity, 200, action, targetType, targetID, changes, fn)
}

func (s *Server) mutateStatus(r *http.Request, identity Identity, successStatus int, action, targetType, targetID string, changes map[string]any, fn func() (any, error)) (int, any, error) {
	response, err := fn()
	result := "success"
	if err != nil {
		result = "failure"
	}
	if targetID == "" && response != nil {
		switch v := response.(type) {
		case ConversationResponse:
			targetID = v.Conversation.ID
		case CreateInviteResponse:
			targetID = v.Invite.ID
		case BackupResponse:
			targetID = v.Backup.ID
		}
	}
	auditErr := s.deps.Backend.AppendAudit(r.Context(), AuditEntry{
		ID: s.deps.NewID(), CompanyID: identity.CompanyID, ActorID: identity.MemberID,
		Action: action, TargetType: targetType, TargetID: targetID, Result: result,
		IP: clientIP(r), UserAgent: r.UserAgent(), Changes: SanitizeChanges(changes), CreatedAt: s.now().UTC(),
	})
	if err != nil {
		return 0, nil, err
	}
	if auditErr != nil {
		return 0, nil, auditErr
	}
	return successStatus, response, nil
}

func decodeOptionalJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil {
		return fail(400, "VALIDATION_ERROR", "The JSON request body could not be read.")
	}
	if len(raw) > 1<<20 {
		return fail(400, "VALIDATION_ERROR", "The JSON request body is too large.")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fail(400, "VALIDATION_ERROR", "The JSON request body is invalid.")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fail(400, "VALIDATION_ERROR", "The request must contain exactly one JSON object.")
	}
	return nil
}

func (s *Server) handleServerStatus(r *http.Request) (int, any, error) {
	now := s.now().UTC()
	uptime := int64(now.Sub(s.deps.StartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	var wsStats WSConnections
	if s.deps.WSStats != nil {
		wsStats = s.deps.WSStats()
	}
	dbStatus := s.deps.Backend.DBStatus(r.Context())
	overall := "ok"
	if dbStatus.Status != "ok" {
		overall = "degraded"
	}
	return 200, ServerStatusResponse{
		Status:        overall,
		Version:       s.deps.Version,
		Commit:        s.deps.Commit,
		UptimeSeconds: uptime,
		StartedAt:     formatTime(s.deps.StartedAt),
		WSConnections: wsStats,
		DB:            dbStatus,
		Limits:        s.deps.Limits,
	}, nil
}

func (s *Server) handleServerLogs(r *http.Request) (int, any, error) {
	level := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level")))
	if level != "" && level != "warn" && level != "error" {
		return 0, nil, fail(400, "VALIDATION_ERROR", "level must be warn or error.")
	}
	limit := DefaultLogQueryLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return 0, nil, fail(400, "VALIDATION_ERROR", "limit must be an integer.")
		}
		if parsed < 1 {
			parsed = 1
		}
		if parsed > MaxLogQueryLimit {
			parsed = MaxLogQueryLimit
		}
		limit = parsed
	}
	entries := []ServerLogEntry{}
	if s.deps.LogBuffer != nil {
		entries = s.deps.LogBuffer.Entries(level, limit)
	}
	return 200, ServerLogsResponse{Entries: entries}, nil
}

func formatAPNsResponse(cfg APNsStoredConfig, stats APNsStats24h) APNsConfigResponse {
	env := cfg.Environment
	if env == "" {
		env = APNsEnvSandbox
	}
	var updatedAt *string
	if cfg.UpdatedAt != nil {
		formatted := formatTime(*cfg.UpdatedAt)
		updatedAt = &formatted
	}
	return APNsConfigResponse{
		Configured:  cfg.Configured,
		TeamID:      cfg.TeamID,
		KeyID:       cfg.KeyID,
		Topic:       cfg.Topic,
		Environment: env,
		HasP8Key:    len(cfg.P8KeyEnc) > 0,
		UpdatedAt:   updatedAt,
		Stats24h:    stats,
	}
}

func (s *Server) handleGetAPNs(r *http.Request, identity Identity) (int, any, error) {
	cfg, stats, err := s.deps.Backend.GetAPNsConfig(r.Context(), identity.CompanyID)
	if err != nil {
		return 0, nil, err
	}
	return 200, formatAPNsResponse(cfg, stats), nil
}

func (s *Server) handleUpdateAPNs(r *http.Request, identity Identity) (int, any, error) {
	var req UpdateAPNsRequest
	if err := decodeJSON(r, &req); err != nil {
		return 0, nil, err
	}
	teamID, keyID, topic, env, err := validateAPNsRequest(req)
	if err != nil {
		return 0, nil, err
	}
	hasNewKey := req.P8Key != nil && strings.TrimSpace(*req.P8Key) != ""
	changes := map[string]any{
		"team_id":        teamID,
		"key_id":         keyID,
		"topic":          topic,
		"environment":    env,
		"p8_key_updated": hasNewKey,
	}
	return s.mutate(r, identity, "push.apns_updated", "apns", identity.CompanyID, changes, func() (any, error) {
		if err := s.verifyTOTP(r.Context(), identity, req.TOTPCode); err != nil {
			return nil, err
		}
		var encrypted []byte
		if hasNewKey {
			pemBytes := []byte(strings.TrimSpace(*req.P8Key))
			if _, parseErr := ParseAPNsPrivateKey(pemBytes); parseErr != nil {
				return nil, fail(400, "VALIDATION_ERROR", parseErr.Error())
			}
			enc, encErr := encryptAPNsKey(s.deps.EncryptionKey, identity.CompanyID, pemBytes)
			if encErr != nil {
				return nil, encErr
			}
			encrypted = enc
		} else {
			existing, _, getErr := s.deps.Backend.GetAPNsConfig(r.Context(), identity.CompanyID)
			if getErr != nil {
				return nil, getErr
			}
			if len(existing.P8KeyEnc) == 0 {
				return nil, fail(400, "VALIDATION_ERROR", "p8_key is required when configuring APNs for the first time.")
			}
		}
		stored, stats, err := s.deps.Backend.UpsertAPNsConfig(r.Context(), identity.CompanyID, APNsStoredConfig{
			Configured:  true,
			TeamID:      teamID,
			KeyID:       keyID,
			Topic:       topic,
			Environment: env,
			P8KeyEnc:    encrypted,
		})
		if err != nil {
			return nil, err
		}
		return formatAPNsResponse(stored, stats), nil
	})
}

func (s *Server) handleTestAPNs(r *http.Request, identity Identity) (int, any, error) {
	var req TestAPNsRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		return 0, nil, err
	}
	var deviceID string
	if req.DeviceID != nil {
		deviceID = strings.TrimSpace(*req.DeviceID)
	}
	changes := map[string]any{}
	if deviceID != "" {
		changes["device_id"] = deviceID
	}
	return s.mutate(r, identity, "push.apns_tested", "apns", identity.CompanyID, changes, func() (any, error) {
		cfg, _, err := s.deps.Backend.GetAPNsConfig(r.Context(), identity.CompanyID)
		if err != nil {
			return nil, err
		}
		if !cfg.Configured || len(cfg.P8KeyEnc) == 0 {
			return TestAPNsResponse{
				OK:     false,
				Detail: "APNs is not configured or missing .p8 signing key.",
			}, nil
		}
		plaintext, err := decryptAPNsKey(s.deps.EncryptionKey, identity.CompanyID, cfg.P8KeyEnc)
		if err != nil {
			return TestAPNsResponse{
				OK:     false,
				Detail: "Stored APNs .p8 signing key could not be decrypted.",
			}, nil
		}
		privKey, err := ParseAPNsPrivateKey(plaintext)
		if err != nil {
			return TestAPNsResponse{
				OK:     false,
				Detail: "Stored APNs .p8 key is invalid: " + err.Error(),
			}, nil
		}
		jwtToken, err := SignAPNsJWT(privKey, cfg.TeamID, cfg.KeyID, s.now())
		if err != nil {
			return TestAPNsResponse{
				OK:     false,
				Detail: "Failed to sign APNs JWT token: " + err.Error(),
			}, nil
		}

		var target *model.DevicePushToken
		if s.deps.LookupPushTokens != nil {
			tokens, lookupErr := s.deps.LookupPushTokens(r.Context(), identity.CompanyID, deviceID)
			if lookupErr == nil && len(tokens) > 0 {
				chosen := tokens[0]
				for _, t := range tokens {
					if strings.EqualFold(t.Environment, cfg.Environment) {
						chosen = t
						break
					}
				}
				target = &chosen
			}
		}
		if target == nil && s.deps.LookupPushToken != nil {
			token, lookupErr := s.deps.LookupPushToken(r.Context(), identity.CompanyID, deviceID)
			if lookupErr == nil && strings.TrimSpace(token) != "" {
				target = &model.DevicePushToken{
					DeviceID:    deviceID,
					Token:       strings.TrimSpace(token),
					Environment: cfg.Environment,
					BundleID:    cfg.Topic,
				}
			}
		}
		if target == nil {
			return TestAPNsResponse{
				OK:     true,
				Detail: "APNs credentials and P-256 signing verified; no iOS push tokens registered yet",
			}, nil
		}

		sender := s.deps.APNsSender
		if sender == nil {
			sender = push.NewSender(push.SenderOptions{
				HTTPClient:    s.deps.APNsHTTPClient,
				EncryptionKey: s.deps.EncryptionKey,
				Now:           s.now,
			})
		}
		env := strings.ToLower(strings.TrimSpace(target.Environment))
		if env != push.EnvSandbox && env != push.EnvProduction {
			env = cfg.Environment
		}
		topic := strings.TrimSpace(cfg.Topic)
		if topic == "" {
			topic = strings.TrimSpace(target.BundleID)
		}
		testPayload := push.APNsPayload{
			APS: push.APNsAPS{
				Alert: push.APNsAlert{
					Title: "Gian-IM",
					Body:  "APNs test notification",
				},
				Sound:          "default",
				MutableContent: 1,
			},
			Gian: push.GianPushData{
				SenderID: identity.MemberID,
			},
		}
		res := sender.SendWithJWT(r.Context(), jwtToken, target.Token, env, topic, testPayload)
		if res.InvalidToken && s.deps.PrunePushToken != nil {
			_ = s.deps.PrunePushToken(r.Context(), target.Token)
		}
		status := "failed"
		if res.OK {
			status = "sent"
		}
		var devPtr *string
		if target.DeviceID != "" {
			idCopy := target.DeviceID
			devPtr = &idCopy
		} else if deviceID != "" {
			devPtr = &deviceID
		}
		_ = s.deps.Backend.RecordAPNsDelivery(r.Context(), identity.CompanyID, devPtr, status, res.Detail, s.now())
		return TestAPNsResponse{OK: res.OK, Detail: res.Detail}, nil
	})
}

func (s *Server) handleGetStorage(r *http.Request, identity Identity) (int, any, error) {
	refs, err := s.deps.Backend.AttachmentReferences(r.Context(), identity.CompanyID)
	if err != nil {
		return 0, nil, err
	}
	root, files, err := scanAttachmentRoot(r.Context(), s.deps.AttachmentRoot, refs)
	if err != nil {
		return 0, nil, err
	}
	if root == "" {
		root = s.deps.AttachmentRoot
	}
	return 200, buildStorageResponse(root, files), nil
}

func (s *Server) handleStorageCleanup(r *http.Request, identity Identity) (int, any, error) {
	var req StorageCleanupRequest
	if err := decodeJSON(r, &req); err != nil {
		return 0, nil, err
	}
	if len(req.Categories) == 0 {
		return 0, nil, fail(400, "VALIDATION_ERROR", "At least one reclaimable category must be specified.")
	}
	requested := map[string]bool{}
	normalized := make([]string, 0, len(req.Categories))
	for _, raw := range req.Categories {
		cat := strings.TrimSpace(raw)
		switch cat {
		case StorageCategoryOrphanFiles, StorageCategoryArchivedOrDeleted:
			if !requested[cat] {
				requested[cat] = true
				normalized = append(normalized, cat)
			}
		case StorageCategoryActive:
			return 0, nil, fail(400, "VALIDATION_ERROR", "active_attachments is not reclaimable.")
		default:
			return 0, nil, fail(400, "VALIDATION_ERROR", "Unknown storage category.")
		}
	}
	return s.mutate(r, identity, "storage.cleanup", "storage", identity.CompanyID, map[string]any{"categories": normalized}, func() (any, error) {
		refs, err := s.deps.Backend.AttachmentReferences(r.Context(), identity.CompanyID)
		if err != nil {
			return nil, err
		}
		reclaimed, deleted, cleanedRefIDs, err := cleanupAttachmentFiles(r.Context(), s.deps.AttachmentRoot, refs, requested)
		if err != nil {
			return nil, err
		}
		if len(cleanedRefIDs) > 0 {
			if err := s.deps.Backend.DeleteAttachmentReferences(r.Context(), identity.CompanyID, cleanedRefIDs); err != nil {
				return nil, err
			}
		}
		return StorageCleanupResponse{ReclaimedBytes: reclaimed, DeletedFiles: deleted}, nil
	})
}

func (s *Server) handleListBackups() (int, any, error) {
	backups, err := listBackupsInDir(s.deps.BackupDir)
	if err != nil {
		return 0, nil, err
	}
	return 200, BackupsResponse{
		Schedule:      DefaultBackupSchedule,
		RetentionDays: s.deps.BackupRetention,
		BackupDir:     s.deps.BackupDir,
		Backups:       backups,
	}, nil
}

func (s *Server) handleCreateBackup(r *http.Request, identity Identity) (int, any, error) {
	var ignored map[string]any
	if err := decodeOptionalJSON(r, &ignored); err != nil {
		return 0, nil, err
	}
	return s.mutateStatus(r, identity, 201, "backup.created", "backup", "", map[string]any{"trigger": "manual"}, func() (any, error) {
		s.backupMu.Lock()
		defer s.backupMu.Unlock()
		item, err := createBackupFile(r.Context(), s.deps.BackupDir, s.deps.BackupRetention, s.now(), s.deps.Backend.DumpDatabase)
		if err != nil {
			return nil, err
		}
		return BackupResponse{Backup: item}, nil
	})
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fail(400, "VALIDATION_ERROR", "The JSON request body is invalid.")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fail(400, "VALIDATION_ERROR", "The request must contain exactly one JSON object.")
	}
	return nil
}

func (s *Server) uploadLogo(r *http.Request, identity Identity) (int, any, error) {
	if s.deps.Logos == nil {
		return 0, nil, fail(503, "LOGOS_NOT_CONFIGURED", "Logo storage is not configured.")
	}
	if err := r.ParseMultipartForm(1<<20 + 64<<10); err != nil {
		return 0, nil, fail(400, "VALIDATION_ERROR", "A multipart logo upload is required.")
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("logo")
	if err != nil {
		return 0, nil, fail(400, "VALIDATION_ERROR", "The logo file is required.")
	}
	defer file.Close()
	if header.Size <= 0 || header.Size > 1<<20 {
		return 0, nil, fail(400, "VALIDATION_ERROR", "The logo must be between 1 byte and 1 MiB.")
	}
	data, err := io.ReadAll(io.LimitReader(file, 1<<20+1))
	if err != nil || len(data) == 0 || len(data) > 1<<20 {
		return 0, nil, fail(400, "VALIDATION_ERROR", "The logo must be between 1 byte and 1 MiB.")
	}
	contentType, err := validateImage(data)
	if err != nil {
		return 0, nil, err
	}
	return s.mutate(r, identity, "settings.logo_updated", "company", identity.CompanyID, map[string]any{"content_type": contentType, "size_bytes": len(data)}, func() (any, error) {
		url, err := s.deps.Logos.Save(r.Context(), identity.CompanyID, contentType, data)
		if err != nil {
			return nil, err
		}
		settings, err := s.deps.Backend.UpdateSettings(r.Context(), identity.CompanyID, UpdateSettingsRequest{LogoURL: &url})
		return SettingsResponse{Settings: settings}, err
	})
}

func validateImage(data []byte) (string, error) {
	contentType := http.DetectContentType(data)
	if contentType == "image/png" || contentType == "image/jpeg" {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 {
			return "", fail(400, "VALIDATION_ERROR", "The logo image is invalid or too large.")
		}
		return contentType, nil
	}
	if len(data) >= 16 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp", nil
	}
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(strings.ToLower(trimmed), "<svg") || strings.HasPrefix(strings.ToLower(trimmed), "<?xml") {
		if err := validateSVG(trimmed); err != nil {
			return "", err
		}
		return "image/svg+xml", nil
	}
	return "", fail(400, "VALIDATION_ERROR", "Logo must be a valid PNG, JPEG, WebP, or sanitized SVG image.")
}

func validateSVG(data string) error {
	decoder := xml.NewDecoder(strings.NewReader(data))
	rootSeen := false
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(400, "VALIDATION_ERROR", "The SVG logo is invalid.")
		}
		switch v := token.(type) {
		case xml.Directive:
			return fail(400, "VALIDATION_ERROR", "SVG directives are not allowed.")
		case xml.StartElement:
			name := strings.ToLower(v.Name.Local)
			if !rootSeen {
				if name != "svg" {
					return fail(400, "VALIDATION_ERROR", "The SVG root element is invalid.")
				}
				rootSeen = true
			}
			switch name {
			case "script", "foreignobject", "iframe", "object", "embed", "animate", "animatetransform", "set", "use", "style":
				return fail(400, "VALIDATION_ERROR", "The SVG contains disallowed active content.")
			}
			for _, attr := range v.Attr {
				attrName := strings.ToLower(attr.Name.Local)
				value := strings.ToLower(strings.TrimSpace(attr.Value))
				if strings.HasPrefix(attrName, "on") || ((attrName == "href" || attrName == "src") && !strings.HasPrefix(value, "#")) || strings.Contains(value, "url(") {
					return fail(400, "VALIDATION_ERROR", "The SVG contains disallowed links or event handlers.")
				}
			}
		}
	}
	if !rootSeen {
		return fail(400, "VALIDATION_ERROR", "The SVG root element is missing.")
	}
	return nil
}

func validateSettings(req UpdateSettingsRequest) error {
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || utf8.RuneCountInString(name) > 64 {
			return fail(400, "VALIDATION_ERROR", "Company name must contain 1..64 characters.")
		}
	}
	if req.MaxAttachmentBytes != nil && (*req.MaxAttachmentBytes < 1 || *req.MaxAttachmentBytes > 100*1024*1024) {
		return fail(400, "VALIDATION_ERROR", "max_attachment_bytes must be between 1 and 104857600.")
	}
	if req.Name == nil && req.LogoURL == nil && req.AllowRegistration == nil && req.AllowNewDevices == nil && req.MaxAttachmentBytes == nil {
		return fail(400, "VALIDATION_ERROR", "At least one setting must be supplied.")
	}
	return nil
}

func memberFilter(r *http.Request) (ListMembersFilter, error) {
	limit, err := queryLimit(r, 50)
	if err != nil {
		return ListMembersFilter{}, err
	}
	filter := ListMembersFilter{Query: strings.TrimSpace(r.URL.Query().Get("q")), Role: r.URL.Query().Get("role"), Status: r.URL.Query().Get("status"), Cursor: r.URL.Query().Get("cursor"), Limit: limit}
	if filter.Role != "" && !strings.EqualFold(filter.Role, RoleOwner) && !strings.EqualFold(filter.Role, RoleMember) && !strings.EqualFold(filter.Role, "bot") {
		return filter, fail(400, "VALIDATION_ERROR", "role is invalid.")
	}
	if filter.Status != "" && filter.Status != "active" && filter.Status != "offboarded" {
		return filter, fail(400, "VALIDATION_ERROR", "status is invalid.")
	}
	return filter, nil
}

func inviteFilter(r *http.Request) (ListInvitesFilter, error) {
	limit, err := queryLimit(r, 50)
	if err != nil {
		return ListInvitesFilter{}, err
	}
	status := r.URL.Query().Get("status")
	if status == "" || status == "unused" {
		status = "active"
	}
	switch status {
	case "all", "active", "used", "expired", "revoked":
	default:
		return ListInvitesFilter{}, fail(400, "VALIDATION_ERROR", "status is invalid.")
	}
	return ListInvitesFilter{Status: status, Cursor: r.URL.Query().Get("cursor"), Limit: limit}, nil
}

func auditFilter(r *http.Request, now time.Time) (ListAuditFilter, error) {
	limit, err := queryLimit(r, 50)
	if err != nil {
		return ListAuditFilter{}, err
	}
	filter := ListAuditFilter{Actor: r.URL.Query().Get("actor"), Action: r.URL.Query().Get("action"), Result: r.URL.Query().Get("result"), Cursor: r.URL.Query().Get("cursor"), Limit: limit}
	if filter.Result != "" && filter.Result != "success" && filter.Result != "failure" {
		return filter, fail(400, "VALIDATION_ERROR", "result is invalid.")
	}
	if value := r.URL.Query().Get("from"); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return filter, fail(400, "VALIDATION_ERROR", "from must be an RFC 3339 timestamp.")
		}
		filter.From = &parsed
	}
	if value := r.URL.Query().Get("to"); value != "" {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return filter, fail(400, "VALIDATION_ERROR", "to must be an RFC 3339 timestamp.")
		}
		filter.To = &parsed
	}
	if filter.From != nil && filter.To != nil && filter.From.After(*filter.To) {
		return filter, fail(400, "VALIDATION_ERROR", "from must not be after to.")
	}
	_ = now
	return filter, nil
}

func queryLimit(r *http.Request, fallback int) (int, error) {
	value := r.URL.Query().Get("limit")
	if value == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > 100 {
		return 0, fail(400, "VALIDATION_ERROR", "limit must be between 1 and 100.")
	}
	return limit, nil
}

func conversationChanges(req UpdateConversationRequest) map[string]any {
	changes := map[string]any{}
	if req.Name != nil {
		changes["name"] = *req.Name
	}
	if req.Topic != nil {
		changes["topic"] = *req.Topic
	}
	if req.Discoverable != nil {
		changes["discoverable"] = *req.Discoverable
	}
	if req.IsTest != nil {
		changes["is_test"] = *req.IsTest
	}
	return changes
}

func settingsChanges(req UpdateSettingsRequest) map[string]any {
	changes := map[string]any{}
	if req.Name != nil {
		changes["name"] = *req.Name
	}
	if req.AllowRegistration != nil {
		changes["allow_registration"] = *req.AllowRegistration
	}
	if req.AllowNewDevices != nil {
		changes["allow_new_devices"] = *req.AllowNewDevices
	}
	if req.MaxAttachmentBytes != nil {
		changes["max_attachment_bytes"] = *req.MaxAttachmentBytes
	}
	if req.LogoURL != nil {
		changes["logo_url"] = "[redacted]"
	}
	return changes
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func nonNilMembers(v []Member) []Member {
	if v == nil {
		return []Member{}
	}
	return v
}
func nonNilAdminMembers(v []AdminMember) []AdminMember {
	if v == nil {
		return []AdminMember{}
	}
	return v
}
func nonNilDevices(v []Device) []Device {
	if v == nil {
		return []Device{}
	}
	return v
}
func nonNilSessions(v []WebSession) []WebSession {
	if v == nil {
		return []WebSession{}
	}
	return v
}
func nonNilInvites(v []Invite) []Invite {
	if v == nil {
		return []Invite{}
	}
	return v
}
func nonNilChannels(v []ConversationSummary) []ConversationSummary {
	if v == nil {
		return []ConversationSummary{}
	}
	return v
}
func nonNilBots(v []Bot) []Bot {
	if v == nil {
		return []Bot{}
	}
	return v
}
func nonNilAudit(v []AuditEvent) []AuditEvent {
	if v == nil {
		return []AuditEvent{}
	}
	return v
}
func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
