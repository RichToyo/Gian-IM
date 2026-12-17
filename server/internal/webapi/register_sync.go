package webapi

import (
	"net/http"

	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

func registerSync(mux *http.ServeMux, deps Deps) {
	if handler := webAuthHandler(deps); handler != nil {
		RegisterSync(mux, handler)
	}
}

func RegisterSync(mux *http.ServeMux, handler *webauth.Handler) {
	handler.RegisterSyncRoutes(mux)
}
