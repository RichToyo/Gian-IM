// Package httpapi exposes a single authenticated V2 API for devices and web clients.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
)

type Authenticator interface {
	Authenticate(*http.Request) (companyID string, actor c.Actor, err error)
}

type AuthContext struct {
	CompanyID     string
	Actor         c.Actor
	VisibleActors []c.Actor
	DeviceID      string
	MemberID      string
	Platform      string
}

// MultiActorAuthenticator is optionally implemented by authenticators that
// resolve a host's visible actors (human plus hosted active bots).
type MultiActorAuthenticator interface {
	AuthenticateMulti(*http.Request) (AuthContext, error)
}

// HostResolver resolves authoritative actor kind and bot host_device_id.
type HostResolver interface {
	ResolveActor(ctx context.Context, companyID, memberID string) (c.Actor, error)
}

// AttachmentStore persists and serves V2 conversation attachment blobs.
type AttachmentStore interface {
	Upload(ctx context.Context, companyID, conversationID, uploaderID, filename string, content io.Reader) (c.AttachmentRef, error)
	Open(ctx context.Context, companyID, conversationID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error)
}

type Options struct {
	HostResolver HostResolver
	Attachments  AttachmentStore
	WorkingTTL   time.Duration
	Now          func() time.Time
	OnWSConnect  func(deviceID, memberID, platform string) func()
}

type handler struct {
	service *core.Service
	auth    Authenticator
	opts    Options
	working *workingHub
}

type session struct {
	*core.Service
	company       string
	actor         c.Actor
	visibleActors []c.Actor
	deviceID      string
	memberID      string
	platform      string
	resolver      HostResolver
	attachments   AttachmentStore
	working       *workingHub
	onWSConnect   func(deviceID, memberID, platform string) func()
}

func New(service *core.Service, auth Authenticator) http.Handler {
	return NewWithOptions(service, auth, Options{})
}

func NewWithOptions(service *core.Service, auth Authenticator, opts Options) http.Handler {
	return &handler{
		service: service,
		auth:    auth,
		opts:    opts,
		working: newWorkingHub(opts.WorkingTTL, opts.Now),
	}
}

var forbidden = &c.Error{Code: c.Forbidden, Message: "access denied"}
var invalid = &c.Error{Code: c.Invalid, Message: "invalid request"}
var missing = &c.Error{Code: c.NotFound, Message: "not found"}

func writeError(w http.ResponseWriter, err error) {
	var e *c.Error
	if !errors.As(err, &e) {
		e = &c.Error{Code: c.Internal, Message: "internal server error"}
	}
	status := map[c.ErrorCode]int{
		c.Unauthenticated: 401, c.Invalid: 400, c.Forbidden: 403, c.NotFound: 404,
		c.Conflict: 409, c.Unavailable: 503, c.Network: 502, c.Internal: 500,
	}[e.Code]
	if status == 0 {
		status = 500
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(struct {
		*c.Error
		Retryable bool `json:"retryable"`
	}{e, e.Retryable()})
}

func (h *handler) authenticate(r *http.Request) (AuthContext, error) {
	if multi, ok := h.auth.(MultiActorAuthenticator); ok {
		ac, err := multi.AuthenticateMulti(r)
		if err != nil {
			return AuthContext{}, err
		}
		if !slices.ContainsFunc(ac.VisibleActors, func(a c.Actor) bool { return a.ID == ac.Actor.ID && a.Kind == ac.Actor.Kind }) {
			ac.VisibleActors = append([]c.Actor{ac.Actor}, ac.VisibleActors...)
		}
		return ac, nil
	}
	company, actor, err := h.auth.Authenticate(r)
	if err != nil {
		return AuthContext{}, err
	}
	return AuthContext{
		CompanyID:     company,
		Actor:         actor,
		VisibleActors: []c.Actor{actor},
	}, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ac, err := h.authenticate(r)
	if err != nil || strings.TrimSpace(ac.CompanyID) == "" || strings.TrimSpace(ac.Actor.ID) == "" || (ac.Actor.Kind != c.Human && ac.Actor.Kind != c.Bot) {
		var e *c.Error
		if errors.As(err, &e) && (e.Retryable() || e.Code == c.Forbidden) {
			writeError(w, e)
		} else {
			writeError(w, &c.Error{Code: c.Unauthenticated, Message: "authentication required"})
		}
		return
	}
	s := session{
		Service:       h.service,
		company:       ac.CompanyID,
		actor:         ac.Actor,
		visibleActors: ac.VisibleActors,
		deviceID:      ac.DeviceID,
		memberID:      ac.MemberID,
		platform:      ac.Platform,
		resolver:      h.opts.HostResolver,
		attachments:   h.opts.Attachments,
		working:       h.working,
		onWSConnect:   h.opts.OnWSConnect,
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v2/ws" {
		s.stream(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v2/attachments/upload" {
		s.uploadAttachment(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v2/attachments/download" {
		s.downloadAttachment(w, r)
		return
	}
	var result any
	switch r.Method {
	case http.MethodGet:
		result, err = s.read(r)
	case http.MethodPost:
		var data []byte
		data, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			err = invalid
		} else {
			result, err = s.write(r.Context(), r.URL.Path, data)
		}
	default:
		err = missing
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (s session) memberActor(ctx context.Context, id string, actor c.Actor) (bool, error) {
	m, err := s.GetMember(ctx, id, actor.ID)
	var e *c.Error
	if errors.As(err, &e) && e.Code == c.NotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return m.Actor.Kind == actor.Kind, nil
}

func (s session) memberAny(ctx context.Context, id string) (bool, error) {
	for _, a := range s.visibleActors {
		ok, err := s.memberActor(ctx, id, a)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (s session) memberStrict(ctx context.Context, id string) (bool, error) {
	return s.memberActor(ctx, id, s.actor)
}

func (s session) visibleActorIDs() []string {
	ids := make([]string, 0, len(s.visibleActors))
	for _, a := range s.visibleActors {
		if a.ID != "" && !slices.Contains(ids, a.ID) {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

func (s session) hasVisibleActor(a c.Actor) bool {
	return slices.ContainsFunc(s.visibleActors, func(v c.Actor) bool {
		return v.ID == a.ID && v.Kind == a.Kind
	})
}

func (s session) hasVisibleActorID(id string) bool {
	if id == "" {
		return false
	}
	return slices.ContainsFunc(s.visibleActors, func(v c.Actor) bool {
		return v.ID == id
	})
}

func (s session) accessRead(ctx context.Context, id string) (c.Conversation, error) {
	v, err := s.GetConversation(ctx, id)
	if err != nil {
		return v, err
	}
	if v.CompanyID != s.company {
		return v, missing
	}
	ok, err := s.memberAny(ctx, id)
	if err != nil {
		return v, err
	}
	if !ok {
		return v, forbidden
	}
	return v, nil
}

func (s session) accessWrite(ctx context.Context, id string) (c.Conversation, error) {
	v, err := s.GetConversation(ctx, id)
	if err != nil {
		return v, err
	}
	if v.CompanyID != s.company {
		return v, missing
	}
	ok, err := s.memberStrict(ctx, id)
	if err != nil {
		return v, err
	}
	if !ok {
		return v, forbidden
	}
	return v, nil
}

func (s session) stampMemberRead(ctx context.Context, m c.Member) (c.Member, error) {
	if s.resolver == nil || m.Actor.Kind != c.Bot {
		return m, nil
	}
	resolved, err := s.resolver.ResolveActor(ctx, s.company, m.Actor.ID)
	if err != nil {
		var e *c.Error
		if errors.As(err, &e) && e.Code == c.NotFound {
			m.HostID = ""
			m.Actor.HostID = ""
			return m, nil
		}
		return m, err
	}
	m.HostID = resolved.HostID
	m.Actor.HostID = resolved.HostID
	return m, nil
}

func (s session) read(r *http.Request) (any, error) {
	ctx := r.Context()
	q := r.URL.Query()
	if company := q.Get("company_id"); company != "" && company != s.company {
		return nil, forbidden
	}
	switch r.URL.Path {
	case "/v2/conversations":
		all, err := s.ListConversations(ctx, s.company)
		if err != nil {
			return nil, err
		}
		out := []c.Conversation{}
		for _, v := range all {
			ok, err := s.memberAny(ctx, v.ID)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, v)
			}
		}
		return out, nil
	case "/v2/channels/discoverable":
		return s.ListDiscoverableChannels(ctx, s.company, q.Get("q"))
	case "/v2/conversation/dm":
		dmKey := strings.TrimSpace(q.Get("dm_key"))
		if dmKey == "" {
			return nil, invalid
		}
		v, err := s.GetConversationByDMKey(ctx, s.company, dmKey)
		if err != nil {
			return nil, err
		}
		ok, err := s.memberAny(ctx, v.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, forbidden
		}
		return v, nil
	case "/v2/events/latest":
		return s.LatestSeq(ctx, s.company)
	case "/v2/events":
		after, err := strconv.ParseInt(q.Get("after_seq"), 10, 64)
		if err != nil || after < 0 {
			return nil, invalid
		}
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit <= 0 || limit > 1000 {
			return nil, invalid
		}
		return s.events(ctx, after, limit)
	case "/v2/messages/search":
		convID := q.Get("conversation_id")
		if convID != "" {
			if _, err := s.accessRead(ctx, convID); err != nil {
				return nil, err
			}
		}
		limit := 50
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 || n > 1000 {
				return nil, invalid
			}
			limit = n
		}
		return s.SearchMessages(ctx, s.company, convID, s.visibleActorIDs(), q.Get("q"), limit)
	case "/v2/asks/pending":
		convID := q.Get("conversation_id")
		if convID != "" {
			if _, err := s.accessRead(ctx, convID); err != nil {
				return nil, err
			}
		}
		return s.ListPendingAsks(ctx, s.company, convID, s.visibleActorIDs())
	}
	if convID, sub, ok := parseConversationSubpath(r.URL.Path); ok && sub == "working" {
		if _, err := s.accessRead(ctx, convID); err != nil {
			return nil, err
		}
		return WorkingResponse{Items: s.working.List(s.company, convID)}, nil
	}
	id := q.Get("conversation_id")
	if id == "" {
		return nil, missing
	}
	v, err := s.accessRead(ctx, id)
	if err != nil {
		return nil, err
	}
	member, root, message := q.Get("member_id"), q.Get("root_id"), q.Get("message_id")
	switch r.URL.Path {
	case "/v2/conversation":
		return v, nil
	case "/v2/members":
		list, err := s.ListMembers(ctx, id)
		if err != nil {
			return nil, err
		}
		for i := range list {
			list[i], err = s.stampMemberRead(ctx, list[i])
			if err != nil {
				return nil, err
			}
		}
		return list, nil
	case "/v2/member":
		m, err := s.GetMember(ctx, id, member)
		if err != nil {
			return nil, err
		}
		return s.stampMemberRead(ctx, m)
	case "/v2/messages":
		return s.ListMessages(ctx, id, root)
	case "/v2/message":
		return s.GetMessage(ctx, id, message)
	case "/v2/pins":
		return s.ListPins(ctx, id)
	case "/v2/read":
		return s.GetReadCursor(ctx, id, member)
	case "/v2/threads/read":
		return s.GetThreadReadCursor(ctx, id, member, root)
	case "/v2/ask":
		ask, err := s.GetAsk(ctx, id, q.Get("ask_id"))
		if err != nil {
			return nil, err
		}
		if !s.hasVisibleActorID(ask.RecipientID) && !s.hasVisibleActorID(ask.SourceMemberID) {
			return nil, forbidden
		}
		return ask, nil
	}
	if member != s.actor.ID {
		return nil, forbidden
	}
	if _, err := s.accessWrite(ctx, id); err != nil {
		return nil, err
	}
	switch r.URL.Path {
	case "/v2/later":
		return s.ListSaved(ctx, id, member)
	case "/v2/drafts":
		return s.ListDrafts(ctx, id, member)
	case "/v2/threads/follows":
		return s.ListThreadFollows(ctx, id, member)
	}
	return nil, missing
}

func (s session) checkActor(actor *c.Actor) error {
	if actor.ID != "" && (actor.ID != s.actor.ID || (actor.Kind != "" && actor.Kind != s.actor.Kind)) {
		return forbidden
	}
	*actor = s.actor
	return nil
}

// Decode and authorize the exact command that will reach core.
func (s session) command(ctx context.Context, data []byte, cmd any, actor *c.Actor, id *string) error {
	if json.Unmarshal(data, cmd) != nil || strings.TrimSpace(*id) == "" {
		return invalid
	}
	if err := s.checkActor(actor); err != nil {
		return err
	}
	_, err := s.accessWrite(ctx, *id)
	return err
}

func (s session) write(ctx context.Context, path string, data []byte) (any, error) {
	switch path {
	case "/v2/conversations/create":
		var cmd c.CreateConversationCmd
		if json.Unmarshal(data, &cmd) != nil {
			return nil, invalid
		}
		if err := s.checkActor(&cmd.Actor); err != nil {
			return nil, err
		}
		cmd.CompanyID = s.company
		return s.CreateConversation(ctx, cmd)
	case "/v2/conversations/dm":
		var cmd c.GetOrCreateDMCmd
		if json.Unmarshal(data, &cmd) != nil {
			return nil, invalid
		}
		if err := s.checkActor(&cmd.Actor); err != nil {
			return nil, err
		}
		cmd.CompanyID = s.company
		if s.resolver != nil && strings.TrimSpace(cmd.PeerMemberID) != "" {
			resolved, err := s.resolver.ResolveActor(ctx, s.company, cmd.PeerMemberID)
			if err != nil {
				return nil, err
			}
			cmd.PeerKind = resolved.Kind
			cmd.PeerHostID = resolved.HostID
		}
		return s.GetOrCreateDM(ctx, cmd)
	case "/v2/conversations/join":
		var cmd c.JoinConversationCmd
		if json.Unmarshal(data, &cmd) != nil || strings.TrimSpace(cmd.ConversationID) == "" {
			return nil, invalid
		}
		if err := s.checkActor(&cmd.Actor); err != nil {
			return nil, err
		}
		v, err := s.GetConversation(ctx, cmd.ConversationID)
		if err != nil {
			return nil, err
		}
		if v.CompanyID != s.company {
			return nil, missing
		}
		return nil, s.JoinConversation(ctx, cmd)
	case "/v2/conversations/update":
		var cmd c.UpdateConversationCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.UpdateConversation(ctx, cmd)
	case "/v2/conversations/delete":
		var cmd c.DeleteConversationCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.DeleteConversation(ctx, cmd)
	case "/v2/members/upsert":
		var cmd c.UpsertMemberCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		if s.resolver != nil && strings.TrimSpace(cmd.Member.Actor.ID) != "" {
			resolved, err := s.resolver.ResolveActor(ctx, s.company, cmd.Member.Actor.ID)
			if err != nil {
				return nil, err
			}
			if cmd.Member.Actor.Kind != "" && cmd.Member.Actor.Kind != resolved.Kind {
				return nil, &c.Error{Code: c.Conflict, Message: "member actor kind mismatch"}
			}
			cmd.Member.Actor.Kind = resolved.Kind
			cmd.Member.HostID = resolved.HostID
			cmd.Member.Actor.HostID = resolved.HostID
		}
		return nil, s.UpsertMember(ctx, cmd)
	case "/v2/members/remove":
		var cmd c.RemoveMemberCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.RemoveMember(ctx, cmd)
	case "/v2/messages/send":
		var cmd c.SendMessageCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return s.SendMessage(ctx, cmd)
	case "/v2/messages/edit":
		var cmd c.EditMessageCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.EditMessage(ctx, cmd)
	case "/v2/messages/delete":
		var cmd c.DeleteMessageCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.DeleteMessage(ctx, cmd)
	case "/v2/reactions/toggle":
		var cmd c.ToggleReactionCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.ToggleReaction(ctx, cmd)
	case "/v2/pins/set":
		var cmd c.SetPinCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SetPin(ctx, cmd)
	case "/v2/read":
		var cmd c.MarkReadCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.MarkRead(ctx, cmd)
	case "/v2/threads/read":
		var cmd c.MarkThreadReadCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.MarkThreadRead(ctx, cmd)
	case "/v2/threads/read-all":
		var cmd c.MarkAllThreadsReadCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.MarkAllThreadsRead(ctx, cmd)
	case "/v2/threads/follow":
		var cmd c.SetThreadFollowCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SetThreadFollow(ctx, cmd)
	case "/v2/later/set":
		var cmd c.SetSavedCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SetSaved(ctx, cmd)
	case "/v2/later/done":
		var cmd c.SetSavedDoneCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SetSavedDone(ctx, cmd)
	case "/v2/drafts/save":
		var cmd c.SaveDraftCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SaveDraft(ctx, cmd)
	case "/v2/asks/publish":
		var cmd c.PublishAskCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return s.PublishAsk(ctx, cmd)
	case "/v2/asks/answer":
		var cmd c.AnswerAskCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return s.AnswerAsk(ctx, cmd)
	case "/v2/asks/ack":
		var cmd c.AckAskCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return s.AckAsk(ctx, cmd)
	case "/v2/asks/cancel":
		var cmd c.CancelAskCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return s.CancelAsk(ctx, cmd)
	}
	if convID, sub, ok := parseConversationSubpath(path); ok {
		switch sub {
		case "working":
			return s.setWorking(ctx, convID, data)
		case "messages":
			var cmd c.SendMessageCmd
			if json.Unmarshal(data, &cmd) != nil {
				return nil, invalid
			}
			if cmd.ConversationID != "" && cmd.ConversationID != convID {
				return nil, invalid
			}
			cmd.ConversationID = convID
			if err := s.checkActor(&cmd.Actor); err != nil {
				return nil, err
			}
			if _, err := s.accessWrite(ctx, convID); err != nil {
				return nil, err
			}
			return s.SendMessage(ctx, cmd)
		}
	}
	return nil, missing
}

func parseConversationSubpath(path string) (string, string, bool) {
	const prefix = "/v2/conversations/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (s session) setWorking(ctx context.Context, convID string, data []byte) (any, error) {
	var req struct {
		ActorID string `json:"actor_id,omitempty"`
		RootID  string `json:"root_id,omitempty"`
		Phase   string `json:"phase"`
		Label   string `json:"label,omitempty"`
	}
	if json.Unmarshal(data, &req) != nil {
		return nil, invalid
	}
	phase := strings.ToLower(strings.TrimSpace(req.Phase))
	switch phase {
	case c.WorkingPhaseWorking, c.WorkingPhaseThinking, c.WorkingPhaseIdle:
	default:
		return nil, &c.Error{Code: c.Invalid, Message: "phase must be working, thinking, or idle"}
	}
	label := strings.TrimSpace(req.Label)
	if !utf8.ValidString(label) || len(label) > 256 {
		return nil, &c.Error{Code: c.Invalid, Message: "label must be valid UTF-8 and at most 256 bytes"}
	}
	rootID := strings.TrimSpace(req.RootID)

	targetActor := s.actor
	if reqActorID := strings.TrimSpace(req.ActorID); reqActorID != "" {
		matched := false
		for _, a := range s.visibleActors {
			if a.ID == reqActorID {
				targetActor = a
				matched = true
				break
			}
		}
		if !matched {
			return nil, forbidden
		}
	}

	v, err := s.GetConversation(ctx, convID)
	if err != nil {
		return nil, err
	}
	if v.CompanyID != s.company {
		return nil, missing
	}
	isMember, err := s.memberActor(ctx, convID, targetActor)
	if err != nil {
		return nil, err
	}
	if !isMember {
		return nil, forbidden
	}

	ev := s.working.Set(s.company, convID, targetActor.ID, rootID, phase, label)
	return WorkingUpdateResponse{
		OK:             true,
		ConversationID: ev.ConversationID,
		ActorID:        ev.ActorID,
		RootID:         ev.RootID,
		Phase:          ev.Phase,
		Label:          ev.Label,
		UpdatedAt:      ev.UpdatedAt,
		ExpiresAt:      ev.ExpiresAt,
	}, nil
}

func (s session) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	if s.attachments == nil {
		writeError(w, &c.Error{Code: c.Unavailable, Message: "attachments not configured"})
		return
	}
	convID := strings.TrimSpace(r.URL.Query().Get("conversation_id"))
	if convID == "" {
		writeError(w, invalid)
		return
	}
	if _, err := s.accessRead(r.Context(), convID); err != nil {
		writeError(w, err)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, invalid)
		return
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			writeError(w, &c.Error{Code: c.Invalid, Message: "file part required"})
			return
		}
		if err != nil {
			writeError(w, invalid)
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		ref, err := s.attachments.Upload(r.Context(), s.company, convID, s.actor.ID, part.FileName(), part)
		_ = part.Close()
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ref)
		return
	}
}

func (s session) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	if s.attachments == nil {
		writeError(w, &c.Error{Code: c.Unavailable, Message: "attachments not configured"})
		return
	}
	q := r.URL.Query()
	convID := strings.TrimSpace(q.Get("conversation_id"))
	attachmentID := strings.TrimSpace(q.Get("attachment_id"))
	if convID == "" || attachmentID == "" {
		writeError(w, invalid)
		return
	}
	if _, err := s.accessRead(r.Context(), convID); err != nil {
		writeError(w, err)
		return
	}
	ref, rc, err := s.attachments.Open(r.Context(), s.company, convID, attachmentID)
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()
	ct := ref.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	disposition := "attachment"
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		disposition = "inline"
	}
	if ref.Name != "" {
		escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\r", "", "\n", "").Replace(ref.Name)
		w.Header().Set("Content-Disposition", disposition+"; filename=\""+escaped+"\"")
	}
	if ref.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(ref.Size, 10))
	}
	_, _ = io.Copy(w, rc)
}
