package webadmin

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/internal/avatar"
)

func testPNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestAdminMemberAvatarEndpointCachingAuthAndIsolation(t *testing.T) {
	attachRoot := t.TempDir()
	avStore := avatar.NewStore(filepath.Join(attachRoot, "avatars"))

	backend := NewMemoryBackend()
	backend.Avatars = avStore
	ownerRole := "owner"
	backend.Members["co-1"] = []AdminMember{
		{Member: Member{ID: "mem_owner_1", Kind: "human", Handle: "toyo", DisplayName: "Toyo", Role: &ownerRole, Status: "active"}},
	}
	backend.Bots["co-1"] = []Bot{
		{Member: Member{ID: "mem_bot_img", Kind: "bot", Handle: "img-bot", DisplayName: "Img Bot", Status: "active"}, OwnerMemberID: "mem_owner_1"},
		{Member: Member{ID: "mem_bot_letter", Kind: "bot", Handle: "letter-bot", DisplayName: "Letter Bot", Status: "active"}, OwnerMemberID: "mem_owner_1"},
	}
	backend.Members["co-2"] = []AdminMember{
		{Member: Member{ID: "mem_other_co", Kind: "human", Handle: "other", DisplayName: "Other", Role: &ownerRole, Status: "active"}},
	}

	pngBytes := testPNGBytes(t, color.RGBA{R: 12, G: 120, B: 220, A: 255})
	metaImg, _ := json.Marshal(map[string]any{
		"look": map[string]any{
			"kind":    "image",
			"color":   "teal",
			"dataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
		},
	})
	metaLetter, _ := json.Marshal(map[string]any{
		"look": map[string]any{"kind": "letter", "color": "ember"},
	})
	backend.AvatarMetadata["mem_owner_1"] = metaImg
	backend.AvatarMetadata["mem_bot_img"] = metaImg
	backend.AvatarMetadata["mem_bot_letter"] = metaLetter
	backend.AvatarMetadata["mem_other_co"] = metaImg

	authed := true
	srv := NewServer(Deps{
		Backend:        backend,
		Avatars:        avStore,
		AttachmentRoot: attachRoot,
		Authenticate: func(*http.Request) (Identity, error) {
			if !authed {
				return Identity{}, nil
			}
			return Identity{
				Authenticated: true,
				CompanyID:     "co-1",
				MemberID:      "mem_owner_1",
				SessionID:     "sess-1",
				Role:          RoleOwner,
			}, nil
		},
	})

	// 1. ListBots exposes avatar_url ONLY for bots with an image avatar.
	recBots := httptest.NewRecorder()
	srv.ServeHTTP(recBots, httptest.NewRequest(http.MethodGet, "/v1/web/admin/bots", nil))
	if recBots.Code != http.StatusOK {
		t.Fatalf("GET /bots: status=%d body=%s", recBots.Code, recBots.Body.String())
	}
	var botsResp BotsResponse
	if err := json.Unmarshal(recBots.Body.Bytes(), &botsResp); err != nil {
		t.Fatal(err)
	}
	if len(botsResp.Bots) != 2 {
		t.Fatalf("expected 2 bots, got %d", len(botsResp.Bots))
	}
	for _, b := range botsResp.Bots {
		if b.Member.ID == "mem_bot_img" {
			if b.Member.AvatarURL == nil || *b.Member.AvatarURL != "/v1/web/admin/members/mem_bot_img/avatar" {
				t.Fatalf("expected avatar_url for mem_bot_img, got %v", b.Member.AvatarURL)
			}
		}
		if b.Member.ID == "mem_bot_letter" && b.Member.AvatarURL != nil {
			t.Fatalf("expected nil avatar_url for mem_bot_letter, got %q", *b.Member.AvatarURL)
		}
	}

	// 2. GET /v1/web/admin/members/mem_bot_img/avatar extracts lazily to disk, returns 200 image/png + headers.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/mem_bot_img/avatar", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET avatar: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type=%q, want image/png", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q, want nosniff", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, max-age=300" {
		t.Fatalf("Cache-Control=%q, want private, max-age=300", got)
	}
	etag := rec.Header().Get("ETag")
	wantETag := `"` + avatar.ComputeETag(pngBytes) + `"`
	if etag != wantETag {
		t.Fatalf("ETag=%q, want %q", etag, wantETag)
	}
	if !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("avatar body mismatch: got %d bytes, want %d", rec.Body.Len(), len(pngBytes))
	}
	if _, err := os.Stat(filepath.Join(attachRoot, "avatars", "mem_bot_img.png")); err != nil {
		t.Fatalf("expected avatar cached on disk: %v", err)
	}

	// 3. If-None-Match returns 304 Not Modified with empty body.
	req304 := httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/mem_bot_img/avatar", nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	srv.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match: status=%d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 response should have empty body, got %d bytes", rec304.Body.Len())
	}

	// 4. Missing avatar returns 404.
	recMissing := httptest.NewRecorder()
	srv.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/mem_bot_letter/avatar", nil))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("missing avatar: status=%d, want 404", recMissing.Code)
	}

	// 5. Cross-company member returns 404.
	recCross := httptest.NewRecorder()
	srv.ServeHTTP(recCross, httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/mem_other_co/avatar", nil))
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("cross-company avatar: status=%d, want 404", recCross.Code)
	}

	// 6. Path traversal member_id returns 404.
	recTrav := httptest.NewRecorder()
	srv.ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/..%2Fsecret/avatar", nil))
	if recTrav.Code != http.StatusNotFound {
		t.Fatalf("traversal avatar: status=%d, want 404", recTrav.Code)
	}

	// 7. Unauthenticated request returns 401.
	authed = false
	recUnauth := httptest.NewRecorder()
	srv.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/v1/web/admin/members/mem_bot_img/avatar", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated avatar: status=%d, want 401", recUnauth.Code)
	}
}

type listBotsQueryCheckDriver struct {
	lastQuery string
}

func (d *listBotsQueryCheckDriver) Open(string) (driver.Conn, error) {
	return &listBotsQueryCheckConn{d: d}, nil
}

type listBotsQueryCheckConn struct{ d *listBotsQueryCheckDriver }

func (c *listBotsQueryCheckConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *listBotsQueryCheckConn) Close() error                        { return nil }
func (c *listBotsQueryCheckConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *listBotsQueryCheckConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM company_member_roles r JOIN members m") {
		c.d.lastQuery = query
		return &presenceStubRows{
			cols: []string{"id", "handle", "display_name", "avatar_url", "status", "owner_member_id", "host_device_id", "host_label", "last_seen_at", "allowed", "pending", "dm_visibility", "has_inline_avatar"},
			data: [][]driver.Value{
				{"mem_bot_1", "bot-1", "Bot One", nil, "active", "owner-1", "dev-1", "Mac", nil, false, false, "public", true},
				{"mem_bot_2", "bot-2", "Bot Two", nil, "active", "owner-1", "dev-1", "Mac", nil, false, false, "private", false},
			},
		}, nil
	}
	return &presenceStubRows{}, nil
}

func TestSQLBackendListBotsDoesNotSelectFullMetadataAndPopulatesAvatarURL(t *testing.T) {
	drv := &listBotsQueryCheckDriver{}
	sql.Register("webadmin_listbots_avatar_check", drv)
	db, err := sql.Open("webadmin_listbots_avatar_check", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	backend := NewSQLBackend(db)
	bots, err := backend.ListBots(context.Background(), "co-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(drv.lastQuery, ",m.metadata,") || strings.Contains(drv.lastQuery, ", m.metadata") || strings.Contains(drv.lastQuery, "ORDER BY") {
		t.Fatalf("ListBots regressed into selecting full m.metadata or SQL ORDER BY: %s", drv.lastQuery)
	}
	if !strings.Contains(drv.lastQuery, "JSON_CONTAINS_PATH(m.metadata") {
		t.Fatalf("ListBots should use lightweight JSON_CONTAINS_PATH: %s", drv.lastQuery)
	}
	if len(bots) != 2 {
		t.Fatalf("expected 2 bots, got %d", len(bots))
	}
	if bots[0].Member.AvatarURL == nil || *bots[0].Member.AvatarURL != "/v1/web/admin/members/mem_bot_1/avatar" {
		t.Fatalf("bot-1 avatar_url=%v, want /v1/web/admin/members/mem_bot_1/avatar", bots[0].Member.AvatarURL)
	}
	if bots[1].Member.AvatarURL != nil {
		t.Fatalf("bot-2 avatar_url=%v, want nil", *bots[1].Member.AvatarURL)
	}
}
