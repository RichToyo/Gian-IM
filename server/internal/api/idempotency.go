package api

import (
	"bytes"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

const (
	HeaderIdempotencyKey   = "Idempotency-Key"
	HeaderIdempotentReplay = "X-Idempotent-Replayed"
	IdempotencyTTL         = 7 * 24 * time.Hour
)

var idempotencyKeyRegex = regexp.MustCompile(`^[A-Za-z0-9._~:-]{1,128}$`)

type inflightEntry struct {
	mu   sync.Mutex
	refs int
}

type idempotencyLocks struct {
	mu    sync.Mutex
	locks map[string]*inflightEntry
}

func newIdempotencyLocks() *idempotencyLocks {
	return &idempotencyLocks{locks: make(map[string]*inflightEntry)}
}

func (l *idempotencyLocks) lock(key string) func() {
	l.mu.Lock()
	e := l.locks[key]
	if e == nil {
		e = &inflightEntry{}
		l.locks[key] = e
	}
	e.refs++
	l.mu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		l.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(l.locks, key)
		}
		l.mu.Unlock()
	}
}

type captureResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newCaptureResponseWriter() *captureResponseWriter {
	return &captureResponseWriter{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (w *captureResponseWriter) Header() http.Header         { return w.header }
func (w *captureResponseWriter) WriteHeader(code int)        { w.status = code }
func (w *captureResponseWriter) Write(p []byte) (int, error) { return w.body.Write(p) }

// withIdempotency wraps an authenticated mutating POST handler with optional
// persistent Idempotency-Key support for safe local-first outbox flush retries.
// When the Idempotency-Key header is omitted, the handler runs directly with zero changes.
func (s *Server) withIdempotency(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawKey := strings.TrimSpace(r.Header.Get(HeaderIdempotencyKey))
		if rawKey == "" {
			next(w, r)
			return
		}
		if !idempotencyKeyRegex.MatchString(rawKey) {
			WriteError(w, model.NewError(model.CodeInvalidArgument, "Idempotency-Key must be 1..128 printable URL-safe ASCII characters."))
			return
		}

		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			WriteError(w, model.NewError(model.CodeAuthMissingHeaders, "Authentication required."))
			return
		}

		// Read and restore raw body to compute deterministic request hash.
		var bodyBytes []byte
		if r.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, auth.MaxRequestBodyBytes+1))
			_ = r.Body.Close()
			if err != nil {
				WriteError(w, model.WrapError(model.CodeInvalidArgument, "Failed to read request body.", err))
				return
			}
			if len(bodyBytes) > auth.MaxRequestBodyBytes {
				WriteError(w, model.NewError(model.CodePayloadTooLarge, "Request body exceeds maximum allowed size."))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
		reqHash := auth.BodySHA256Hex(bodyBytes)
		scopeKey := p.Device.ID + "|" + r.Method + "|" + r.URL.Path + "|" + rawKey

		unlock := s.idempLocks.lock(scopeKey)
		defer unlock()

		existing, err := s.store.GetIdempotencyRecord(r.Context(), p.Device.ID, r.Method, r.URL.Path, rawKey)
		if err != nil {
			WriteError(w, err)
			return
		}
		if existing != nil {
			if existing.RequestHash != reqHash {
				WriteError(w, model.NewError(model.CodeIdempotencyConflict, "Idempotency-Key was reused with a different request payload."))
				return
			}
			replayStatus := existing.StatusCode
			if replayStatus == http.StatusCreated {
				replayStatus = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set(HeaderIdempotentReplay, "true")
			w.WriteHeader(replayStatus)
			_, _ = w.Write(existing.ResponseBody)
			return
		}

		capW := newCaptureResponseWriter()
		next(capW, r)

		// Persist only successful 2xx responses so transient 4xx/5xx errors remain retryable.
		if capW.status >= 200 && capW.status < 300 {
			_ = s.store.SaveIdempotencyRecord(r.Context(), store.IdempotencyRecord{
				DeviceID:       p.Device.ID,
				Method:         r.Method,
				Path:           r.URL.Path,
				IdempotencyKey: rawKey,
				RequestHash:    reqHash,
				StatusCode:     capW.status,
				ResponseBody:   append([]byte(nil), capW.body.Bytes()...),
				ExpiresAt:      time.Now().UTC().Add(IdempotencyTTL),
			})
		}

		for k, vals := range capW.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(capW.status)
		_, _ = w.Write(capW.body.Bytes())
	}
}
