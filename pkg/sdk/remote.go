package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/gorilla/websocket"
)

type asBotCtxKey struct{}

// WithAsBot attaches a bot member ID for GET/attachment requests that do not carry an Actor struct.
func WithAsBot(ctx context.Context, botID string) context.Context {
	return context.WithValue(ctx, asBotCtxKey{}, strings.TrimSpace(botID))
}

func actorFromBody(body any) c.Actor {
	switch cmd := body.(type) {
	case c.CreateConversationCmd:
		return cmd.Actor
	case *c.CreateConversationCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.GetOrCreateDMCmd:
		return cmd.Actor
	case *c.GetOrCreateDMCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.JoinConversationCmd:
		return cmd.Actor
	case *c.JoinConversationCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.UpdateConversationCmd:
		return cmd.Actor
	case *c.UpdateConversationCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.DeleteConversationCmd:
		return cmd.Actor
	case *c.DeleteConversationCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.UpsertMemberCmd:
		return cmd.Actor
	case *c.UpsertMemberCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.RemoveMemberCmd:
		return cmd.Actor
	case *c.RemoveMemberCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SendMessageCmd:
		return cmd.Actor
	case *c.SendMessageCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.EditMessageCmd:
		return cmd.Actor
	case *c.EditMessageCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.DeleteMessageCmd:
		return cmd.Actor
	case *c.DeleteMessageCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.ToggleReactionCmd:
		return cmd.Actor
	case *c.ToggleReactionCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SetPinCmd:
		return cmd.Actor
	case *c.SetPinCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.MarkReadCmd:
		return cmd.Actor
	case *c.MarkReadCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.MarkThreadReadCmd:
		return cmd.Actor
	case *c.MarkThreadReadCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.MarkAllThreadsReadCmd:
		return cmd.Actor
	case *c.MarkAllThreadsReadCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SetThreadFollowCmd:
		return cmd.Actor
	case *c.SetThreadFollowCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SetSavedCmd:
		return cmd.Actor
	case *c.SetSavedCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SetSavedDoneCmd:
		return cmd.Actor
	case *c.SetSavedDoneCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.SaveDraftCmd:
		return cmd.Actor
	case *c.SaveDraftCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.PublishAskCmd:
		return cmd.Actor
	case *c.PublishAskCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.AnswerAskCmd:
		return cmd.Actor
	case *c.AnswerAskCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.AckAskCmd:
		return cmd.Actor
	case *c.AckAskCmd:
		if cmd != nil {
			return cmd.Actor
		}
	case c.CancelAskCmd:
		return cmd.Actor
	case *c.CancelAskCmd:
		if cmd != nil {
			return cmd.Actor
		}
	}
	return c.Actor{}
}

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

func (r *Remote) applyAuth(ctx context.Context, req *http.Request, data []byte, botID string) error {
	if strings.TrimSpace(botID) == "" {
		if ctxBot, ok := ctx.Value(asBotCtxKey{}).(string); ok {
			botID = strings.TrimSpace(ctxBot)
		}
	}
	if botID != "" {
		req.Header.Set(c.HeaderAsBotID, botID)
	}
	if r.cfg.SignRequest != nil {
		return r.cfg.SignRequest(req, data)
	}
	token, err := r.cfg.Auth.Token(ctx)
	if err == nil && token == "" {
		err = &c.Error{Code: c.Unauthenticated, Message: "empty bearer token"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return err
}

func (r *Remote) request(ctx context.Context, path string, body any) (*http.Request, error) {
	method := http.MethodGet
	var data []byte
	var err error
	var botID string
	if body != nil {
		method = http.MethodPost
		if actor := actorFromBody(body); actor.Kind == c.Bot && strings.TrimSpace(actor.ID) != "" {
			botID = strings.TrimSpace(actor.ID)
		}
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
	return req, r.applyAuth(ctx, req, data, botID)
}

func (r *Remote) UploadAttachment(ctx context.Context, convID, filename string, content io.Reader) (c.AttachmentRef, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		return c.AttachmentRef{}, err
	}
	if _, err := io.Copy(part, content); err != nil {
		return c.AttachmentRef{}, err
	}
	if err := mw.Close(); err != nil {
		return c.AttachmentRef{}, err
	}
	data := buf.Bytes()
	q := url.Values{"conversation_id": {convID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.BaseURL+"/v2/attachments/upload?"+q.Encode(), bytes.NewReader(data))
	if err != nil {
		return c.AttachmentRef{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if err := r.applyAuth(ctx, req, data, ""); err != nil {
		return c.AttachmentRef{}, err
	}
	res, err := r.http.Do(req)
	if err != nil {
		return c.AttachmentRef{}, network(ctx)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return c.AttachmentRef{}, responseError(res)
	}
	var ref c.AttachmentRef
	if err := json.NewDecoder(res.Body).Decode(&ref); err != nil {
		return c.AttachmentRef{}, network(ctx)
	}
	return ref, nil
}

func (r *Remote) DownloadAttachment(ctx context.Context, convID, attachmentID string) (c.AttachmentRef, io.ReadCloser, error) {
	q := url.Values{"conversation_id": {convID}, "attachment_id": {attachmentID}}
	req, err := r.request(ctx, "attachments/download?"+q.Encode(), nil)
	if err != nil {
		return c.AttachmentRef{}, nil, err
	}
	res, err := r.http.Do(req)
	if err != nil {
		return c.AttachmentRef{}, nil, network(ctx)
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		return c.AttachmentRef{}, nil, responseError(res)
	}
	var size int64
	if cl := res.Header.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil {
			size = n
		}
	}
	var name string
	if cd := res.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			name = params["filename"]
		}
	}
	ref := c.AttachmentRef{
		ID:          attachmentID,
		Name:        name,
		ContentType: res.Header.Get("Content-Type"),
		Size:        size,
	}
	return ref, res.Body, nil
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
