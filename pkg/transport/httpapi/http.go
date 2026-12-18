// Package httpapi exposes a single authenticated V2 API for devices and web clients.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
)

type Authenticator interface {
	Authenticate(*http.Request) (companyID string, actor c.Actor, err error)
}

type handler struct {
	service *core.Service
	auth    Authenticator
}

type session struct {
	*core.Service
	company string
	actor   c.Actor
}

func New(service *core.Service, auth Authenticator) http.Handler { return &handler{service, auth} }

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

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	company, actor, err := h.auth.Authenticate(r)
	if err != nil || strings.TrimSpace(company) == "" || strings.TrimSpace(actor.ID) == "" || (actor.Kind != c.Human && actor.Kind != c.Bot) {
		var e *c.Error
		if errors.As(err, &e) && (e.Retryable() || e.Code == c.Forbidden) {
			writeError(w, e)
		} else {
			writeError(w, &c.Error{Code: c.Unauthenticated, Message: "authentication required"})
		}
		return
	}
	s := session{h.service, company, actor}
	if r.Method == "GET" && r.URL.Path == "/v2/ws" {
		s.stream(w, r)
		return
	}
	var result any
	switch r.Method {
	case "GET":
		result, err = s.read(r)
	case "POST":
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

func (s session) member(ctx context.Context, id string) (bool, error) {
	m, err := s.GetMember(ctx, id, s.actor.ID)
	var e *c.Error
	if errors.As(err, &e) && e.Code == c.NotFound {
		return false, nil
	}
	return m.Actor.Kind == s.actor.Kind, err
}

func (s session) access(ctx context.Context, id string) (c.Conversation, error) {
	v, err := s.GetConversation(ctx, id)
	if err != nil {
		return v, err
	}
	if v.CompanyID != s.company {
		return v, missing
	}
	ok, err := s.member(ctx, id)
	if err != nil {
		return v, err
	}
	if !ok {
		return v, forbidden
	}
	return v, nil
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
			ok, err := s.member(ctx, v.ID)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, v)
			}
		}
		return out, nil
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
	}
	id := q.Get("conversation_id")
	if id == "" {
		return nil, missing
	}
	v, err := s.access(ctx, id)
	if err != nil {
		return nil, err
	}
	member, root, message := q.Get("member_id"), q.Get("root_id"), q.Get("message_id")
	switch r.URL.Path {
	case "/v2/conversation":
		return v, nil
	case "/v2/members":
		return s.ListMembers(ctx, id)
	case "/v2/member":
		return s.GetMember(ctx, id, member)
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
	}
	if member != s.actor.ID {
		return nil, forbidden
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

// Decode and authorize the exact command that will reach core.
func (s session) command(ctx context.Context, data []byte, cmd any, actor *c.Actor, id *string) error {
	if json.Unmarshal(data, cmd) != nil || strings.TrimSpace(*id) == "" {
		return invalid
	}
	if _, send := cmd.(*c.SendMessageCmd); send && actor.ID != "" && (actor.ID != s.actor.ID || actor.Kind != s.actor.Kind) {
		return forbidden
	}
	*actor = s.actor
	_, err := s.access(ctx, *id)
	return err
}

func (s session) write(ctx context.Context, path string, data []byte) (any, error) {
	switch path {
	case "/v2/conversations/create":
		var cmd c.CreateConversationCmd
		if json.Unmarshal(data, &cmd) != nil {
			return nil, invalid
		}
		cmd.Actor = s.actor
		cmd.CompanyID = s.company
		return s.CreateConversation(ctx, cmd)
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
	case "/v2/drafts/save":
		var cmd c.SaveDraftCmd
		if err := s.command(ctx, data, &cmd, &cmd.Actor, &cmd.ConversationID); err != nil {
			return nil, err
		}
		return nil, s.SaveDraft(ctx, cmd)
	}
	return nil, missing
}
