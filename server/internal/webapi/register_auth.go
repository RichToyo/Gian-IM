package webapi

import (
	"net/http"

	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

func registerAuth(mux *http.ServeMux, deps Deps) {
	if deps.WebAuth != nil {
		RegisterAuth(mux, deps.WebAuth)
	}
}

func RegisterAuth(mux *http.ServeMux, handler *webauth.Handler) {
	handler.RegisterAuthRoutes(mux)
}
