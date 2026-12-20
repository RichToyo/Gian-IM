package webapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/asks"
	"github.com/RichToyo/Gian-IM/server/internal/attachments"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/reactions"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

type messagingServer struct {
	deps        Deps
	attachments *attachments.Service
	reactions   *reactions.Service
	mu          sync.RWMutex
	messageExt  map[string]messageExtension
	threadReads map[string]model.ReadCursor
}

type messageExtension struct {
	Kind     string
	AlsoSend bool
	EditedAt *model.Timestamp
	Message  *model.Message
	Ask      *Ask
}

func registerMessaging(mux *http.ServeMux, deps Deps) {
	s := &messagingServer{deps: deps, messageExt: map[string]messageExtension{}, threadReads: map[string]model.ReadCursor{}}
	if deps.DB != nil && deps.AttachmentRoot != "" {
		s.attachments, _ = attachments.NewService(attachments.NewMySQLRepository(deps.DB), attachments.Options{RootDir: deps.AttachmentRoot, MaxBytes: deps.MaxAttachmentBytes})
	}
	if deps.Reactions != nil {
		s.reactions = deps.Reactions
	} else if deps.DB != nil {
		s.reactions = NewReactionService(deps.DB, s.publishValue)
	}
	wrap := func(h http.HandlerFunc) http.Handler {
		if deps.WebAuthMiddleware != nil {
			return deps.WebAuthMiddleware(h)
		}
		return h
	}
	mux.Handle("GET /v1/web/members", wrap(s.listMembers))
	mux.Handle("PATCH /v1/web/members/me", wrap(s.updateProfile))
	mux.Handle("GET /v1/web/conversations", wrap(s.listConversations))
	mux.Handle("POST /v1/web/conversations", wrap(s.createConversation))
	mux.Handle("POST /v1/web/conversations/dm", wrap(s.createDM))
	mux.Handle("GET /v1/web/channels/discoverable", wrap(s.discoverable))
	mux.Handle("GET /v1/web/conversations/{id}", wrap(s.getConversation))
	mux.Handle("PATCH /v1/web/conversations/{id}", wrap(s.updateConversation))
	mux.Handle("POST /v1/web/conversations/{id}/join", wrap(s.joinConversation))
	mux.Handle("POST /v1/web/conversations/{id}/members", wrap(s.addMembers))
	mux.Handle("DELETE /v1/web/conversations/{id}/members/{memberId}", wrap(s.removeMember))
	mux.Handle("GET /v1/web/conversations/{id}/messages", wrap(s.listMessages))
	mux.Handle("POST /v1/web/conversations/{id}/messages", wrap(s.sendMessage))
	mux.Handle("POST /v1/web/conversations/{id}/read", wrap(s.markRead))
	mux.Handle("POST /v1/web/conversations/{id}/threads/{rootId}/read", wrap(s.markThreadRead))
	mux.Handle("POST /v1/web/conversations/{id}/attachments", wrap(s.uploadAttachment))
	mux.Handle("GET /v1/web/conversations/{id}/attachments/{attachmentId}", wrap(s.downloadAttachment))
	mux.Handle("PUT /v1/web/conversations/{id}/messages/{messageId}/reactions", wrap(s.toggleReaction))
	mux.Handle("GET /v1/web/conversations/{id}/messages/{messageId}/reactions", wrap(s.listReactions))
}

func (s *messagingServer) memberID(ctx context.Context) (string, bool) {
	if s.deps.MemberIDFromContext == nil {
		return "", false
	}
	return s.deps.MemberIDFromContext(ctx)
}

func (s *messagingServer) requireMember(w http.ResponseWriter, r *http.Request) (string, bool) {
	memberID, ok := s.memberID(r.Context())
	if !ok || memberID == "" {
		writeWebError(w, http.StatusUnauthorized, ErrorSessionExpired, "An active Web session is required.")
	}
	return memberID, ok && memberID != ""
}

func (s *messagingServer) companyID(ctx context.Context) string {
	if s.deps.CompanyIDFromContext == nil {
		return ""
	}
	companyID, _ := s.deps.CompanyIDFromContext(ctx)
	return strings.TrimSpace(companyID)
}

func (s *messagingServer) listMembers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireMember(w, r); !ok {
		return
	}
	q := r.URL.Query()
	var filter store.ListMembersFilter
	if kindStr := q.Get("kind"); kindStr != "" {
		k := model.MemberKind(kindStr)
		if k != model.MemberKindHuman && k != model.MemberKindBot {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "kind must be 'human' or 'bot'.")
			return
		}
		filter.Kind = &k
	}
	if statusStr := q.Get("status"); statusStr != "" {
		st := model.MemberStatus(statusStr)
		if st != model.MemberStatusActive && st != model.MemberStatusOffboarded {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "status must be 'active' or 'offboarded'.")
			return
		}
		filter.Status = &st
	}

	var (
		members []model.Member
		roles   map[string]*string
		err     error
	)
	if companyID := s.companyID(r.Context()); s.deps.DB != nil && companyID != "" {
		members, roles, err = s.listMembersSQL(r.Context(), companyID, filter)
	} else {
		members, err = s.deps.Store.ListMembers(r.Context(), filter)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	switch strings.ToLower(strings.TrimSpace(q.Get("include_avatars"))) {
	case "1", "true", "yes":
	default:
		members = model.StripMembersInlineAvatars(members, model.DefaultMaxInlineDataURLBytes)
	}
	writeWebJSON(w, http.StatusOK, MembersResponse{Members: s.enrichWebMembers(r.Context(), members, roles)})
}

type optionalNullableWebString struct {
	Set   bool
	Value *string
}

func (o *optionalNullableWebString) UnmarshalJSON(data []byte) error {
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

type updateWebProfileRequest struct {
	Handle      optionalNullableWebString `json:"handle"`
	DisplayName optionalNullableWebString `json:"display_name"`
	AvatarURL   optionalNullableWebString `json:"avatar_url"`
	Metadata    json.RawMessage           `json:"metadata"`
	Look        json.RawMessage           `json:"look"`
}

func (s *messagingServer) updateProfile(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req updateWebProfileRequest
	if !decodeWebJSONLimit(w, r, &req, auth.MaxRequestBodyBytes) {
		return
	}
	hasMetadata := len(bytes.TrimSpace(req.Metadata)) > 0
	hasLook := len(bytes.TrimSpace(req.Look)) > 0
	if !req.Handle.Set && !req.DisplayName.Set && !req.AvatarURL.Set && !hasMetadata && !hasLook {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "At least one of handle, display_name, avatar_url, metadata, or look must be provided.")
		return
	}

	var current *model.Member
	all, err := s.deps.Store.ListMembers(r.Context(), store.ListMembersFilter{})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	for i := range all {
		if all[i].ID == memberID {
			copyMember := all[i]
			current = &copyMember
			break
		}
	}
	if current == nil {
		writeWebError(w, http.StatusNotFound, ErrorNotFound, "Member not found.")
		return
	}

	var handle *string
	if req.Handle.Set {
		if req.Handle.Value == nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "handle cannot be null.")
			return
		}
		trimmed := strings.TrimSpace(*req.Handle.Value)
		if err := model.ValidateHandle(trimmed); err != nil {
			s.writeStoreError(w, err)
			return
		}
		handle = &trimmed
	}

	displayName := current.DisplayName
	if req.DisplayName.Set {
		if req.DisplayName.Value == nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "display_name cannot be null.")
			return
		}
		if err := model.ValidateDisplayName(*req.DisplayName.Value); err != nil {
			s.writeStoreError(w, err)
			return
		}
		displayName = strings.TrimSpace(*req.DisplayName.Value)
	}

	avatarURL := current.AvatarURL
	if req.AvatarURL.Set {
		if req.AvatarURL.Value != nil && len(*req.AvatarURL.Value) > 512 {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "avatar_url must be at most 512 characters.")
			return
		}
		avatarURL = req.AvatarURL.Value
	}

	var metaPatch json.RawMessage
	if hasMetadata {
		trimmed := bytes.TrimSpace(req.Metadata)
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "metadata must be a JSON object.")
			return
		}
		metaPatch = trimmed
	}

	var lookPatch json.RawMessage
	if hasLook {
		trimmed := bytes.TrimSpace(req.Look)
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "look must be a JSON object.")
			return
		}
		lookPatch = trimmed
	}

	updated, event, err := s.deps.Store.UpdateMemberProfile(r.Context(), store.UpdateMemberProfileInput{
		MemberID:    memberID,
		Handle:      handle,
		DisplayName: displayName,
		AvatarURL:   avatarURL,
		Metadata:    metaPatch,
		Look:        lookPatch,
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if s.deps.Avatars != nil && updated != nil {
		_, _, _ = s.deps.Avatars.SyncFromMetadata(updated.ID, updated.Metadata)
	}
	if s.deps.DB != nil && (req.DisplayName.Set || req.Handle.Set) {
		_, _ = s.deps.DB.ExecContext(r.Context(), "UPDATE web_identities SET display_name = ?, handle = ? WHERE member_id = ?", updated.DisplayName, updated.Handle, memberID)
	}
	s.publish(r.Context(), event)

	var role *string
	if companyID := s.companyID(r.Context()); s.deps.DB != nil && companyID != "" {
		var rVal sql.NullString
		if err := s.deps.DB.QueryRowContext(r.Context(), `SELECT COALESCE(
			(SELECT LOWER(role) FROM company_member_roles WHERE company_id = ? AND member_id = ? LIMIT 1),
			(SELECT role FROM web_identities WHERE company_id = ? AND member_id = ? LIMIT 1)
		)`, companyID, memberID, companyID, memberID).Scan(&rVal); err == nil && rVal.Valid {
			v := rVal.String
			role = &v
		}
	}
	writeWebJSON(w, http.StatusOK, MemberResponse{Member: s.enrichWebMember(r.Context(), *updated, role)})
}

func (s *messagingServer) listMembersSQL(ctx context.Context, companyID string, filter store.ListMembersFilter) ([]model.Member, map[string]*string, error) {
	where := []string{`(
		r.member_id IS NOT NULL
		OR wi.member_id IS NOT NULL
		OR (m.kind = 'bot' AND (
			EXISTS (SELECT 1 FROM company_member_roles ro WHERE ro.member_id = m.owner_member_id AND ro.company_id = ?)
			OR EXISTS (SELECT 1 FROM web_identities wio WHERE wio.member_id = m.owner_member_id AND wio.company_id = ?)
		))
	)`}
	args := []any{companyID, companyID, companyID, companyID}
	if filter.Kind != nil {
		where = append(where, "m.kind = ?")
		args = append(args, string(*filter.Kind))
	}
	if filter.Status != nil {
		where = append(where, "m.status = ?")
		args = append(args, string(*filter.Status))
	}
	q := `SELECT m.id, m.kind, m.handle, m.display_name, m.avatar_url, m.status,
		m.owner_member_id, m.host_device_id, m.host_label, m.metadata,
		m.created_at, m.updated_at, m.offboarded_at,
		COALESCE(LOWER(r.role), wi.role) AS role
		FROM members m
		LEFT JOIN company_member_roles r ON r.member_id = m.id AND r.company_id = ?
		LEFT JOIN web_identities wi ON wi.member_id = m.id AND wi.company_id = ?
		WHERE ` + strings.Join(where, " AND ")
	rows, err := s.deps.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	members := []model.Member{}
	roles := map[string]*string{}
	for rows.Next() {
		var m model.Member
		var avatar, owner, host, label, role sql.NullString
		var metadata []byte
		var createdAt, updatedAt time.Time
		var offboardedAt sql.NullTime
		if err := rows.Scan(&m.ID, &m.Kind, &m.Handle, &m.DisplayName, &avatar, &m.Status,
			&owner, &host, &label, &metadata, &createdAt, &updatedAt, &offboardedAt, &role); err != nil {
			return nil, nil, err
		}
		if avatar.Valid {
			v := avatar.String
			m.AvatarURL = &v
		}
		if owner.Valid {
			v := owner.String
			m.OwnerMemberID = &v
		}
		if host.Valid {
			v := host.String
			m.HostDeviceID = &v
		}
		if label.Valid {
			v := label.String
			m.HostLabel = &v
		}
		if trimmed := bytes.TrimSpace(metadata); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			m.Metadata = append(json.RawMessage(nil), trimmed...)
		}
		m.CreatedAt = model.NewTimestamp(createdAt)
		m.UpdatedAt = model.NewTimestamp(updatedAt)
		if offboardedAt.Valid {
			m.OffboardedAt = model.TimestampPtr(&offboardedAt.Time)
		}
		if role.Valid {
			v := role.String
			roles[m.ID] = &v
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// Sort in Go to avoid MySQL filesort ERROR 1038 when JSON metadata exceeds sort_buffer_size.
	sort.Slice(members, func(i, j int) bool {
		if !members[i].CreatedAt.Time.Equal(members[j].CreatedAt.Time) {
			return members[i].CreatedAt.Time.Before(members[j].CreatedAt.Time)
		}
		return members[i].ID < members[j].ID
	})
	return members, roles, nil
}

func (s *messagingServer) listConversations(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	items, err := s.deps.Store.ListConversations(r.Context(), []string{memberID}, memberID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]ConversationSummary, 0, len(items))
	for _, item := range items {
		summary, err := s.conversationSummary(r.Context(), item, memberID)
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation summary.")
			return
		}
		out = append(out, summary)
	}
	writeWebJSON(w, http.StatusOK, ConversationsResponse{Conversations: out})
}

func (s *messagingServer) createConversation(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req CreateConversationRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	name, err := model.ValidateChannelName(req.Name)
	if err != nil || model.ValidateTopic(req.Topic) != nil {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Invalid channel name or topic.")
		return
	}
	conversation, event, err := s.deps.Store.CreateChannel(r.Context(), store.CreateChannelInput{ActingMemberID: memberID, Name: name, Topic: req.Topic, MemberIDs: req.MemberIDs, Discoverable: req.Discoverable})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publish(r.Context(), event)
	summary, err := s.summaryForConversation(r.Context(), *conversation, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	writeWebJSON(w, http.StatusCreated, ConversationResponse{Conversation: summary})
}

func (s *messagingServer) createDM(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req CreateDMRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	conversation, created, event, err := s.deps.Store.GetOrCreateDM(r.Context(), memberID, req.PeerMemberID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publish(r.Context(), event)
	summary, err := s.summaryForConversation(r.Context(), *conversation, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeWebJSON(w, status, ConversationResponse{Conversation: summary, Created: &created})
}

func (s *messagingServer) discoverable(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	channels, err := s.deps.Store.ListDiscoverableChannels(r.Context(), memberID, r.URL.Query().Get("q"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]ConversationSummary, 0, len(channels))
	for _, channel := range channels {
		summary, err := s.summaryForConversation(r.Context(), channel.Conversation, memberID)
		if err != nil {
			writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load channels.")
			return
		}
		out = append(out, summary)
	}
	writeWebJSON(w, http.StatusOK, ConversationsResponse{Conversations: out})
}

func (s *messagingServer) getConversation(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	result, err := s.deps.Store.GetConversation(r.Context(), r.PathValue("id"), []string{memberID})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	summary, err := s.conversationSummary(r.Context(), model.ConversationSummary{Conversation: result.Conversation, ReadCursor: findMemberCursor(result.ReadCursors, memberID)}, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	members, cursors, err := s.webMembersAndCursors(r.Context(), result)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation members.")
		return
	}
	writeWebJSON(w, http.StatusOK, ConversationResponse{Conversation: summary, Members: members, ReadCursors: cursors})
}

func (s *messagingServer) updateConversation(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req UpdateConversationRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	if req.Name != nil {
		if _, err := model.ValidateChannelName(*req.Name); err != nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "Invalid channel name.")
			return
		}
	}
	if model.ValidateTopic(req.Topic) != nil {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Invalid channel topic.")
		return
	}
	in := store.UpdateConversationInput{ConversationID: r.PathValue("id"), ActingMemberID: memberID, HasName: req.Name != nil, HasTopic: req.Topic != nil, Topic: req.Topic}
	if req.Name != nil {
		in.Name = strings.TrimSpace(*req.Name)
	}
	conversation, event, err := s.deps.Store.UpdateConversation(r.Context(), in)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if req.Discoverable != nil {
		if s.deps.DB == nil {
			writeWebError(w, http.StatusBadRequest, ErrorValidation, "Discoverability updates require SQL persistence.")
			return
		}
		if _, err := s.deps.DB.ExecContext(r.Context(), "UPDATE conversations SET discoverable = ? WHERE id = ?", *req.Discoverable, conversation.ID); err != nil {
			writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not update discoverability.")
			return
		}
		conversation.Discoverable = *req.Discoverable
	}
	s.publish(r.Context(), event)
	summary, err := s.summaryForConversation(r.Context(), *conversation, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	writeWebJSON(w, http.StatusOK, ConversationResponse{Conversation: summary})
}

func (s *messagingServer) joinConversation(w http.ResponseWriter, r *http.Request) {
	s.addMemberIDs(w, r, []string{""})
}

func (s *messagingServer) addMembers(w http.ResponseWriter, r *http.Request) {
	var req MembersRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	s.addMemberIDs(w, r, req.MemberIDs)
}

func (s *messagingServer) addMemberIDs(w http.ResponseWriter, r *http.Request, ids []string) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if len(ids) == 1 && ids[0] == "" {
		ids[0] = memberID
	}
	conversation, added, event, err := s.deps.Store.AddConversationMembers(r.Context(), store.AddMembersInput{ConversationID: r.PathValue("id"), ActingMemberID: memberID, MemberIDs: ids})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publish(r.Context(), event)
	summary, err := s.summaryForConversation(r.Context(), *conversation, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	writeWebJSON(w, http.StatusOK, AddMembersResponse{Conversation: summary, AddedMemberIDs: added})
}

func (s *messagingServer) removeMember(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	targetID := r.PathValue("memberId")
	conversation, event, err := s.deps.Store.RemoveConversationMember(r.Context(), store.RemoveMemberInput{ConversationID: r.PathValue("id"), ActingMemberID: memberID, TargetMemberID: targetID})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publish(r.Context(), event)
	summary, err := s.summaryForConversation(r.Context(), *conversation, memberID)
	if err != nil {
		writeWebError(w, http.StatusInternalServerError, ErrorConflict, "Could not load conversation.")
		return
	}
	writeWebJSON(w, http.StatusOK, RemoveMemberResponse{Conversation: summary, RemovedMemberID: targetID})
}

func (s *messagingServer) listMessages(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	limit, valid := webMessageLimit(r)
	if !valid {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "limit must be between 1 and 100.")
		return
	}
	in := store.ListMessagesInput{ConversationID: r.PathValue("id"), VisibilityMemberIDs: []string{memberID}, Limit: limit}
	if rootID := r.URL.Query().Get("root_id"); rootID != "" {
		in.RootID = &rootID
	}
	before, after := r.URL.Query().Get("before_id"), r.URL.Query().Get("after_id")
	if before != "" && after != "" {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "before_id and after_id are mutually exclusive.")
		return
	}
	if before != "" {
		in.BeforeID = &before
	}
	if after != "" {
		in.AfterID = &after
	}
	var messages []model.Message
	var hasMore bool
	var err error
	if s.deps.DB != nil && in.RootID == nil {
		messages, hasMore, err = s.listMainMessagesSQL(r.Context(), in)
	} else if in.RootID == nil {
		messages, hasMore, err = s.listMainMessagesMemory(r.Context(), in)
	} else {
		messages, hasMore, err = s.deps.Store.ListMessages(r.Context(), in)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := s.webMessages(r.Context(), messages, memberID)
	writeWebJSON(w, http.StatusOK, MessagesResponse{Messages: out, HasMore: hasMore})
}

func (s *messagingServer) sendMessage(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req SendMessageRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	if err := model.ValidateClientMsgID(req.ClientMsgID); err != nil || len(req.Body) > model.MaxMessageBodyBytes || len(req.Mentions) > model.MaxMentionsPerMsg || len(req.AttachmentIDs) > 10 || (req.AlsoSend && req.RootID == nil) {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Invalid message fields.")
		return
	}
	if strings.TrimSpace(req.Body) == "" && len(req.AttachmentIDs) == 0 {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "A message requires text or at least one attachment.")
		return
	}
	if len(req.AttachmentIDs) > 0 && s.attachments == nil {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Attachments are not configured.")
		return
	}
	conversationID := r.PathValue("id")
	var message *model.Message
	var created bool
	var event *model.Event
	var err error
	if s.deps.DB != nil {
		message, created, event, err = s.sendMessageSQL(r.Context(), conversationID, memberID, req)
	} else {
		message, created, event, err = s.deps.Store.SendMessage(r.Context(), store.SendMessageInput{ConversationID: conversationID, SenderMemberID: memberID, ClientMsgID: req.ClientMsgID, RootID: req.RootID, Body: req.Body, Mentions: req.Mentions})
		if err == nil && created {
			s.mu.Lock()
			messageCopy := *message
			s.messageExt[message.ID] = messageExtension{Kind: "text", AlsoSend: req.AlsoSend, Message: &messageCopy}
			s.mu.Unlock()
		}
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if created && len(req.AttachmentIDs) > 0 {
		if _, err := s.attachments.Bind(r.Context(), conversationID, memberID, message.ID, model.DedupStrings(req.AttachmentIDs)); err != nil {
			s.writeAttachmentError(w, err)
			return
		}
	}
	s.publish(r.Context(), event)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeWebJSON(w, status, MessageResponse{Message: s.webMessage(r.Context(), *message, memberID)})
}

func (s *messagingServer) markRead(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req MarkReadRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	cursor, event, err := s.deps.Store.MarkRead(r.Context(), store.MarkReadInput{ConversationID: r.PathValue("id"), ActingMemberID: memberID, LastReadMessageID: req.LastReadMessageID})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	s.publish(r.Context(), event)
	writeWebJSON(w, http.StatusOK, ReadCursorResponse{ReadCursor: webReadCursor(*cursor)})
}

func (s *messagingServer) markThreadRead(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	var req MarkReadRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	conversationID, rootID := r.PathValue("id"), r.PathValue("rootId")
	var cursor model.ReadCursor
	var err error
	if s.deps.DB != nil {
		cursor, err = s.markThreadReadSQL(r.Context(), conversationID, rootID, memberID, req.LastReadMessageID)
	} else {
		cursor, err = s.markThreadReadMemory(r.Context(), conversationID, rootID, memberID, req.LastReadMessageID)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeWebJSON(w, http.StatusOK, ReadCursorResponse{ReadCursor: webReadCursor(cursor)})
}

func (s *messagingServer) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.attachments == nil {
		writeWebError(w, http.StatusNotImplemented, ErrorForbidden, "Attachments are not configured.")
		return
	}
	maxBytes := int64(attachments.DefaultMaxBytes)
	if s.deps.MaxAttachmentBytes != nil && s.deps.MaxAttachmentBytes(r.Context()) > 0 {
		maxBytes = s.deps.MaxAttachmentBytes(r.Context())
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20)+1)
	file, header, err := r.FormFile("file")
	if err != nil {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "A multipart file field is required.")
		return
	}
	defer file.Close()
	if header.Size > maxBytes {
		writeWebError(w, http.StatusRequestEntityTooLarge, ErrorValidation, "Attachment exceeds the configured size limit.")
		return
	}
	record, err := s.attachments.Upload(r.Context(), attachments.UploadInput{ConversationID: r.PathValue("id"), UploaderID: memberID, Name: header.Filename, Content: file})
	if err != nil {
		s.writeAttachmentError(w, err)
		return
	}
	writeWebJSON(w, http.StatusCreated, AttachmentResponse{Attachment: webAttachment(record)})
}

func (s *messagingServer) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.attachments == nil {
		writeWebError(w, http.StatusNotFound, ErrorNotFound, "Attachment not found.")
		return
	}
	record, file, err := s.attachments.Open(r.Context(), r.PathValue("id"), r.PathValue("attachmentId"), memberID)
	if err != nil {
		s.writeAttachmentError(w, err)
		return
	}
	defer file.Close()
	disposition := "attachment"
	if attachments.InlineImage(record.MIME) {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", record.MIME)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", webContentDisposition(disposition, record.Name))
	http.ServeContent(w, r, "", record.CreatedAt, file)
}

func (s *messagingServer) toggleReaction(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.reactions == nil {
		writeWebError(w, http.StatusForbidden, ErrorForbidden, "Reactions are not configured.")
		return
	}
	var req ReactionRequest
	if !decodeWebJSON(w, r, &req) {
		return
	}
	items, err := s.reactions.Toggle(r.Context(), r.PathValue("id"), r.PathValue("messageId"), memberID, req.Emoji, req.On)
	if err != nil {
		writeWebError(w, reactions.StatusFor(err), webErrorCode(reactions.StatusFor(err)), "Could not update reaction.")
		return
	}
	writeWebJSON(w, http.StatusOK, ReactionsResponse{Reactions: webReactions(items)})
}

func (s *messagingServer) listReactions(w http.ResponseWriter, r *http.Request) {
	memberID, ok := s.requireMember(w, r)
	if !ok {
		return
	}
	if s.reactions == nil {
		writeWebError(w, http.StatusForbidden, ErrorForbidden, "Reactions are not configured.")
		return
	}
	items, err := s.reactions.List(r.Context(), r.PathValue("id"), r.PathValue("messageId"), memberID)
	if err != nil {
		writeWebError(w, reactions.StatusFor(err), webErrorCode(reactions.StatusFor(err)), "Could not load reactions.")
		return
	}
	writeWebJSON(w, http.StatusOK, ReactionsResponse{Reactions: webReactions(items)})
}

func (s *messagingServer) conversationSummary(ctx context.Context, item model.ConversationSummary, memberID string) (ConversationSummary, error) {
	summary := webConversation(item.Conversation)
	if result, err := s.deps.Store.GetConversation(ctx, item.Conversation.ID, []string{memberID}); err == nil {
		members, _, err := s.webMembersAndCursors(ctx, result)
		if err != nil {
			return ConversationSummary{}, err
		}
		summary.Members = members
	}
	if summary.Kind == string(model.ConversationKindDM) && !summary.IsSecurity {
		for i := range summary.Members {
			if summary.Members[i].ID != memberID {
				peer := summary.Members[i]
				summary.Peer = &peer
				break
			}
		}
	}
	if item.LastMessage != nil {
		message := s.webMessage(ctx, *item.LastMessage, memberID)
		summary.LastMessage = &message
	}
	if item.ReadCursor != nil {
		cursor := webReadCursor(*item.ReadCursor)
		summary.ReadCursor = &cursor
	}
	unread, mentions, threadUnread, err := s.unreadCounts(ctx, item.Conversation.ID, memberID, item.ReadCursor)
	if err != nil {
		return ConversationSummary{}, err
	}
	summary.UnreadCount, summary.MentionCount, summary.ThreadUnreadCount = unread, mentions, threadUnread
	return summary, nil
}

func (s *messagingServer) summaryForConversation(ctx context.Context, conversation model.Conversation, memberID string) (ConversationSummary, error) {
	return s.conversationSummary(ctx, model.ConversationSummary{Conversation: conversation}, memberID)
}

func (s *messagingServer) unreadCounts(ctx context.Context, conversationID, memberID string, cursor *model.ReadCursor) (int, int, int, error) {
	if _, err := s.deps.Store.GetConversation(ctx, conversationID, []string{memberID}); err != nil {
		if appErr, ok := model.AsAppError(err); ok && appErr.Code == model.CodeNotConversationMember {
			return 0, 0, 0, nil
		}
		return 0, 0, 0, err
	}
	if s.deps.DB != nil {
		return s.unreadCountsSQL(ctx, conversationID, memberID)
	}
	messages, _, err := s.listMainMessagesMemory(ctx, store.ListMessagesInput{ConversationID: conversationID, VisibilityMemberIDs: []string{memberID}, Limit: int(^uint(0) >> 1)})
	if err != nil {
		return 0, 0, 0, err
	}
	var anchor *model.Message
	if cursor != nil && cursor.LastReadMessageID != nil {
		for i := range messages {
			if messages[i].ID == *cursor.LastReadMessageID {
				anchor = &messages[i]
				break
			}
		}
	}
	unread, mentions := 0, 0
	for _, message := range messages {
		if message.SenderMemberID == memberID || !messageAfter(message, anchor) {
			continue
		}
		unread++
		for _, mentioned := range message.Mentions {
			if mentioned == memberID {
				mentions++
				break
			}
		}
	}
	return unread, mentions, 0, nil
}

func (s *messagingServer) webMessages(ctx context.Context, messages []model.Message, memberID string) []Message {
	out := make([]Message, 0, len(messages))
	for _, message := range messages {
		out = append(out, s.webMessage(ctx, message, memberID))
	}
	return out
}

func (s *messagingServer) webMessage(ctx context.Context, message model.Message, memberID string) Message {
	ext := messageExtension{Kind: "text"}
	if s.deps.DB != nil {
		var editedAt sql.NullTime
		if err := s.deps.DB.QueryRowContext(ctx, "SELECT kind, also_send, edited_at FROM messages WHERE id = ?", message.ID).Scan(&ext.Kind, &ext.AlsoSend, &editedAt); err == nil && editedAt.Valid {
			ext.EditedAt = model.TimestampPtr(&editedAt.Time)
		}
	} else {
		s.mu.RLock()
		if saved, ok := s.messageExt[message.ID]; ok {
			ext = saved
		}
		s.mu.RUnlock()
	}
	out := Message{ID: message.ID, ConversationID: message.ConversationID, SenderMemberID: message.SenderMemberID, ClientMsgID: message.ClientMsgID, Kind: ext.Kind, Body: message.Body, RootID: message.RootID, Mentions: append([]string{}, message.Mentions...), ReplyCount: int(message.ReplyCount), LastReplyAt: webTimePtr(message.LastReplyAt), AlsoSend: ext.AlsoSend, CreatedAt: webTime(message.CreatedAt), EditedAt: webTimePtr(ext.EditedAt), Reactions: []Reaction{}, Attachments: []Attachment{}}
	if s.reactions != nil {
		if items, err := s.reactions.List(ctx, message.ConversationID, message.ID, memberID); err == nil {
			out.Reactions = webReactions(items)
		}
	}
	if s.attachments != nil {
		if items, err := s.attachments.ListForMessage(ctx, message.ID); err == nil {
			for _, item := range items {
				out.Attachments = append(out.Attachments, webAttachment(item))
			}
		}
	}
	if ext.Kind == "ask" {
		if s.deps.DB != nil {
			if record, err := asks.NewMySQLStore(s.deps.DB).GetByMessageID(ctx, message.ID); err == nil {
				wired := wireAsk(record)
				out.Ask = &wired
			}
		} else if ext.Ask != nil {
			copied := *ext.Ask
			out.Ask = &copied
		}
	}
	return out
}

func (s *messagingServer) webMembersAndCursors(ctx context.Context, result *store.GetConversationResult) ([]Member, []ReadCursor, error) {
	cursors := make([]ReadCursor, 0, len(result.ReadCursors))
	for _, cursor := range result.ReadCursors {
		cursors = append(cursors, webReadCursor(cursor))
	}
	if len(result.Members) == 0 {
		return []Member{}, cursors, nil
	}
	ids := make([]string, 0, len(result.Members))
	for _, membership := range result.Members {
		ids = append(ids, membership.MemberID)
	}
	var (
		all []model.Member
		err error
	)
	if s.deps.DB != nil {
		all, err = s.loadMembersByIDSQL(ctx, ids)
	} else {
		all, err = s.deps.Store.ListMembers(ctx, store.ListMembersFilter{})
	}
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]model.Member, len(all))
	for _, member := range all {
		byID[member.ID] = member
	}
	rawMembers := make([]model.Member, 0, len(result.Members))
	for _, membership := range result.Members {
		if member, ok := byID[membership.MemberID]; ok {
			rawMembers = append(rawMembers, member)
		}
	}
	members := s.enrichWebMembers(ctx, rawMembers, nil)
	return members, cursors, nil
}

func (s *messagingServer) loadMembersByIDSQL(ctx context.Context, ids []string) ([]model.Member, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, memberID := range ids {
		placeholders[i] = "?"
		args[i] = memberID
	}
	q := `SELECT id, kind, handle, display_name, avatar_url, status,
		owner_member_id, host_device_id, host_label, metadata,
		created_at, updated_at, offboarded_at
		FROM members WHERE id IN (` + strings.Join(placeholders, ", ") + `)`
	rows, err := s.deps.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]model.Member, 0, len(ids))
	for rows.Next() {
		var m model.Member
		var avatar, owner, host, label sql.NullString
		var metadata []byte
		var createdAt, updatedAt time.Time
		var offboardedAt sql.NullTime
		if err := rows.Scan(&m.ID, &m.Kind, &m.Handle, &m.DisplayName, &avatar, &m.Status,
			&owner, &host, &label, &metadata, &createdAt, &updatedAt, &offboardedAt); err != nil {
			return nil, err
		}
		if avatar.Valid {
			v := avatar.String
			m.AvatarURL = &v
		}
		if owner.Valid {
			v := owner.String
			m.OwnerMemberID = &v
		}
		if host.Valid {
			v := host.String
			m.HostDeviceID = &v
		}
		if label.Valid {
			v := label.String
			m.HostLabel = &v
		}
		if trimmed := bytes.TrimSpace(metadata); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			m.Metadata = append(json.RawMessage(nil), trimmed...)
		}
		m.CreatedAt = model.NewTimestamp(createdAt)
		m.UpdatedAt = model.NewTimestamp(updatedAt)
		if offboardedAt.Valid {
			m.OffboardedAt = model.TimestampPtr(&offboardedAt.Time)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *messagingServer) publishValue(ctx context.Context, event model.Event) {
	s.publish(ctx, &event)
}

func (s *messagingServer) publish(ctx context.Context, event *model.Event) {
	if event != nil && s.deps.PublishEvent != nil {
		s.deps.PublishEvent(ctx, *event)
	}
}

// NewReactionService builds a MySQL-backed reactions.Service that records
// reaction.updated rows in the events table and forwards them to publish.
func NewReactionService(db *sql.DB, publish func(context.Context, model.Event)) *reactions.Service {
	if db == nil {
		return nil
	}
	return reactions.NewService(reactions.NewMySQLRepository(db), func(ctx context.Context, reaction reactions.Event) error {
		return emitReactionEvent(ctx, db, publish, reaction)
	})
}

func emitReactionEvent(ctx context.Context, db *sql.DB, publish func(context.Context, model.Event), reaction reactions.Event) error {
	raw, _ := json.Marshal(reaction)
	event := model.Event{EventID: id.NewEventID(), Type: model.EventType(reaction.Type), ConversationID: &reaction.ConversationID, ActorMemberID: &reaction.MemberID, OccurredAt: model.NewTimestamp(reaction.CreatedAt), Payload: raw}
	if db != nil {
		result, err := db.ExecContext(ctx, `INSERT INTO events (event_id, type, conversation_id, actor_member_id, affected_member_id, payload, occurred_at)
			VALUES (?, 'reaction.updated', ?, ?, NULL, ?, ?)`, event.EventID, reaction.ConversationID, reaction.MemberID, string(raw), reaction.CreatedAt)
		if err != nil {
			return err
		}
		seq, err := result.LastInsertId()
		if err != nil {
			return err
		}
		event.Seq = uint64(seq)
	}
	if publish != nil {
		publish(ctx, event)
	}
	return nil
}

func (s *messagingServer) writeStoreError(w http.ResponseWriter, err error) {
	if appErr, ok := model.AsAppError(err); ok {
		status := appErr.HTTPStatus()
		if appErr.Code == model.CodeNotConversationMember || appErr.Code == model.CodeForbidden {
			status = http.StatusForbidden
		}
		code := ErrorValidation
		switch status {
		case http.StatusForbidden:
			code = ErrorForbidden
		case http.StatusNotFound:
			code = ErrorNotFound
		case http.StatusConflict:
			if appErr.Code == model.CodeHandleAlreadyTaken {
				code = ErrorHandleTaken
			} else {
				code = ErrorConflict
			}
		case http.StatusInternalServerError:
			code = ErrorConflict
		}
		writeWebError(w, status, code, appErr.Message)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeWebError(w, http.StatusNotFound, ErrorNotFound, "Resource not found.")
		return
	}
	writeWebError(w, http.StatusInternalServerError, ErrorConflict, "The request could not be completed.")
}

func (s *messagingServer) writeAttachmentError(w http.ResponseWriter, err error) {
	status := attachments.StatusFor(err)
	if errors.Is(err, sql.ErrNoRows) {
		status = http.StatusNotFound
	}
	writeWebError(w, status, webErrorCode(status), "Attachment request failed.")
}

func webConversation(conversation model.Conversation) ConversationSummary {
	isSecurity := conversation.Kind == model.ConversationKindDM &&
		conversation.DMKey != nil &&
		strings.HasPrefix(*conversation.DMKey, "security:")
	name := conversation.Name
	if isSecurity && (name == nil || strings.TrimSpace(*name) == "") {
		label := "Gian Security"
		name = &label
	}
	return ConversationSummary{
		ID:           conversation.ID,
		Kind:         string(conversation.Kind),
		Name:         name,
		Topic:        conversation.Topic,
		DMKey:        conversation.DMKey,
		IsSecurity:   isSecurity,
		Discoverable: conversation.Discoverable,
		ArchivedAt:   webTimePtr(conversation.ArchivedAt),
		Members:      []Member{},
	}
}

func webMember(member model.Member) Member {
	var meta json.RawMessage
	if trimmed := bytes.TrimSpace(member.Metadata); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		meta = append(json.RawMessage(nil), trimmed...)
	}
	return Member{
		ID:           member.ID,
		Kind:         string(member.Kind),
		Handle:       member.Handle,
		DisplayName:  member.DisplayName,
		AvatarURL:    member.AvatarURL,
		Status:       string(member.Status),
		HostDeviceID: member.HostDeviceID,
		HostLabel:    member.HostLabel,
		Metadata:     meta,
	}
}

func (s *messagingServer) enrichWebMember(ctx context.Context, member model.Member, role *string) Member {
	var roles map[string]*string
	if role != nil {
		roles = map[string]*string{member.ID: role}
	}
	return s.enrichWebMembers(ctx, []model.Member{member}, roles)[0]
}

func (s *messagingServer) enrichWebMembers(ctx context.Context, members []model.Member, roles map[string]*string) []Member {
	out := make([]Member, 0, len(members))
	if len(members) == 0 {
		return out
	}
	deviceByID := map[string]model.TrustedDevice{}
	activeDevicesByMember := map[string][]model.TrustedDevice{}
	if s.deps.Store != nil {
		if devices, err := s.deps.Store.ListDevices(ctx, ""); err == nil {
			for _, d := range devices {
				deviceByID[d.ID] = d
				if d.Status == model.DeviceStatusActive {
					activeDevicesByMember[d.MemberID] = append(activeDevicesByMember[d.MemberID], d)
				}
			}
		}
	}
	isConnected := s.deps.IsDeviceConnected
	for _, member := range members {
		item := webMember(member)
		if roles != nil {
			item.Role = roles[member.ID]
		}
		item.Presence = "offline"
		if member.Kind == model.MemberKindBot {
			if member.HostDeviceID != nil && *member.HostDeviceID != "" {
				if isConnected != nil && isConnected(*member.HostDeviceID) {
					item.Presence = "online"
				}
				if dev, ok := deviceByID[*member.HostDeviceID]; ok && dev.LastSeenAt != nil {
					item.LastActiveAt = webTimePtr(dev.LastSeenAt)
				}
			}
		} else {
			var maxLastSeen *model.Timestamp
			for _, dev := range activeDevicesByMember[member.ID] {
				if isConnected != nil && isConnected(dev.ID) {
					item.Presence = "online"
				}
				if dev.LastSeenAt != nil && (maxLastSeen == nil || dev.LastSeenAt.Time.After(maxLastSeen.Time)) {
					ts := *dev.LastSeenAt
					maxLastSeen = &ts
				}
			}
			item.LastActiveAt = webTimePtr(maxLastSeen)
		}
		item.Online = item.Presence == "online"
		out = append(out, item)
	}
	return out
}

func webReadCursor(cursor model.ReadCursor) ReadCursor {
	return ReadCursor{ConversationID: cursor.ConversationID, MemberID: cursor.MemberID, LastReadMessageID: cursor.LastReadMessageID, UpdatedAt: webTime(cursor.UpdatedAt)}
}

func webAttachment(record attachments.Record) Attachment {
	return Attachment{ID: record.ID, ConversationID: record.ConversationID, UploaderID: record.UploaderID, MessageID: record.MessageID, Name: record.Name, MIME: record.MIME, Size: record.Size, URL: "/v1/web/conversations/" + record.ConversationID + "/attachments/" + record.ID, CreatedAt: record.CreatedAt.UTC().Format(time.RFC3339Nano)}
}

func webReactions(items []reactions.Aggregate) []Reaction {
	out := make([]Reaction, 0, len(items))
	for _, item := range items {
		out = append(out, Reaction{Emoji: item.Emoji, Count: item.Count, Mine: item.Mine, MemberIDs: append([]string{}, item.MemberIDs...)})
	}
	return out
}

func webTime(timestamp model.Timestamp) string { return timestamp.Time.UTC().Format(time.RFC3339Nano) }

func webTimePtr(timestamp *model.Timestamp) *string {
	if timestamp == nil {
		return nil
	}
	value := webTime(*timestamp)
	return &value
}

func messageAfter(message model.Message, anchor *model.Message) bool {
	if anchor == nil {
		return true
	}
	return message.CreatedAt.Time.After(anchor.CreatedAt.Time) || (message.CreatedAt.Time.Equal(anchor.CreatedAt.Time) && message.ID > anchor.ID)
}

func webMessageLimit(r *http.Request) (int, bool) {
	if r.URL.Query().Get("limit") == "" {
		return 50, true
	}
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	return limit, err == nil && limit >= 1 && limit <= 100
}

func decodeWebJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeWebJSONLimit(w, r, dst, 1<<20)
}

func decodeWebJSONLimit(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Invalid JSON request body.")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeWebError(w, http.StatusBadRequest, ErrorValidation, "Only one JSON value is allowed.")
		return false
	}
	return true
}

func writeWebJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeWebError(w http.ResponseWriter, status int, code ErrorCode, message string) {
	writeWebJSON(w, status, ErrorEnvelope{Error: APIError{Code: code, Message: message}})
}

func webErrorCode(status int) ErrorCode {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return ErrorValidation
	case http.StatusForbidden:
		return ErrorForbidden
	case http.StatusNotFound:
		return ErrorNotFound
	case http.StatusConflict:
		return ErrorConflict
	default:
		return ErrorConflict
	}
}

func webContentDisposition(kind, name string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\r", "", "\n", "").Replace(name)
	return fmt.Sprintf(`%s; filename="%s"`, kind, escaped)
}

func (s *messagingServer) listMainMessagesMemory(ctx context.Context, in store.ListMessagesInput) ([]model.Message, bool, error) {
	legacyInput := in
	legacyInput.BeforeID, legacyInput.AfterID = nil, nil
	legacyInput.Limit = int(^uint(0) >> 1)
	messages, _, err := s.deps.Store.ListMessages(ctx, legacyInput)
	if err != nil {
		return nil, false, err
	}
	s.mu.RLock()
	for _, ext := range s.messageExt {
		if ext.AlsoSend && ext.Message != nil && ext.Message.ConversationID == in.ConversationID {
			messages = append(messages, *ext.Message)
		}
	}
	s.mu.RUnlock()
	sort.Slice(messages, func(i, j int) bool {
		if messages[i].CreatedAt.Time.Equal(messages[j].CreatedAt.Time) {
			return messages[i].ID < messages[j].ID
		}
		return messages[i].CreatedAt.Time.Before(messages[j].CreatedAt.Time)
	})
	filtered := make([]model.Message, 0, len(messages))
	for _, message := range messages {
		if in.BeforeID != nil && !messageBefore(message, *in.BeforeID, messages) {
			continue
		}
		if in.AfterID != nil && !messageAfterID(message, *in.AfterID, messages) {
			continue
		}
		filtered = append(filtered, message)
	}
	hasMore := len(filtered) > in.Limit
	if in.BeforeID != nil || in.AfterID == nil {
		if hasMore {
			filtered = filtered[len(filtered)-in.Limit:]
		}
	} else if hasMore {
		filtered = filtered[:in.Limit]
	}
	return append([]model.Message{}, filtered...), hasMore, nil
}

func messageBefore(message model.Message, anchorID string, messages []model.Message) bool {
	for _, anchor := range messages {
		if anchor.ID == anchorID {
			return message.CreatedAt.Time.Before(anchor.CreatedAt.Time) || (message.CreatedAt.Time.Equal(anchor.CreatedAt.Time) && message.ID < anchor.ID)
		}
	}
	return false
}

func messageAfterID(message model.Message, anchorID string, messages []model.Message) bool {
	for _, anchor := range messages {
		if anchor.ID == anchorID {
			return messageAfter(message, &anchor)
		}
	}
	return false
}

func findMemberCursor(cursors []model.ReadCursor, memberID string) *model.ReadCursor {
	for i := range cursors {
		if cursors[i].MemberID == memberID {
			return &cursors[i]
		}
	}
	return nil
}

func (s *messagingServer) listMainMessagesSQL(ctx context.Context, in store.ListMessagesInput) ([]model.Message, bool, error) {
	var member int
	if err := s.deps.DB.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", in.ConversationID, in.VisibilityMemberIDs[0]).Scan(&member); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
		}
		return nil, false, err
	}
	conditions := []string{"conversation_id = ?", "(root_id IS NULL OR also_send = TRUE)"}
	args := []any{in.ConversationID}
	order := "DESC"
	if in.BeforeID != nil {
		conditions = append(conditions, "(created_at < (SELECT created_at FROM messages WHERE id = ? AND conversation_id = ?) OR (created_at = (SELECT created_at FROM messages WHERE id = ? AND conversation_id = ?) AND id < ?))")
		args = append(args, *in.BeforeID, in.ConversationID, *in.BeforeID, in.ConversationID, *in.BeforeID)
	} else if in.AfterID != nil {
		conditions = append(conditions, "(created_at > (SELECT created_at FROM messages WHERE id = ? AND conversation_id = ?) OR (created_at = (SELECT created_at FROM messages WHERE id = ? AND conversation_id = ?) AND id > ?))")
		args = append(args, *in.AfterID, in.ConversationID, *in.AfterID, in.ConversationID, *in.AfterID)
		order = "ASC"
	}
	args = append(args, in.Limit+1)
	rows, err := s.deps.DB.QueryContext(ctx, `SELECT id, conversation_id, sender_member_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at
		FROM messages WHERE `+strings.Join(conditions, " AND ")+" ORDER BY created_at "+order+", id "+order+" LIMIT ?", args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	messages := []model.Message{}
	for rows.Next() {
		message, err := scanWebMessage(rows)
		if err != nil {
			return nil, false, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(messages) > in.Limit
	if hasMore {
		messages = messages[:in.Limit]
	}
	if order == "DESC" {
		for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
			messages[i], messages[j] = messages[j], messages[i]
		}
	}
	return messages, hasMore, nil
}

func (s *messagingServer) sendMessageSQL(ctx context.Context, conversationID, memberID string, req SendMessageRequest) (*model.Message, bool, *model.Event, error) {
	if s.deps.WebSenderDeviceID == nil {
		return nil, false, nil, model.NewError(model.CodeInternalError, "Web sender device resolution is not configured.")
	}
	senderDeviceID, err := s.deps.WebSenderDeviceID(ctx, memberID)
	if err != nil || senderDeviceID == "" {
		return nil, false, nil, model.NewError(model.CodeForbidden, "No active Web client is associated with this session.")
	}
	tx, err := s.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, nil, err
	}
	defer tx.Rollback()
	var archivedAt sql.NullTime
	if err := tx.QueryRowContext(ctx, "SELECT archived_at FROM conversations WHERE id = ? FOR UPDATE", conversationID).Scan(&archivedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil, model.NewError(model.CodeNotFound, "Conversation not found.")
		}
		return nil, false, nil, err
	}
	if archivedAt.Valid {
		return nil, false, nil, model.NewError(model.CodeConflict, "Archived conversations are read-only.")
	}
	var member int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", conversationID, memberID).Scan(&member); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
		}
		return nil, false, nil, err
	}
	existing, err := scanWebMessagePtr(tx.QueryRowContext(ctx, `SELECT id, conversation_id, sender_member_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at
		FROM messages WHERE conversation_id = ? AND sender_member_id = ? AND client_msg_id = ?`, conversationID, memberID, req.ClientMsgID))
	if err == nil {
		var alsoSend bool
		if err := tx.QueryRowContext(ctx, "SELECT also_send FROM messages WHERE id = ?", existing.ID).Scan(&alsoSend); err != nil {
			return nil, false, nil, err
		}
		mentions, _ := json.Marshal(model.DedupStrings(req.Mentions))
		existingMentions, _ := json.Marshal(existing.Mentions)
		if existing.Body != req.Body || !equalWebStringPtr(existing.RootID, req.RootID) || alsoSend != req.AlsoSend || string(mentions) != string(existingMentions) {
			return nil, false, nil, model.NewError(model.CodeIdempotencyConflict, "client_msg_id was reused with different message fields.")
		}
		if err := tx.Commit(); err != nil {
			return nil, false, nil, err
		}
		return existing, false, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil, err
	}
	if req.RootID != nil {
		var rootParent sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT root_id FROM messages WHERE id = ? AND conversation_id = ? FOR UPDATE", *req.RootID, conversationID).Scan(&rootParent); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, false, nil, model.NewError(model.CodeNotFound, "Root message not found.")
			}
			return nil, false, nil, err
		}
		if rootParent.Valid {
			return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Nested thread replies are not allowed.")
		}
	}
	mentions := model.DedupStrings(req.Mentions)
	for _, mentioned := range mentions {
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", conversationID, mentioned).Scan(&member); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, false, nil, model.NewError(model.CodeInvalidArgument, "Mentioned member is not in this conversation.")
			}
			return nil, false, nil, err
		}
	}
	mentionsJSON, _ := json.Marshal(mentions)
	now := time.Now().UTC().Truncate(time.Millisecond)
	message := &model.Message{ID: id.NewMessageID(), ConversationID: conversationID, SenderMemberID: memberID, SenderDeviceID: senderDeviceID, ClientMsgID: req.ClientMsgID, RootID: req.RootID, Body: req.Body, Mentions: mentions, CreatedAt: model.NewTimestamp(now)}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages
		(id, conversation_id, sender_member_id, sender_device_id, client_msg_id, kind, root_id, body, mentions, reply_count, last_reply_at, also_send, edited_at, created_at)
		VALUES (?, ?, ?, ?, ?, 'text', ?, ?, ?, 0, NULL, ?, NULL, ?)`, message.ID, conversationID, memberID, senderDeviceID, req.ClientMsgID, req.RootID, req.Body, string(mentionsJSON), req.AlsoSend, now); err != nil {
		return nil, false, nil, err
	}
	if req.RootID != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE messages SET reply_count = reply_count + 1, last_reply_at = ? WHERE id = ?", now, *req.RootID); err != nil {
			return nil, false, nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE conversations SET last_message_id = ?, last_message_at = ?, updated_at = ? WHERE id = ?", message.ID, now, now, conversationID); err != nil {
		return nil, false, nil, err
	}
	raw, _ := json.Marshal(model.MessageCreatedPayload{Message: *message})
	eventID := id.NewEventID()
	result, err := tx.ExecContext(ctx, `INSERT INTO events (event_id, type, conversation_id, actor_member_id, affected_member_id, payload, occurred_at)
		VALUES (?, 'message.created', ?, ?, NULL, ?, ?)`, eventID, conversationID, memberID, string(raw), now)
	if err != nil {
		return nil, false, nil, err
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return nil, false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, nil, err
	}
	return message, true, &model.Event{Seq: uint64(seq), EventID: eventID, Type: model.EventMessageCreated, ConversationID: &conversationID, ActorMemberID: &memberID, Payload: raw, OccurredAt: model.NewTimestamp(now)}, nil
}

func (s *messagingServer) unreadCountsSQL(ctx context.Context, conversationID, memberID string) (int, int, int, error) {
	var unread, mentions, threadUnread int
	const visibleAfter = `(rc.last_read_message_id IS NULL OR m.created_at > anchor.created_at OR (m.created_at = anchor.created_at AND m.id > anchor.id))`
	mainQuery := `SELECT COUNT(*), COALESCE(SUM(JSON_CONTAINS(m.mentions, JSON_QUOTE(?))), 0)
		FROM messages m
		LEFT JOIN read_cursors rc ON rc.conversation_id = m.conversation_id AND rc.member_id = ?
		LEFT JOIN messages anchor ON anchor.id = rc.last_read_message_id
		WHERE m.conversation_id = ? AND m.sender_member_id <> ? AND (m.root_id IS NULL OR m.also_send = TRUE) AND ` + visibleAfter
	if err := s.deps.DB.QueryRowContext(ctx, mainQuery, memberID, memberID, conversationID, memberID).Scan(&unread, &mentions); err != nil {
		return 0, 0, 0, err
	}
	threadQuery := `SELECT COUNT(*) FROM messages m
		LEFT JOIN thread_read_cursors trc ON trc.conversation_id = m.conversation_id AND trc.root_id = m.root_id AND trc.member_id = ?
		LEFT JOIN messages anchor ON anchor.id = trc.last_read_message_id
		WHERE m.conversation_id = ? AND m.root_id IS NOT NULL AND m.sender_member_id <> ? AND (trc.last_read_message_id IS NULL OR m.created_at > anchor.created_at OR (m.created_at = anchor.created_at AND m.id > anchor.id))`
	if err := s.deps.DB.QueryRowContext(ctx, threadQuery, memberID, conversationID, memberID).Scan(&threadUnread); err != nil {
		return 0, 0, 0, err
	}
	return unread, mentions, threadUnread, nil
}

func (s *messagingServer) markThreadReadSQL(ctx context.Context, conversationID, rootID, memberID, messageID string) (model.ReadCursor, error) {
	tx, err := s.deps.DB.BeginTx(ctx, nil)
	if err != nil {
		return model.ReadCursor{}, err
	}
	defer tx.Rollback()
	var member int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", conversationID, memberID).Scan(&member); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ReadCursor{}, model.NewError(model.CodeNotConversationMember, "Caller is not a member of this conversation.")
		}
		return model.ReadCursor{}, err
	}
	target, err := scanWebMessagePtr(tx.QueryRowContext(ctx, `SELECT id, conversation_id, sender_member_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at
		FROM messages WHERE id = ? AND conversation_id = ? AND root_id = ?`, messageID, conversationID, rootID))
	if errors.Is(err, sql.ErrNoRows) {
		return model.ReadCursor{}, model.NewError(model.CodeNotFound, "Thread message not found.")
	}
	if err != nil {
		return model.ReadCursor{}, err
	}
	var currentID sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT last_read_message_id FROM thread_read_cursors WHERE conversation_id = ? AND root_id = ? AND member_id = ? FOR UPDATE", conversationID, rootID, memberID).Scan(&currentID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.ReadCursor{}, err
	}
	if currentID.Valid {
		current, err := scanWebMessagePtr(tx.QueryRowContext(ctx, `SELECT id, conversation_id, sender_member_id, client_msg_id, root_id, body, mentions, reply_count, last_reply_at, created_at FROM messages WHERE id = ?`, currentID.String))
		if err == nil && !messageAfter(*target, current) {
			if err := tx.Commit(); err != nil {
				return model.ReadCursor{}, err
			}
			return s.threadCursorSQL(ctx, conversationID, rootID, memberID)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := tx.ExecContext(ctx, `INSERT INTO thread_read_cursors (conversation_id, root_id, member_id, last_read_message_id, last_read_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE last_read_message_id = VALUES(last_read_message_id), last_read_at = VALUES(last_read_at), updated_at = VALUES(updated_at)`, conversationID, rootID, memberID, messageID, now, now); err != nil {
		return model.ReadCursor{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ReadCursor{}, err
	}
	return model.ReadCursor{ConversationID: conversationID, MemberID: memberID, LastReadMessageID: &messageID, LastReadAt: model.NewTimestamp(now), UpdatedAt: model.NewTimestamp(now)}, nil
}

func (s *messagingServer) threadCursorSQL(ctx context.Context, conversationID, rootID, memberID string) (model.ReadCursor, error) {
	var cursor model.ReadCursor
	var messageID string
	var lastRead, updated time.Time
	err := s.deps.DB.QueryRowContext(ctx, "SELECT last_read_message_id, last_read_at, updated_at FROM thread_read_cursors WHERE conversation_id = ? AND root_id = ? AND member_id = ?", conversationID, rootID, memberID).Scan(&messageID, &lastRead, &updated)
	cursor = model.ReadCursor{ConversationID: conversationID, MemberID: memberID, LastReadMessageID: &messageID, LastReadAt: model.NewTimestamp(lastRead), UpdatedAt: model.NewTimestamp(updated)}
	return cursor, err
}

func (s *messagingServer) markThreadReadMemory(ctx context.Context, conversationID, rootID, memberID, messageID string) (model.ReadCursor, error) {
	messages, _, err := s.deps.Store.ListMessages(ctx, store.ListMessagesInput{ConversationID: conversationID, VisibilityMemberIDs: []string{memberID}, RootID: &rootID, Limit: int(^uint(0) >> 1)})
	if err != nil {
		return model.ReadCursor{}, err
	}
	var target *model.Message
	for i := range messages {
		if messages[i].ID == messageID {
			target = &messages[i]
			break
		}
	}
	if target == nil {
		return model.ReadCursor{}, model.NewError(model.CodeNotFound, "Thread message not found.")
	}
	key := conversationID + "|" + rootID + "|" + memberID
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.threadReads[key]; ok && current.LastReadMessageID != nil {
		for i := range messages {
			if messages[i].ID == *current.LastReadMessageID && !messageAfter(*target, &messages[i]) {
				return current, nil
			}
		}
	}
	now := model.Now()
	cursor := model.ReadCursor{ConversationID: conversationID, MemberID: memberID, LastReadMessageID: &messageID, LastReadAt: now, UpdatedAt: now}
	s.threadReads[key] = cursor
	return cursor, nil
}

type webRowScanner interface{ Scan(...any) error }

func scanWebMessagePtr(row webRowScanner) (*model.Message, error) {
	message, err := scanWebMessage(row)
	if err != nil {
		return nil, err
	}
	return &message, nil
}

func scanWebMessage(row webRowScanner) (model.Message, error) {
	var message model.Message
	var rootID sql.NullString
	var mentions []byte
	var lastReply sql.NullTime
	var created time.Time
	if err := row.Scan(&message.ID, &message.ConversationID, &message.SenderMemberID, &message.ClientMsgID, &rootID, &message.Body, &mentions, &message.ReplyCount, &lastReply, &created); err != nil {
		return model.Message{}, err
	}
	if rootID.Valid {
		message.RootID = &rootID.String
	}
	message.Mentions = []string{}
	_ = json.Unmarshal(mentions, &message.Mentions)
	if lastReply.Valid {
		message.LastReplyAt = model.TimestampPtr(&lastReply.Time)
	}
	message.CreatedAt = model.NewTimestamp(created)
	return message, nil
}

func equalWebStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
