package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/gorilla/websocket"
)

// AuthProvider obtains a current bearer token for each remote connection.
// Credentials stay in Gian and must never be persisted in the offline queue.
type AuthProvider interface {
	Token(context.Context) (string, error)
}

// OfflineQueue is a durable, account-scoped FIFO supplied by Gian. Enqueue
// persists the pending send before bot wake. Replay Head unchanged until
// acknowledged or terminally rejected. Complete records that outcome and
// removes only the matching head; retryable errors leave the head in place.
type OfflineQueue interface {
	Enqueue(context.Context, c.SendMessageCmd) error
	Head(context.Context) (cmd c.SendMessageCmd, ok bool, err error)
	Complete(ctx context.Context, clientMsgID string, terminal *c.Error) error
}

type RemoteConfig struct {
	BaseURL string
	Auth    AuthProvider
	// SignRequest is an alternative to bearer auth for signed device requests.
	SignRequest func(*http.Request, []byte) error
	HTTPClient  *http.Client
	Queue       OfflineQueue
	LocalHostID string
	OnPending   func(c.Message)
	OnFailed    func(c.SendMessageCmd, *c.Error)
	OnDelivered func(c.Message)
}

// Remote is bound to one account and server. Never share queues across accounts.
type Remote struct {
	cfg     RemoteConfig
	http    *http.Client
	sends   sync.Mutex
	mu      sync.Mutex
	members map[string][]c.Member
	version map[string]uint64
}

var _ Client = (*Remote)(nil)

func NewRemote(cfg RemoteConfig) (*Remote, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || (cfg.Auth == nil) == (cfg.SignRequest == nil) {
		return nil, &c.Error{Code: c.Invalid, Message: "expected HTTP base URL and one authentication provider"}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	client := http.Client{Timeout: 30 * time.Second}
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Remote{cfg: cfg, http: &client, members: make(map[string][]c.Member), version: make(map[string]uint64)}, nil
}

func (r *Remote) request(ctx context.Context, path string, body any) (*http.Request, error) {
	method := http.MethodGet
	var data []byte
	var err error
	if body != nil {
		method = http.MethodPost
		data, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.BaseURL+"/v2/"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if r.cfg.SignRequest != nil {
		err = r.cfg.SignRequest(req, data)
	} else {
		var token string
		token, err = r.cfg.Auth.Token(ctx)
		if err == nil && token == "" {
			err = &c.Error{Code: c.Unauthenticated, Message: "empty bearer token"}
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, err
}

type rejected struct{ reason *c.Error }

func (e *rejected) Error() string { return e.reason.Error() }
func (e *rejected) Unwrap() error { return e.reason }

func responseError(res *http.Response) error {
	var e c.Error
	json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&e)
	if res.StatusCode < 400 || res.StatusCode >= 500 {
		if e.Code != c.Internal && e.Code != c.Unavailable {
			e = c.Error{Code: c.Unavailable, Message: res.Status}
		}
		return &e
	}
	if e.Code == "" || e.Retryable() {
		e = c.Error{Code: c.Invalid, Message: res.Status}
	}
	return &rejected{reason: &e}
}

func network(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &c.Error{Code: c.Network, Message: "remote transport failed"}
}

func retryable(err error) bool {
	var e *c.Error
	return errors.As(err, &e) && e.Retryable()
}

func (r *Remote) call(ctx context.Context, path string, body, out any) error {
	req, err := r.request(ctx, path, body)
	if err != nil {
		return err
	}
	res, err := r.http.Do(req)
	if err != nil {
		return network(ctx)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return responseError(res)
	}
	if out == nil {
		out = new(any)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return network(ctx)
	}
	return nil
}

func (r *Remote) mutate(ctx context.Context, path string, body any, out any) error {
	err := r.call(ctx, path, body, out)
	if retryable(err) {
		return offline()
	}
	return err
}

func offline() error {
	return &c.Error{Code: c.OfflineUnsupported, Message: "operation not supported offline"}
}

func (r *Remote) Subscribe(ctx context.Context) (<-chan c.Event, error) {
	req, err := r.request(ctx, "ws", nil)
	if err != nil {
		return nil, err
	}
	conn, res, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(req.URL.String(), "http"), req.Header)
	if err != nil {
		if res != nil {
			defer res.Body.Close()
			return nil, responseError(res)
		}
		return nil, network(ctx)
	}
	out := make(chan c.Event)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	go func() {
		defer stop()
		defer close(out)
		defer conn.Close()
		for {
			var e c.Event
			if conn.ReadJSON(&e) != nil {
				return
			}
			r.observe(e)
			select {
			case <-ctx.Done():
				return
			case out <- e:
			}
		}
	}()
	return out, nil
}
