package webapi

import (
	"net/http"
	"sync"

	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
)

var (
	adminMu      sync.RWMutex
	adminHandler http.Handler
)

func ConfigureAdmin(deps webadmin.Deps) {
	adminMu.Lock()
	defer adminMu.Unlock()
	adminHandler = webadmin.NewServer(deps)
}

func registerAdmin(mux *http.ServeMux, deps Deps) {
	handler := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adminMu.RLock()
		handler := adminHandler
		adminMu.RUnlock()
		if handler == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"ADMIN_NOT_CONFIGURED","message":"Company Admin is not configured."}}`))
			return
		}
		handler.ServeHTTP(w, r)
	}))
	if deps.WebAuthMiddleware != nil {
		handler = deps.WebAuthMiddleware(handler)
	}
	mux.Handle("/v1/web/admin/", handler)
}
