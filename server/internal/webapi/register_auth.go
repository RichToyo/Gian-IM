package webapi

import (
	"net/http"
	"reflect"

	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

func registerAuth(mux *http.ServeMux, deps Deps) {
	if handler := webAuthHandler(deps); handler != nil {
		RegisterAuth(mux, handler)
	}
}

func RegisterAuth(mux *http.ServeMux, handler *webauth.Handler) {
	handler.RegisterAuthRoutes(mux)
}

func webAuthHandler(deps Deps) *webauth.Handler {
	value := reflect.ValueOf(deps)
	if value.Kind() != reflect.Struct {
		return nil
	}
	field := value.FieldByName("WebAuth")
	if !field.IsValid() || field.IsNil() {
		return nil
	}
	handler, _ := field.Interface().(*webauth.Handler)
	return handler
}
