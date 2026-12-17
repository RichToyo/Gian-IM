package webapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/asks"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
)

type webMemberContextKey struct{}

type WebMember struct {
	CompanyID string
	MemberID  string
}

func WithWebMember(r *http.Request, member WebMember) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), webMemberContextKey{}, member))
}

func WebMemberFromRequest(r *http.Request) (WebMember, bool) {
	member, ok := r.Context().Value(webMemberContextKey{}).(WebMember)
	return member, ok
}

type AskRouteDeps struct {
	Service              *asks.Service
	CompanyID            string
	CompanyIDFromContext func(context.Context) (string, bool)
	DeviceAuth           func(http.Handler) http.Handler
	WebAuth              func(http.Handler) http.Handler
}

func (d AskRouteDeps) companyID(r *http.Request) string {
	if member, ok := WebMemberFromRequest(r); ok {
		return member.CompanyID
	}
	if d.CompanyIDFromContext != nil {
		if companyID, ok := d.CompanyIDFromContext(r.Context()); ok {
			return companyID
		}
	}
	return d.CompanyID
}

func registerAsks(_ *http.ServeMux, _ Deps) {}

func RegisterAskRoutes(mux *http.ServeMux, deps AskRouteDeps) {
	if deps.Service == nil {
		return
	}
	device := func(h http.HandlerFunc) http.Handler {
		if deps.DeviceAuth != nil {
			return deps.DeviceAuth(h)
		}
		return h
	}
	web := func(h http.HandlerFunc) http.Handler {
		if deps.WebAuth != nil {
			return deps.WebAuth(h)
		}
		return h
	}
	mux.Handle("POST /v1/asks", device(handlePublishAsk(deps)))
	mux.Handle("GET /v1/asks/pending", device(handlePendingAsks(deps)))
	mux.Handle("POST /v1/asks/{id}/ack", device(handleAckAsk(deps)))
	mux.Handle("POST /v1/asks/{id}/cancel", device(handleCancelAsk(deps)))
	mux.Handle("POST /v1/web/asks/{id}/answer", web(handleAnswerAsk(deps)))
}

func handlePublishAsk(deps AskRouteDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			writeAskError(w, http.StatusUnauthorized, ErrorForbidden, "Signed device identity is required.", nil)
			return
		}
		var req PublishAskRequest
		if err := decodeAskJSON(r, &req); err != nil {
			writeAskError(w, http.StatusBadRequest, ErrorValidation, err.Error(), nil)
			return
		}
		expiresAt, err := time.Parse(time.RFC3339Nano, req.ExpiresAt)
		if err != nil {
			writeAskError(w, http.StatusBadRequest, ErrorValidation, "expires_at must be RFC 3339.", nil)
			return
		}
		options := make([]asks.Option, len(req.Options))
		for i, opt := range req.Options {
			options[i] = asks.Option{ID: opt.ID, Label: opt.Label, Style: opt.Style}
		}
		hostLabel := principal.Device.DeviceLabel
		ask, created, err := deps.Service.Publish(r.Context(), asks.PublishInput{
			CompanyID: deps.companyID(r), HostDeviceID: principal.Device.ID, SourceHostLabel: &hostLabel,
			AskID: req.AskID, RecipientID: req.RecipientID, SourceMemberID: req.SourceMemberID,
			Question: req.Question, Description: req.Description, Options: options,
			AllowText: req.AllowText, RequiredText: req.RequiredText, ExpiresAt: expiresAt,
		})
		if err != nil {
			writeServiceAskError(w, err, nil)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeAskJSON(w, status, AskResponse{Ask: wireAsk(ask)})
	}
}

func handleAnswerAsk(deps AskRouteDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		member, ok := WebMemberFromRequest(r)
		if !ok || member.CompanyID != deps.companyID(r) {
			writeAskError(w, http.StatusUnauthorized, ErrorForbidden, "Web member identity is required.", nil)
			return
		}
		var req AnswerAskRequest
		if err := decodeAskJSON(r, &req); err != nil {
			writeAskError(w, http.StatusBadRequest, ErrorValidation, err.Error(), nil)
			return
		}
		ask, err := deps.Service.Answer(r.Context(), asks.AnswerInput{CompanyID: deps.companyID(r), AskID: r.PathValue("id"), MemberID: member.MemberID, AnswerID: req.AnswerID, OptionID: req.OptionID, Text: req.Text})
		if err != nil {
			writeServiceAskError(w, err, &ask)
			return
		}
		writeAskJSON(w, http.StatusOK, AskResponse{Ask: wireAsk(ask)})
	}
}

func handlePendingAsks(deps AskRouteDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			writeAskError(w, http.StatusUnauthorized, ErrorForbidden, "Signed device identity is required.", nil)
			return
		}
		list, err := deps.Service.Pending(r.Context(), deps.companyID(r), principal.Device.ID)
		if err != nil {
			writeServiceAskError(w, err, nil)
			return
		}
		out := PendingAsksResponse{Asks: make([]Ask, len(list))}
		for i, ask := range list {
			out.Asks[i] = wireAsk(ask)
		}
		writeAskJSON(w, http.StatusOK, out)
	}
}

func handleAckAsk(deps AskRouteDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			writeAskError(w, http.StatusUnauthorized, ErrorForbidden, "Signed device identity is required.", nil)
			return
		}
		var req AckAskRequest
		if err := decodeAskJSON(r, &req); err != nil {
			writeAskError(w, http.StatusBadRequest, ErrorValidation, err.Error(), nil)
			return
		}
		var answeredAt *time.Time
		if req.AnsweredAt != nil {
			parsed, err := time.Parse(time.RFC3339Nano, *req.AnsweredAt)
			if err != nil {
				writeAskError(w, http.StatusBadRequest, ErrorValidation, "answered_at must be RFC 3339.", nil)
				return
			}
			answeredAt = &parsed
		}
		ask, err := deps.Service.Ack(r.Context(), asks.AckInput{CompanyID: deps.companyID(r), HostDeviceID: principal.Device.ID,
			AskID: r.PathValue("id"), Status: req.Status, SelectedOptionID: req.SelectedOptionID,
			AnswerText: req.AnswerText, AnsweredBy: req.AnsweredBy, AnsweredAt: answeredAt})
		if err != nil {
			writeServiceAskError(w, err, &ask)
			return
		}
		writeAskJSON(w, http.StatusOK, AskResponse{Ask: wireAsk(ask)})
	}
}

func handleCancelAsk(deps AskRouteDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			writeAskError(w, http.StatusUnauthorized, ErrorForbidden, "Signed device identity is required.", nil)
			return
		}
		if r.Body != nil {
			raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
			if err != nil {
				writeAskError(w, http.StatusBadRequest, ErrorValidation, "Invalid JSON request body.", nil)
				return
			}
			if len(raw) > 1<<20 {
				writeAskError(w, http.StatusBadRequest, ErrorValidation, "Request body too large.", nil)
				return
			}
			if len(bytes.TrimSpace(raw)) > 0 {
				var req struct{}
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					writeAskError(w, http.StatusBadRequest, ErrorValidation, "Request body must be empty or an empty JSON object.", nil)
					return
				}
				if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
					writeAskError(w, http.StatusBadRequest, ErrorValidation, "Request body must contain one JSON object.", nil)
					return
				}
			}
		}
		ask, err := deps.Service.Cancel(r.Context(), deps.companyID(r), principal.Device.ID, r.PathValue("id"))
		if err != nil {
			var askPtr *asks.Ask
			if ask.ID != "" {
				askPtr = &ask
			}
			writeServiceAskError(w, err, askPtr)
			return
		}
		writeAskJSON(w, http.StatusOK, AskResponse{Ask: wireAsk(ask)})
	}
}

func wireAsk(in asks.Ask) Ask {
	out := Ask{ID: in.ID, ConversationID: in.ConversationID, MessageID: in.MessageID, RecipientID: in.TargetMemberID,
		SourceMemberID: in.BotMemberID, SourceHostLabel: in.SourceHostLabel, Question: in.Question, Description: in.Description,
		Options: make([]AskOption, len(in.Options)), AllowText: in.AllowText, RequiredText: in.RequiredText,
		Status: in.Status, SelectedOptionID: in.SelectedOptionID, AnswerText: in.AnswerText, AnsweredBy: in.AnsweredBy,
		ExpiresAt: in.ExpiresAt.UTC().Format(time.RFC3339Nano)}
	for i, opt := range in.Options {
		out.Options[i] = AskOption{ID: opt.ID, Label: opt.Label, Style: opt.Style}
	}
	if in.AnsweredAt != nil {
		value := in.AnsweredAt.UTC().Format(time.RFC3339Nano)
		out.AnsweredAt = &value
	}
	return out
}

func writeServiceAskError(w http.ResponseWriter, err error, ask *asks.Ask) {
	status, code := http.StatusInternalServerError, ErrorConflict
	switch {
	case errors.Is(err, asks.ErrNotFound):
		status, code = http.StatusNotFound, ErrorNotFound
	case errors.Is(err, asks.ErrForbidden):
		status, code = http.StatusForbidden, ErrorForbidden
	case errors.Is(err, asks.ErrAlreadyAnswered):
		status, code = http.StatusConflict, ErrorAlreadyAnswered
	case errors.Is(err, asks.ErrValidation):
		status, code = http.StatusBadRequest, ErrorValidation
	case errors.Is(err, asks.ErrExpired), errors.Is(err, asks.ErrCancelled), errors.Is(err, asks.ErrConflict):
		status, code = http.StatusConflict, ErrorConflict
	}
	writeAskError(w, status, code, err.Error(), ask)
}

func writeAskError(w http.ResponseWriter, status int, code ErrorCode, message string, ask *asks.Ask) {
	payload := map[string]any{"error": APIError{Code: code, Message: message}}
	if ask != nil {
		payload["ask"] = wireAsk(*ask)
	}
	writeAskJSON(w, status, payload)
}

func writeAskJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeAskJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("request must contain one JSON object")
	}
	return nil
}
