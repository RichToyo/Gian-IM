package webapi_test

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
	"github.com/RichToyo/Gian-IM/server/internal/webapi"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
	"github.com/RichToyo/Gian-IM/server/migrations"
)

func TestRemoteWebAndLegacyRouterWiring(t *testing.T) {
	webService, err := webauth.NewService(webauth.NewMemoryStore(), webauth.Config{TrustedOrigins: []string{"https://gian-remote.fun"}, Now: func() time.Time { return time.Now().UTC() }})
	if err != nil {
		t.Fatal(err)
	}
	webHandler := webauth.NewHandler(webService)
	webapi.ConfigureAdmin(webadmin.Deps{Backend: webadmin.NewMemoryBackend()})

	mux := http.NewServeMux()
	webapi.Register(mux, webapi.Deps{WebAuth: webHandler, Store: store.NewMemoryStore(), WebAuthMiddleware: webHandler.Middleware})
	legacyStore := store.NewMemoryStore()
	hub := ws.NewHub(legacyStore, time.Minute)
	api.NewServer(legacyStore, auth.NewVerifier(legacyStore), hub, api.Options{}).RegisterRoutes(mux)

	tests := []struct {
		path   string
		status int
	}{
		{path: "/healthz", status: http.StatusOK},
		{path: "/v1/web/auth/config", status: http.StatusOK},
		{path: "/v1/web/session", status: http.StatusUnauthorized},
		{path: "/v1/web/members", status: http.StatusUnauthorized},
		{path: "/v1/web/admin/settings", status: http.StatusUnauthorized},
		{path: "/v1/web/admin/server/status", status: http.StatusUnauthorized},
	}
	for _, test := range tests {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.path, nil))
		if recorder.Code != test.status {
			t.Errorf("GET %s: got %d, want %d; body=%s", test.path, recorder.Code, test.status, recorder.Body.String())
		}
	}

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/web/auth/config", nil))
	var config struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	if config.Mode != "multi" {
		t.Fatalf("auth config mode=%q, want multi", config.Mode)
	}
}

func TestMigrationsHaveNoDuplicateTablesOrColumns(t *testing.T) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	if len(names) != 12 {
		t.Fatalf("found %d migrations, want 12", len(names))
	}

	tables := map[string]string{}
	columns := map[string]string{}
	createTable := regexp.MustCompile(`(?i)^CREATE TABLE(?: IF NOT EXISTS)?\s+([a-z0-9_]+)`)
	alterTable := regexp.MustCompile(`(?i)^ALTER TABLE\s+([a-z0-9_]+)`)
	addColumn := regexp.MustCompile(`(?i)\bADD COLUMN\s+([a-z0-9_]+)`)
	for _, name := range names {
		raw, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, statement := range db.SplitSQLStatements(string(raw)) {
			normalized := strings.Join(strings.Fields(statement), " ")
			if match := createTable.FindStringSubmatch(normalized); match != nil {
				table := strings.ToLower(match[1])
				if previous, exists := tables[table]; exists {
					t.Errorf("duplicate CREATE TABLE %s in %s and %s", table, previous, name)
				}
				tables[table] = name
			}
			if match := alterTable.FindStringSubmatch(normalized); match != nil {
				table := strings.ToLower(match[1])
				for _, add := range addColumn.FindAllStringSubmatch(normalized, -1) {
					key := table + "." + strings.ToLower(add[1])
					if previous, exists := columns[key]; exists {
						t.Errorf("duplicate ADD COLUMN %s in %s and %s", key, previous, name)
					}
					columns[key] = name
				}
			}
		}
	}
}
