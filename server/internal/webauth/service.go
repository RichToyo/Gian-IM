package webauth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
)

var handlePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

type Service struct {
	store     Store
	config    Config
	limiter   *loginLimiter
	dummyHash string
}

func NewService(store Store, config Config) (*Service, error) {
	if store == nil {
		return nil, errors.New("webauth: nil store")
	}
	if len(config.TrustedOrigins) == 0 {
		return nil, errors.New("webauth: at least one trusted Origin is required")
	}
	origins := make(map[string]struct{}, len(config.TrustedOrigins))
	for _, origin := range config.TrustedOrigins {
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if origin == "" || strings.Contains(origin, "*") {
			return nil, errors.New("webauth: Origins must be exact and non-empty")
		}
		origins[origin] = struct{}{}
	}
	config.TrustedOrigins = config.TrustedOrigins[:0]
	for origin := range origins {
		config.TrustedOrigins = append(config.TrustedOrigins, origin)
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	if config.LoginMaxAttempts <= 0 {
		config.LoginMaxAttempts = DefaultRateLimit
	}
	if config.LoginWindow <= 0 {
		config.LoginWindow = DefaultRateWindow
	}
	dummy, err := HashPassword("not-a-real-user-password")
	if err != nil {
		return nil, err
	}
	return &Service{store: store, config: config, dummyHash: dummy, limiter: newLoginLimiter(config.LoginMaxAttempts, config.LoginWindow, config.Now)}, nil
}

func (s *Service) Store() Store   { return s.store }
func (s *Service) Now() time.Time { return s.config.Now().UTC() }

func (s *Service) BootstrapRequired(ctx context.Context) (bool, error) {
	return s.store.BootstrapRequired(ctx)
}

func (s *Service) VerifyBootstrapToken(ctx context.Context, token string) (Setup, error) {
	required, err := s.store.BootstrapRequired(ctx)
	if err != nil {
		return Setup{}, err
	}
	if !required {
		return Setup{}, ErrAlreadyInitialized
	}
	if strings.TrimSpace(token) == "" {
		return Setup{}, ErrValidation
	}
	return s.store.VerifyBootstrapToken(ctx, HashToken(strings.TrimSpace(token)), s.Now())
}

func (s *Service) VerifyInvite(ctx context.Context, invite string) (Setup, error) {
	if strings.TrimSpace(invite) == "" {
		return Setup{}, ErrInviteInvalid
	}
	return s.store.VerifyInvite(ctx, HashToken(strings.ToUpper(strings.TrimSpace(invite))), s.Now())
}

func validateAccount(in AccountInput, bootstrap bool) error {
	if bootstrap && (strings.TrimSpace(in.CompanyName) == "" || len(in.CompanyName) > 128) {
		return ErrValidation
	}
	if strings.TrimSpace(in.DisplayName) == "" || len(in.DisplayName) > 128 || !handlePattern.MatchString(in.Handle) {
		return ErrValidation
	}
	return nil
}

func (s *Service) CompleteAccount(ctx context.Context, setupID string, in AccountInput) (Identity, error) {
	setup, err := s.store.GetSetup(ctx, setupID)
	if err != nil || s.Now().After(setup.ExpiresAt) {
		return Identity{}, ErrValidation
	}
	if err := validateAccount(in, setup.Kind == "bootstrap"); err != nil {
		return Identity{}, err
	}
	return s.store.CompleteAccount(ctx, setupID, in)
}

func (s *Service) SetupTOTP(ctx context.Context, setupID string, session *AuthContext) (secret, otpauth string, err error) {
	secret, err = NewTOTPSecret()
	if err != nil {
		return "", "", err
	}
	if setupID != "" {
		if session != nil {
			return "", "", ErrValidation
		}
		setup, err := s.store.GetSetup(ctx, setupID)
		if err != nil || s.Now().After(setup.ExpiresAt) {
			return "", "", ErrValidation
		}
		identity, err := s.identityForSetup(ctx, setup)
		if err != nil {
			return "", "", err
		}
		if err := s.store.SetSetupSecret(ctx, setupID, secret); err != nil {
			return "", "", err
		}
		return secret, OTPAuthURL(identity.Company.Name, identity.Handle, secret), nil
	}
	if session == nil || !session.Identity.MustRebindTOTP {
		return "", "", ErrValidation
	}
	if err := s.store.BeginRebind(ctx, session.Identity.ID, secret); err != nil {
		return "", "", err
	}
	return secret, OTPAuthURL(session.Identity.Company.Name, session.Identity.Handle, secret), nil
}

func (s *Service) identityForSetup(ctx context.Context, setup Setup) (Identity, error) {
	return s.store.FindIdentityByID(ctx, setup.IdentityID)
}

func (s *Service) ConfirmTOTP(ctx context.Context, setupID string, session *AuthContext, code, ip, userAgent string) (ConfirmResult, []string, string, string, error) {
	var identityID string
	var secret string
	var setup *Setup
	if setupID != "" {
		value, err := s.store.GetSetup(ctx, setupID)
		if err != nil || s.Now().After(value.ExpiresAt) || value.Secret == "" {
			return ConfirmResult{}, nil, "", "", ErrInvalidCredentials
		}
		setup = &value
		identity, err := s.identityForSetup(ctx, value)
		if err != nil {
			return ConfirmResult{}, nil, "", "", err
		}
		identityID, secret = identity.ID, value.Secret
	} else {
		if session == nil || session.Identity.TOTPPendingSecret == "" {
			return ConfirmResult{}, nil, "", "", ErrInvalidCredentials
		}
		identityID, secret = session.Identity.ID, session.Identity.TOTPPendingSecret
	}
	step, ok := MatchTOTP(secret, code, s.Now())
	if !ok {
		return ConfirmResult{}, nil, "", "", ErrInvalidCredentials
	}
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		return ConfirmResult{}, nil, "", "", err
	}
	var newSession *Session
	var token, csrf string
	if setup != nil || session != nil {
		created, rawToken, rawCSRF, err := s.newSession(identityID, false, ip, userAgent)
		if err != nil {
			return ConfirmResult{}, nil, "", "", err
		}
		newSession, token, csrf = &created, rawToken, rawCSRF
	}
	result, err := s.store.ConfirmTOTP(ctx, identityID, setupIDPtr(setup), secret, step, codes, newSession, s.Now())
	if err != nil {
		return ConfirmResult{}, nil, "", "", err
	}
	return result, codes, token, csrf, nil
}

func setupIDPtr(setup *Setup) *string {
	if setup == nil {
		return nil
	}
	return &setup.ID
}

func (s *Service) Login(ctx context.Context, company string, identifier *string, password string, totpCode, recoveryCode *string, ip, userAgent string) (LoginResult, string, string, error) {
	if strings.TrimSpace(company) == "" || (totpCode == nil) == (recoveryCode == nil) {
		return LoginResult{}, "", "", ErrInvalidCredentials
	}
	key := strings.ToLower(strings.TrimSpace(company)) + "|" + strings.ToLower(stringValue(identifier)) + "|" + ip
	if retry := s.limiter.retryAfter(key); retry > 0 {
		return LoginResult{}, "", "", &RateLimitError{RetryAfter: retry}
	}
	s.limiter.record(key)
	identity, err := s.store.FindIdentity(ctx, company, identifier)
	if err != nil {
		VerifyPassword(s.dummyHash, password)
		return LoginResult{}, "", "", ErrInvalidCredentials
	}
	if !VerifyPassword(identity.PasswordHash, password) {
		s.recordFailure(ctx, identity.ID)
		return LoginResult{}, "", "", ErrInvalidCredentials
	}
	var recoveryHash *string
	if totpCode != nil {
		step, ok := MatchTOTP(identity.TOTPSecret, *totpCode, s.Now())
		if !ok || (identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep) {
			s.recordFailure(ctx, identity.ID)
			return LoginResult{}, "", "", ErrInvalidCredentials
		}
		// CompleteLogin enforces replay protection again inside its transaction.
		recoveryHash = nil
	} else {
		normalized := NormalizeRecoveryCode(*recoveryCode)
		if len(normalized) != 10 {
			s.recordFailure(ctx, identity.ID)
			return LoginResult{}, "", "", ErrInvalidCredentials
		}
		hash := HashToken(normalized)
		recoveryHash = &hash
	}
	session, token, csrf, err := s.newSession(identity.ID, recoveryHash != nil, ip, userAgent)
	if err != nil {
		return LoginResult{}, "", "", err
	}
	codeValue := ""
	if totpCode != nil {
		codeValue = *totpCode
	}
	if err := s.store.CompleteLogin(ctx, identity.ID, recoveryHash, session, s.Now(), codeValue); err != nil {
		s.recordFailure(ctx, identity.ID)
		return LoginResult{}, "", "", err
	}
	s.limiter.reset(key)
	identity.MustRebindTOTP = recoveryHash != nil
	return LoginResult{Session: session, Identity: identity, CSRFToken: csrf}, token, csrf, nil
}

func (s *Service) recordFailure(ctx context.Context, identityID string) {
	count, err := s.store.RecordLoginFailure(ctx, identityID, s.Now())
	if err == nil && count >= 5 && count%5 == 0 {
		_ = s.store.InsertSecurityNotice(ctx, identityID, "failed_logins", fmt.Sprintf("%d repeated failed Web login attempts", count), s.Now())
	}
}

type RateLimitError struct{ RetryAfter int }

func (e *RateLimitError) Error() string { return "rate limited" }

func (s *Service) newSession(identityID string, restricted bool, ip, userAgent string) (Session, string, string, error) {
	token, err := NewOpaqueToken()
	if err != nil {
		return Session{}, "", "", err
	}
	csrf, err := NewOpaqueToken()
	if err != nil {
		return Session{}, "", "", err
	}
	id, err := NewOpaqueToken()
	if err != nil {
		return Session{}, "", "", err
	}
	now := s.Now()
	csrf = token
	return Session{ID: HashToken(id)[:32], IdentityID: identityID, TokenHash: HashToken(token), CSRFHash: HashToken(csrf), Restricted: restricted, CreatedAt: now, LastActiveAt: now, ExpiresAt: now.Add(IdleExpiry), AbsoluteExpiresAt: now.Add(AbsoluteExpiry), IP: ip, UserAgent: userAgent}, token, csrf, nil
}

func (s *Service) Authenticate(ctx context.Context, token string, touch bool) (*AuthContext, error) {
	if token == "" {
		return nil, ErrSessionExpired
	}
	session, identity, err := s.store.GetSession(ctx, HashToken(token), s.Now(), touch)
	if err != nil {
		return nil, err
	}
	return &AuthContext{Session: session, Identity: identity, CSRFToken: token}, nil
}

func (s *Service) Refresh(ctx context.Context, auth *AuthContext, ip, userAgent string) (*AuthContext, string, string, error) {
	if auth.Session.Restricted {
		return nil, "", "", ErrRebindRequired
	}
	session, token, csrf, err := s.newSession(auth.Identity.ID, false, ip, userAgent)
	if err != nil {
		return nil, "", "", err
	}
	session.CreatedAt = auth.Session.CreatedAt
	session.AbsoluteExpiresAt = auth.Session.AbsoluteExpiresAt
	if err := s.store.RotateSession(ctx, auth.Session.TokenHash, session, s.Now()); err != nil {
		return nil, "", "", err
	}
	auth.Session = session
	return auth, token, csrf, nil
}

func (s *Service) Logout(ctx context.Context, auth *AuthContext) error {
	return s.store.RevokeSession(ctx, auth.Session.TokenHash, s.Now())
}

func (s *Service) RevokeAll(ctx context.Context, auth *AuthContext) error {
	return s.store.RevokeAll(ctx, auth.Identity.ID, s.Now())
}

func (s *Service) ChangePassword(ctx context.Context, auth *AuthContext, currentPassword, newPassword string) error {
	if auth == nil || currentPassword == "" || !VerifyPassword(auth.Identity.PasswordHash, currentPassword) {
		return ErrInvalidCredentials
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return ErrValidation
	}
	return s.store.UpdatePassword(ctx, auth.Identity.ID, hash, auth.Session.ID, s.Now())
}

func (s *Service) VerifyTOTP(ctx context.Context, userID, code string) error {
	identity, err := s.store.FindIdentityByID(ctx, userID)
	if err != nil {
		return ErrInvalidCredentials
	}
	step, ok := MatchTOTP(identity.TOTPSecret, code, s.Now())
	if !ok || (identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep) {
		return ErrInvalidCredentials
	}
	return s.store.RegenerateRecovery(ctx, identity.ID, "", step, nil, s.Now())
}

func VerifyTOTP(ctx context.Context, store Store, userID, code string, at time.Time) error {
	identity, err := store.FindIdentityByID(ctx, userID)
	if err != nil {
		return ErrInvalidCredentials
	}
	step, ok := MatchTOTP(identity.TOTPSecret, code, at)
	if !ok || (identity.TOTPLastStep != nil && step <= *identity.TOTPLastStep) {
		return ErrInvalidCredentials
	}
	return store.RegenerateRecovery(ctx, identity.ID, "", step, nil, at)
}

func (s *Service) Rebind(ctx context.Context, auth *AuthContext, password, code string) (string, string, error) {
	if !VerifyPassword(auth.Identity.PasswordHash, password) {
		return "", "", ErrInvalidCredentials
	}
	if !auth.Session.Restricted {
		step, ok := MatchTOTP(auth.Identity.TOTPSecret, code, s.Now())
		if !ok || (auth.Identity.TOTPLastStep != nil && step <= *auth.Identity.TOTPLastStep) {
			return "", "", ErrInvalidCredentials
		}
		if err := s.store.RegenerateRecovery(ctx, auth.Identity.ID, "", step, nil, s.Now()); err != nil {
			return "", "", err
		}
	}
	secret, err := NewTOTPSecret()
	if err != nil {
		return "", "", err
	}
	if err := s.store.BeginRebind(ctx, auth.Identity.ID, secret); err != nil {
		return "", "", err
	}
	return secret, OTPAuthURL(auth.Identity.Company.Name, auth.Identity.Handle, secret), nil
}

func (s *Service) RegenerateRecovery(ctx context.Context, auth *AuthContext, password, code string) ([]string, error) {
	if !VerifyPassword(auth.Identity.PasswordHash, password) {
		return nil, ErrInvalidCredentials
	}
	step, ok := MatchTOTP(auth.Identity.TOTPSecret, code, s.Now())
	if !ok || (auth.Identity.TOTPLastStep != nil && step <= *auth.Identity.TOTPLastStep) {
		return nil, ErrInvalidCredentials
	}
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		return nil, err
	}
	if err := s.store.RegenerateRecovery(ctx, auth.Identity.ID, "", step, codes, s.Now()); err != nil {
		return nil, err
	}
	return codes, nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type loginAttempt struct{ hits []time.Time }
type loginLimiter struct {
	mu       sync.Mutex
	max      int
	window   time.Duration
	now      func() time.Time
	attempts map[string][]time.Time
}

func newLoginLimiter(max int, window time.Duration, now func() time.Time) *loginLimiter {
	return &loginLimiter{max: max, window: window, now: now, attempts: make(map[string][]time.Time)}
}
func (l *loginLimiter) prune(key string) []time.Time {
	cutoff := l.now().Add(-l.window)
	kept := l.attempts[key][:0]
	for _, hit := range l.attempts[key] {
		if hit.After(cutoff) {
			kept = append(kept, hit)
		}
	}
	l.attempts[key] = kept
	return kept
}
func (l *loginLimiter) retryAfter(key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	hits := l.prune(key)
	if len(hits) < l.max {
		return 0
	}
	return max(1, int(math.Ceil(hits[0].Add(l.window).Sub(l.now()).Seconds())))
}
func (l *loginLimiter) record(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	hits := l.prune(key)
	l.attempts[key] = append(hits, l.now())
}
func (l *loginLimiter) reset(key string) { l.mu.Lock(); delete(l.attempts, key); l.mu.Unlock() }
