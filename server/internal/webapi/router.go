package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/reactions"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

type Deps struct {
	WebAuth              *webauth.Handler
	Store                store.Store
	DB                   *sql.DB
	WebAuthMiddleware    func(http.Handler) http.Handler
	MemberIDFromContext  func(context.Context) (string, bool)
	CompanyIDFromContext func(context.Context) (string, bool)
	PublishEvent         func(context.Context, model.Event)
	IsDeviceConnected    func(string) bool
	Reactions            *reactions.Service
	AttachmentRoot       string
	Avatars              *avatar.Store
	MaxAttachmentBytes   func(context.Context) int64
	WebSenderDeviceID    func(context.Context, string) (string, error)
}

func Register(mux *http.ServeMux, deps Deps) {
	registerAuth(mux, deps)
	registerMessaging(mux, deps)
	registerAdmin(mux, deps)
	registerAsks(mux, deps)
	registerSync(mux, deps)
}

func notImplemented(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotImplemented)
	_ = json.NewEncoder(w).Encode(ErrorEnvelope{Error: APIError{
		Code:    "NOT_IMPLEMENTED",
		Message: "This endpoint is reserved for a later implementation track.",
	}})
}
