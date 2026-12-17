package webapi

import (
	"encoding/json"
	"net/http"
)

type Deps struct{}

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
