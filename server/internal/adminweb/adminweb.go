package adminweb

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

//go:embed templates/*.html
var templateFS embed.FS

const (
	SessionCookieName = "gian_im_admin_session"
	IdleTimeout       = 30 * time.Minute
	AbsoluteLifetime  = 8 * time.Hour
)

type Options struct {
	Enabled           bool
	PasswordHash      string
	CookieSecure      bool
	LoginMaxAttempts  int
	LoginWindow       time.Duration
	TrustProxyHeaders bool
}

type session struct {
	token      string
	csrfToken  string
	createdAt  time.Time
	lastActive time.Time
}

type Handler struct {
	enabled      bool
	passwordHash string
	cookieSecure bool
	trustProxy   bool
	adminSvc     *admin.Service
	loginTmpl    *template.Template
	dashTmpl     *template.Template

	mu        sync.Mutex
	sessions  map[string]*session
	failMu    sync.Mutex
	fails     map[string][]time.Time
	maxFails  int
	failWin   time.Duration
	nowFn     func() time.Time
}

func New(adminSvc *admin.Service, opts Options) (*Handler, error) {
	if opts.Enabled {
		if err := ValidatePasswordHash(opts.PasswordHash); err != nil {
			return nil, err
		}
	}

	loginTmpl, err := template.ParseFS(templateFS, "templates/login.html")
	if err != nil {
		return nil, fmt.Errorf("adminweb: parse login template: %w", err)
	}
	dashTmpl, err := template.ParseFS(templateFS, "templates/dashboard.html")
	if err != nil {
		return nil, fmt.Errorf("adminweb: parse dashboard template: %w", err)
	}

	maxFails := opts.LoginMaxAttempts
	if maxFails <= 0 {
		maxFails = 5
	}
	failWin := opts.LoginWindow
	if failWin <= 0 {
		failWin = 15 * time.Minute
	}

	return &Handler{
		enabled:      opts.Enabled,
		passwordHash: opts.PasswordHash,
		cookieSecure: opts.CookieSecure,
		trustProxy:   opts.TrustProxyHeaders,
		adminSvc:     adminSvc,
		loginTmpl:    loginTmpl,
		dashTmpl:     dashTmpl,
		sessions:     make(map[string]*session),
		fails:        make(map[string][]time.Time),
		maxFails:     maxFails,
		failWin:      failWin,
		nowFn:        func() time.Time { return time.Now().UTC() },
	}, nil
}

// RegisterRoutes mounts /admin routes. When disabled, all /admin* paths return 404 Not Found.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	if !h.enabled {
		mux.HandleFunc("/admin", http.NotFound)
		mux.HandleFunc("/admin/", http.NotFound)
		return
	}

	mux.HandleFunc("GET /admin/login", h.handleLoginPage)
	mux.HandleFunc("POST /admin/login", h.handleLoginSubmit)
	mux.HandleFunc("POST /admin/logout", h.handleLogout)
	mux.HandleFunc("GET /admin", h.handleDashboard)
	mux.HandleFunc("GET /admin/", h.handleDashboard)
	mux.HandleFunc("POST /admin/enroll/new-human", h.handleEnrollNewHuman)
	mux.HandleFunc("POST /admin/enroll/existing-human", h.handleEnrollExistingHuman)
	mux.HandleFunc("POST /admin/enroll/{codeId}/revoke", h.handleRevokeCode)
	mux.HandleFunc("POST /admin/devices/{deviceId}/revoke", h.handleRevokeDevice)
	mux.HandleFunc("POST /admin/members/{memberId}/offboard", h.handleOffboardMember)
}

func (h *Handler) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.currentSession(r); ok {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	h.renderLogin(w, http.StatusOK, "")
}

func (h *Handler) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := api.ClientIP(r, h.trustProxy)
	if blocked, retryAfter := h.isLoginBlocked(ip); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		h.renderLogin(w, http.StatusTooManyRequests, "Too many failed login attempts. Try again later.")
		return
	}

	if err := r.ParseForm(); err != nil {
		h.renderLogin(w, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	password := r.FormValue("password")
	if !VerifyPassword(h.passwordHash, password) {
		retryAfter := h.recordLoginFailure(ip)
		if retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			h.renderLogin(w, http.StatusTooManyRequests, "Too many failed login attempts. Try again later.")
			return
		}
		h.renderLogin(w, http.StatusUnauthorized, "Invalid password.")
		return
	}

	h.clearLoginFailures(ip)
	sess, err := h.createSession()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sess.token,
		Path:     "/admin",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   h.cookieSecure || r.TLS != nil,
		MaxAge:   int(AbsoluteLifetime.Seconds()),
	})
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	delete(h.sessions, sess.token)
	h.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/admin",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   h.cookieSecure || r.TLS != nil,
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.currentSession(r)
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return
	}
	h.renderDashboard(w, r, sess, http.StatusOK, "", "", "")
}

func (h *Handler) handleEnrollNewHuman(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	ttl, err := parseTTLInput(r.FormValue("ttl"))
	if err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	code, plaintext, err := h.adminSvc.CreateNewHumanEnrollmentCode(
		r.Context(),
		r.FormValue("handle"),
		r.FormValue("display_name"),
		ttl,
		"web-admin",
	)
	if err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	h.renderDashboard(w, r, sess, http.StatusCreated, "", plaintext, code.ID)
}

func (h *Handler) handleEnrollExistingHuman(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	ttl, err := parseTTLInput(r.FormValue("ttl"))
	if err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	code, plaintext, err := h.adminSvc.CreateExistingHumanEnrollmentCode(
		r.Context(),
		r.FormValue("member_id"),
		ttl,
		"web-admin",
	)
	if err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	h.renderDashboard(w, r, sess, http.StatusCreated, "", plaintext, code.ID)
}

func (h *Handler) handleRevokeCode(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	if _, err := h.adminSvc.RevokeEnrollmentCode(r.Context(), r.PathValue("codeId")); err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	if _, err := h.adminSvc.RevokeDevice(r.Context(), r.PathValue("deviceId")); err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (h *Handler) handleOffboardMember(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireSessionAndCSRF(w, r)
	if !ok {
		return
	}
	if _, err := h.adminSvc.OffboardMember(r.Context(), r.PathValue("memberId")); err != nil {
		h.renderDashboard(w, r, sess, http.StatusBadRequest, err.Error(), "", "")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// --- Session, CSRF, rate limit, rendering helpers ---

func (h *Handler) createSession() (*session, error) {
	tok, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	now := h.nowFn()
	s := &session{
		token:      tok,
		csrfToken:  csrf,
		createdAt:  now,
		lastActive: now,
	}
	h.mu.Lock()
	h.sessions[tok] = s
	h.mu.Unlock()
	return s, nil
}

func (h *Handler) currentSession(r *http.Request) (*session, bool) {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, false
	}
	now := h.nowFn()
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[cookie.Value]
	if !ok {
		return nil, false
	}
	if now.Sub(s.createdAt) > AbsoluteLifetime || now.Sub(s.lastActive) > IdleTimeout {
		delete(h.sessions, cookie.Value)
		return nil, false
	}
	s.lastActive = now
	copySess := *s
	return &copySess, true
}

func (h *Handler) requireSessionAndCSRF(w http.ResponseWriter, r *http.Request) (*session, bool) {
	sess, ok := h.currentSession(r)
	if !ok {
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
		return nil, false
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return nil, false
	}
	gotCSRF := r.FormValue("csrf_token")
	if len(gotCSRF) == 0 || subtle.ConstantTimeCompare([]byte(gotCSRF), []byte(sess.csrfToken)) != 1 {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return nil, false
	}
	return sess, true
}

func (h *Handler) isLoginBlocked(ip string) (bool, int) {
	h.failMu.Lock()
	defer h.failMu.Unlock()
	now := h.nowFn()
	cutoff := now.Add(-h.failWin)
	list := h.pruneFailsLocked(ip, cutoff)
	if len(list) >= h.maxFails {
		retry := int(math.Ceil(list[0].Add(h.failWin).Sub(now).Seconds()))
		if retry < 1 {
			retry = 1
		}
		return true, retry
	}
	return false, 0
}

func (h *Handler) recordLoginFailure(ip string) int {
	h.failMu.Lock()
	defer h.failMu.Unlock()
	now := h.nowFn()
	cutoff := now.Add(-h.failWin)
	list := append(h.pruneFailsLocked(ip, cutoff), now)
	h.fails[ip] = list
	if len(list) >= h.maxFails {
		retry := int(math.Ceil(list[0].Add(h.failWin).Sub(now).Seconds()))
		if retry < 1 {
			retry = 1
		}
		return retry
	}
	return 0
}

func (h *Handler) clearLoginFailures(ip string) {
	h.failMu.Lock()
	delete(h.fails, ip)
	h.failMu.Unlock()
}

func (h *Handler) pruneFailsLocked(ip string, cutoff time.Time) []time.Time {
	cur := h.fails[ip]
	pruned := cur[:0]
	for _, t := range cur {
		if t.After(cutoff) {
			pruned = append(pruned, t)
		}
	}
	h.fails[ip] = pruned
	return pruned
}

type codeView struct {
	ID             string
	Mode           string
	TargetMemberID string
	NewHandle      string
	NewDisplayName string
	IssuedBy       string
	ExpiresAt      string
	Status         string
}

type deviceView struct {
	ID          string
	MemberID    string
	DeviceLabel string
	Platform    string
	Status      string
	LastSeenAt  string
}

type memberView struct {
	ID          string
	Kind        string
	Handle      string
	DisplayName string
	Status      string
	HostLabel   string
}

type dashboardData struct {
	CSRFToken     string
	Error         string
	PlaintextCode string
	CreatedCodeID string
	ActiveHumans  []memberView
	Codes         []codeView
	Devices       []deviceView
	Members       []memberView
}

func (h *Handler) renderLogin(w http.ResponseWriter, status int, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = h.loginTmpl.Execute(w, map[string]string{"Error": errMsg})
}

func (h *Handler) renderDashboard(w http.ResponseWriter, r *http.Request, sess *session, status int, errMsg, plaintext, createdCodeID string) {
	ctx := r.Context()
	codes, _ := h.adminSvc.ListEnrollmentCodes(ctx)
	devices, _ := h.adminSvc.ListDevices(ctx, "")
	members, _ := h.adminSvc.ListMembers(ctx)
	now := h.nowFn()

	data := dashboardData{
		CSRFToken:     sess.csrfToken,
		Error:         errMsg,
		PlaintextCode: plaintext,
		CreatedCodeID: createdCodeID,
	}

	for _, c := range codes {
		cv := codeView{
			ID:        c.ID,
			Mode:      string(c.Mode),
			IssuedBy:  c.IssuedBy,
			ExpiresAt: c.ExpiresAt.Time.UTC().Format(model.TimestampLayout),
			Status:    c.Status(now),
		}
		if c.TargetMemberID != nil {
			cv.TargetMemberID = *c.TargetMemberID
		}
		if c.NewHandle != nil {
			cv.NewHandle = *c.NewHandle
		}
		if c.NewDisplayName != nil {
			cv.NewDisplayName = *c.NewDisplayName
		}
		data.Codes = append(data.Codes, cv)
	}

	for _, d := range devices {
		dv := deviceView{
			ID:          d.ID,
			MemberID:    d.MemberID,
			DeviceLabel: d.DeviceLabel,
			Platform:    string(d.Platform),
			Status:      string(d.Status),
		}
		if d.LastSeenAt != nil {
			dv.LastSeenAt = d.LastSeenAt.Time.UTC().Format(model.TimestampLayout)
		}
		data.Devices = append(data.Devices, dv)
	}

	for _, m := range members {
		mv := memberView{
			ID:          m.ID,
			Kind:        string(m.Kind),
			Handle:      m.Handle,
			DisplayName: m.DisplayName,
			Status:      string(m.Status),
		}
		if m.HostLabel != nil {
			mv.HostLabel = *m.HostLabel
		}
		data.Members = append(data.Members, mv)
		if m.Kind == model.MemberKindHuman && m.Status == model.MemberStatusActive {
			data.ActiveHumans = append(data.ActiveHumans, mv)
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = h.dashTmpl.Execute(w, data)
}

func parseTTLInput(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return admin.DefaultEnrollmentTTL, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid TTL %q: %w", s, err)
	}
	return d, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
