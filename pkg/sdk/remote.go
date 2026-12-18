package sdk

import (
	"context"
	"errors"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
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
	BaseURL     string
	Auth        AuthProvider
	Queue       OfflineQueue
	LocalHostID string
}

var ErrRemoteNotImplemented = errors.New("remote HTTP and WebSocket transport requires Phase 2")

// NewRemote reserves the Phase 2 transport boundary. Never silently substitute
// local writes when a remote client cannot be constructed.
func NewRemote(cfg RemoteConfig) (Client, error) { return nil, ErrRemoteNotImplemented }
