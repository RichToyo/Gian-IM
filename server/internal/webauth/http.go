package webauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

type contextKey struct{}
type AuthContext struct {
	Session   Session
	Identity  Identity
	CSRFToken string
}

func FromContext(ctx context.Context) (*AuthContext, bool) {
	auth, ok := ctx.Value(contextKey{}).(*AuthContext)
	return auth, ok
}

// WakeSubscriber registers a coalesced wake signal channel for a Web session
// device/member pair and returns an unsubscribe cleanup callback.
type WakeSubscriber func(deviceID, memberID string) (<-chan struct{}, func())

// AuditFunc records security-sensitive auth events (never including secrets).
type AuditFunc func(ctx context.Context, companyID, actorID, action, targetType, targetID, result, ip, userAgent string, changes map[string]any)

type Handler struct {
	service           *Service
	upgrader          websocket.Upgrader
	subscribeWake     WakeSubscriber
	audit             AuditFunc
	heartbeatInterval time.Duration
}

func NewHandler(service *Service) *Handler {
	return &Handler{
		service:           service,
		upgrader:          websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 1024, CheckOrigin: func(*http.Request) bool { return true }},
		heartbeatInterval: 25 * time.Second,
	}
}
func (h *Handler) Service() *Service { return h.service }

// SetWakeSubscriber connects GET /v1/web/ws to an event hub for immediate wake pushes.
func (h *Handler) SetWakeSubscriber(sub WakeSubscriber) { h.subscribeWake = sub }

// SetAuditLogger attaches an optional audit log sink for auth mutations.
func (h *Handler) SetAuditLogger(fn AuditFunc) { h.audit = fn }

// SetHeartbeatInterval overrides the 25s WebSocket keepalive interval (for testing).
func (h *Handler) SetHeartbeatInterval(d time.Duration) {
	if d > 0 {
		h.heartbeatInterval = d
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	h.RegisterAuthRoutes(mux)
	h.RegisterSyncRoutes(mux)
}
func (h *Handler) RegisterAuthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/web/auth/config", h.public(h.authConfig))
	mux.HandleFunc("POST /v1/web/auth/bootstrap/verify-token", h.public(h.bootstrapVerify))
	mux.HandleFunc("POST /v1/web/auth/bootstrap", h.public(h.bootstrap))
	mux.HandleFunc("POST /v1/web/auth/register/verify-invite", h.public(h.registerVerify))
	mux.HandleFunc("POST /v1/web/auth/register", h.public(h.register))
	mux.HandleFunc("POST /v1/web/auth/login", h.public(h.login))
	mux.HandleFunc("POST /v1/web/auth/totp/setup", h.totpSetup)
	mux.HandleFunc("POST /v1/web/auth/totp/confirm", h.totpConfirm)
	mux.HandleFunc("POST /v1/web/auth/totp/rebind", h.authenticated(h.totpRebind, true))
	mux.HandleFunc("POST /v1/web/auth/recovery/regenerate", h.active(h.recoveryRegenerate))
	mux.HandleFunc("GET /v1/web/session", h.sessionRoute)
	mux.HandleFunc("POST /v1/web/session/refresh", h.active(h.refresh))
	mux.HandleFunc("POST /v1/web/auth/logout", h.authenticated(h.logout, true))
	mux.HandleFunc("POST /v1/web/auth/revoke-all", h.active(h.revokeAll))
	mux.HandleFunc("POST /v1/web/auth/password", h.active(h.changePassword))
}
func (h *Handler) RegisterSyncRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/web/events", h.active(h.events))
	mux.HandleFunc("GET /v1/web/ws", h.webSocket)
}

func (h *Handler) OriginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWrite(r.Method) && !h.validOrigin(r) {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (h *Handler) CheckWrite(r *http.Request) error {
	if !h.validOrigin(r) {
		return errors.New("origin does not match a trusted origin")
	}
	auth, ok := FromContext(r.Context())
	if !ok {
		return errors.New("web authentication is required")
	}
	csrf := r.Header.Get("X-CSRF-Token")
	if csrf == "" || subtle.ConstantTimeCompare([]byte(HashToken(csrf)), []byte(auth.Session.CSRFHash)) != 1 {
		return errors.New("CSRF token is missing or invalid")
	}
	return nil
}

// AllowSessionRequest applies web protections to an authenticated session
// when a transport needs to render its own error envelope.
func (h *Handler) AllowSessionRequest(r *http.Request, session *AuthContext) bool {
	if session == nil || session.Session.Restricted {
		return false
	}
	if isWrite(r.Method) {
		return h.CheckWrite(r.WithContext(context.WithValue(r.Context(), contextKey{}, session))) == nil
	}
	return r.URL.Path != "/v2/ws" || h.validOrigin(r)
}

func (h *Handler) validOrigin(r *http.Request) bool {
	origin := strings.TrimRight(r.Header.Get("Origin"), "/")
	if origin == "" {
		return false
	}
	for _, trusted := range h.service.config.TrustedOrigins {
		if subtle.ConstantTimeCompare([]byte(origin), []byte(trusted)) == 1 {
			return true
		}
	}
	return false
}
func isWrite(method string) bool { return method != "GET" && method != "HEAD" && method != "OPTIONS" }
func (h *Handler) public(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isWrite(r.Method) && !h.validOrigin(r) {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
			return
		}
		next(w, r)
	}
}
func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request, write bool) (*AuthContext, bool) {
	cookie, err := r.Cookie(CookieName)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "SESSION_EXPIRED", "Authentication is required.")
		return nil, false
	}
	auth, err := h.service.Authenticate(r.Context(), cookie.Value, true)
	if err != nil {
		sessionError(w, err)
		return nil, false
	}
	if write {
		if !h.validOrigin(r) {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
			return nil, false
		}
		csrf := r.Header.Get("X-CSRF-Token")
		if csrf == "" || subtle.ConstantTimeCompare([]byte(HashToken(csrf)), []byte(auth.Session.CSRFHash)) != 1 {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "CSRF token is missing or invalid.")
			return nil, false
		}
	}
	return auth, true
}
func (h *Handler) authenticated(next http.HandlerFunc, allowRestricted bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := h.authenticate(w, r, isWrite(r.Method))
		if !ok {
			return
		}
		if auth.Session.Restricted && !allowRestricted {
			writeError(w, http.StatusForbidden, "TOTP_REBIND_REQUIRED", "TOTP rebind is required.")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, auth)))
	}
}
func (h *Handler) active(next http.HandlerFunc) http.HandlerFunc { return h.authenticated(next, false) }
func (h *Handler) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.authenticated(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) }, false)(w, r)
	})
}
func (h *Handler) RestrictedMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.authenticated(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) }, true)(w, r)
	})
}

func (h *Handler) authConfig(w http.ResponseWriter, r *http.Request) {
	required, err := h.service.store.BootstrapRequired(r.Context())
	if err != nil {
		internalError(w)
		return
	}
	allow, members, err := h.service.store.CompanyConfig(r.Context())
	if err != nil {
		internalError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": "multi", "company": nil, "bootstrap_required": required, "allow_registration": allow, "member_login": members})
}
func (h *Handler) bootstrapVerify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	setup, err := h.service.VerifyBootstrapToken(r.Context(), in.Token)
	if err != nil {
		serviceError(w, err)
		return
	}
	writeSetup(w, setup)
}
func (h *Handler) registerVerify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Invite string `json:"invite"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	setup, err := h.service.VerifyInvite(r.Context(), in.Invite)
	if err != nil {
		serviceError(w, err)
		return
	}
	writeSetup(w, setup)
}
func writeSetup(w http.ResponseWriter, setup Setup) {
	writeJSON(w, http.StatusOK, map[string]any{"setup_id": setup.ID, "expires_at": formatTime(setup.ExpiresAt)})
}
func (h *Handler) bootstrap(w http.ResponseWriter, r *http.Request) { h.completeAccount(w, r, true) }
func (h *Handler) register(w http.ResponseWriter, r *http.Request)  { h.completeAccount(w, r, false) }
func (h *Handler) completeAccount(w http.ResponseWriter, r *http.Request, bootstrap bool) {
	var in struct {
		SetupID        string  `json:"setup_id"`
		CompanyName    string  `json:"company_name"`
		DisplayName    string  `json:"display_name"`
		Handle         string  `json:"handle"`
		Email          *string `json:"email"`
		Password       string  `json:"password"`
		TargetMemberID *string `json:"target_member_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	hash, err := HashPassword(in.Password)
	if err != nil {
		serviceError(w, ErrValidation)
		return
	}
	targetMemberID := ""
	if bootstrap && in.TargetMemberID != nil {
		targetMemberID = strings.TrimSpace(*in.TargetMemberID)
	}
	identity, err := h.service.CompleteAccount(r.Context(), in.SetupID, AccountInput{CompanyName: in.CompanyName, DisplayName: in.DisplayName, Handle: in.Handle, Email: in.Email, PasswordHash: hash, TargetMemberID: targetMemberID})
	if err != nil {
		serviceError(w, err)
		return
	}
	setup, err := h.service.store.GetSetup(r.Context(), in.SetupID)
	if err != nil {
		internalError(w)
		return
	}
	_ = identity
	writeSetup(w, setup)
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Company      string  `json:"company"`
		Identifier   *string `json:"identifier"`
		Password     string  `json:"password"`
		TOTPCode     *string `json:"totp_code"`
		RecoveryCode *string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	result, token, _, err := h.service.Login(r.Context(), in.Company, in.Identifier, in.Password, in.TOTPCode, in.RecoveryCode, clientIP(r, h.service.config.TrustProxy), r.UserAgent())
	if err != nil {
		serviceError(w, err)
		return
	}
	h.setSessionCookie(w, token, result.Session.AbsoluteExpiresAt)
	response := map[string]any{"authenticated": true, "must_rebind_totp": result.Session.Restricted}
	if result.Session.Restricted {
		response["restricted"] = "totp_rebind"
	} else {
		response["restricted"] = nil
	}
	writeJSON(w, http.StatusOK, response)
}
func (h *Handler) totpSetup(w http.ResponseWriter, r *http.Request) {
	if !h.validOrigin(r) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
		return
	}
	var in struct {
		SetupID *string `json:"setup_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	var auth *AuthContext
	if in.SetupID == nil || *in.SetupID == "" {
		var ok bool
		auth, ok = h.authenticate(w, r, true)
		if !ok {
			return
		}
		if !auth.Session.Restricted {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "An active session must use the rebind endpoint.")
			return
		}
	}
	secret, uri, err := h.service.SetupTOTP(r.Context(), stringValue(in.SetupID), auth)
	if err != nil {
		serviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "otpauth_url": uri, "qr_code_data_url": ""})
}
func (h *Handler) totpConfirm(w http.ResponseWriter, r *http.Request) {
	if !h.validOrigin(r) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
		return
	}
	var in struct {
		SetupID *string `json:"setup_id"`
		Code    string  `json:"code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	var auth *AuthContext
	if in.SetupID == nil || *in.SetupID == "" {
		var ok bool
		auth, ok = h.authenticate(w, r, true)
		if !ok {
			return
		}
	}
	result, codes, token, _, err := h.service.ConfirmTOTP(r.Context(), stringValue(in.SetupID), auth, in.Code, clientIP(r, h.service.config.TrustProxy), r.UserAgent())
	if err != nil {
		serviceError(w, err)
		return
	}
	response := map[string]any{"recovery_codes": codes}
	if token != "" {
		h.setSessionCookie(w, token, result.Session.AbsoluteExpiresAt)
		sessionAuth := &AuthContext{Session: *result.Session, Identity: result.Identity, CSRFToken: token}
		response["session"] = h.sessionResponse(r.Context(), sessionAuth)
	} else {
		response["session"] = nil
	}
	writeJSON(w, http.StatusOK, response)
}
func (h *Handler) totpRebind(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	var in struct {
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	secret, uri, err := h.service.Rebind(r.Context(), auth, in.Password, in.TOTPCode)
	if err != nil {
		serviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "otpauth_url": uri, "qr_code_data_url": ""})
}
func (h *Handler) recoveryRegenerate(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	var in struct {
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	codes, err := h.service.RegenerateRecovery(r.Context(), auth, in.Password, in.TOTPCode)
	if err != nil {
		serviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}
func (h *Handler) sessionRoute(w http.ResponseWriter, r *http.Request) {
	h.authenticated(func(w http.ResponseWriter, r *http.Request) {
		auth, _ := FromContext(r.Context())
		writeJSON(w, http.StatusOK, h.sessionResponse(r.Context(), auth))
	}, true)(w, r)
}
func (h *Handler) sessionResponse(ctx context.Context, auth *AuthContext) map[string]any {
	latest, _ := h.service.store.LatestSeq(ctx, auth.Identity.Company.ID)
	identity := auth.Identity
	session := auth.Session
	csrf := auth.CSRFToken
	return map[string]any{"session_id": session.ID, "company": map[string]any{"id": identity.Company.ID, "name": identity.Company.Name, "logo_url": identity.Company.LogoURL}, "member": map[string]any{"id": identity.MemberID, "kind": "human", "handle": identity.Handle, "display_name": identity.DisplayName, "avatar_url": identity.AvatarURL, "role": identity.Role, "status": "active"}, "role": identity.Role, "expires_at": formatTime(session.ExpiresAt), "absolute_expires_at": formatTime(session.AbsoluteExpiresAt), "server_time": formatTime(h.service.Now()), "csrf_token": csrf, "capabilities": []string{"reactions", "attachments", "unread", "also_send", "asks"}, "must_rebind_totp": session.Restricted, "latest_seq": latest}
}
func (h *Handler) refresh(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	auth, token, csrf, err := h.service.Refresh(r.Context(), auth, clientIP(r, h.service.config.TrustProxy), r.UserAgent())
	if err != nil {
		serviceError(w, err)
		return
	}
	h.setSessionCookie(w, token, auth.Session.AbsoluteExpiresAt)
	response := h.sessionResponse(r.Context(), auth)
	response["csrf_token"] = csrf
	writeJSON(w, http.StatusOK, response)
}
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	if err := h.service.Logout(r.Context(), auth); err != nil {
		serviceError(w, err)
		return
	}
	h.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
func (h *Handler) revokeAll(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	var in struct {
		TOTPCode string `json:"totp_code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := h.service.VerifyTOTP(r.Context(), auth.Identity.ID, in.TOTPCode); err != nil {
		serviceError(w, err)
		return
	}
	if err := h.service.RevokeAll(r.Context(), auth); err != nil {
		serviceError(w, err)
		return
	}
	h.clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	var in struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	err := h.service.ChangePassword(r.Context(), auth, in.CurrentPassword, in.NewPassword)
	result := "success"
	if err != nil {
		result = "failure"
	}
	if h.audit != nil {
		h.audit(r.Context(), auth.Identity.Company.ID, auth.Identity.MemberID, "auth.password_changed", "member", auth.Identity.MemberID, result, clientIP(r, h.service.config.TrustProxy), r.UserAgent(), map[string]any{})
	}
	if err != nil {
		serviceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) events(w http.ResponseWriter, r *http.Request) {
	auth, _ := FromContext(r.Context())
	after, err := strconv.ParseUint(r.URL.Query().Get("after_seq"), 10, 64)
	if r.URL.Query().Get("after_seq") == "" {
		after = 0
		err = nil
	}
	if err != nil {
		serviceError(w, ErrValidation)
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			serviceError(w, ErrValidation)
			return
		}
	}
	stored, latest, err := h.service.store.Events(r.Context(), auth.Identity, after, limit)
	if err != nil {
		internalError(w)
		return
	}
	events := make([]map[string]any, 0, len(stored))
	next := after
	for _, event := range stored {
		events = append(events, map[string]any{"seq": event.Seq, "type": event.Type, "conversation_id": event.ConversationID, "message_id": event.MessageID, "data": event.Data, "created_at": formatTime(event.CreatedAt)})
		next = event.Seq
	}
	hasMore := next < latest
	if len(stored) == 0 {
		if latest > next {
			next = latest
		}
		hasMore = false
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "next_seq": next, "latest_seq": latest, "has_more": hasMore})
}
func (h *Handler) Unread(ctx context.Context, auth *AuthContext) ([]UnreadSummary, error) {
	return h.service.store.Unread(ctx, auth.Identity)
}
func (h *Handler) webSocket(w http.ResponseWriter, r *http.Request) {
	if !h.validOrigin(r) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "Origin does not match a trusted origin.")
		return
	}
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	cookie, err := r.Cookie(CookieName)
	if err != nil {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, "unauthorized"), time.Now().Add(time.Second))
		return
	}
	auth, err := h.service.Authenticate(r.Context(), cookie.Value, true)
	if err != nil || auth.Session.Restricted {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, "unauthorized"), time.Now().Add(time.Second))
		return
	}
	var wakeCh <-chan struct{}
	if h.subscribeWake != nil {
		var unsubscribe func()
		wakeCh, unsubscribe = h.subscribeWake(WebDeviceID(auth.Session.ID), auth.Identity.MemberID)
		defer unsubscribe()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.SetReadLimit(64 * 1024)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	closeUnauthorized := func() {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4401, "unauthorized"), time.Now().Add(time.Second))
	}
	sendWake := func() bool {
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(map[string]any{"type": "wake", "server_time": formatTime(h.service.Now())}) == nil
	}
	interval := h.heartbeatInterval
	if interval <= 0 {
		interval = 25 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-r.Context().Done():
			return
		case <-wakeCh:
			refreshed, err := h.service.Authenticate(r.Context(), cookie.Value, false)
			if err != nil || refreshed.Session.Restricted {
				closeUnauthorized()
				return
			}
			if !sendWake() {
				return
			}
		case <-ticker.C:
			refreshed, err := h.service.Authenticate(r.Context(), cookie.Value, true)
			if err != nil || refreshed.Session.Restricted {
				closeUnauthorized()
				return
			}
			if !sendWake() {
				return
			}
		}
	}
}

func (h *Handler) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: token, Path: "/", HttpOnly: true, Secure: !h.service.config.LocalDevHTTP, SameSite: http.SameSiteLaxMode, Expires: expires})
}
func (h *Handler) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", HttpOnly: true, Secure: !h.service.config.LocalDevHTTP, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}
func clientIP(r *http.Request, trust bool) string {
	if trust {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			return strings.TrimSpace(strings.Split(forwarded, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
func decodeJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	defer r.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		serviceError(w, ErrValidation)
		return false
	}
	return true
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}
func serviceError(w http.ResponseWriter, err error) {
	var limited *RateLimitError
	if errors.As(err, &limited) {
		seconds := strconv.Itoa(limited.RetryAfter)
		w.Header().Set("Retry-After", seconds)
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"code": "RATE_LIMITED", "message": "Too many login attempts.", "details": map[string]any{"retry_after": limited.RetryAfter}}})
		return
	}
	switch {
	case errors.Is(err, ErrAlreadyInitialized):
		writeError(w, http.StatusConflict, "ALREADY_INITIALIZED", "Owner bootstrap has already completed.")
	case errors.Is(err, ErrInviteInvalid):
		writeError(w, http.StatusBadRequest, "INVITE_INVALID", "Invite is invalid, expired, revoked, consumed, or has the wrong purpose.")
	case errors.Is(err, ErrValidation):
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Request fields are invalid.")
	case errors.Is(err, ErrSessionRevoked):
		writeError(w, http.StatusUnauthorized, "SESSION_REVOKED", "Session has been revoked.")
	case errors.Is(err, ErrSessionExpired):
		writeError(w, http.StatusUnauthorized, "SESSION_EXPIRED", "Session has expired.")
	case errors.Is(err, ErrRebindRequired):
		writeError(w, http.StatusForbidden, "TOTP_REBIND_REQUIRED", "TOTP rebind is required.")
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "CONFLICT", "Account or company already exists.")
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found.")
	default:
		writeError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "Company, identifier, password, or authentication code is invalid.")
	}
}
func sessionError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrSessionRevoked) {
		writeError(w, http.StatusUnauthorized, "SESSION_REVOKED", "Session has been revoked.")
		return
	}
	writeError(w, http.StatusUnauthorized, "SESSION_EXPIRED", "Session has expired or is invalid.")
}
func internalError(w http.ResponseWriter) {
	writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error.")
}
func formatTime(value time.Time) string { return value.UTC().Format(time.RFC3339Nano) }
