// Package sdk is Gian's entry point to the shared Go IM domain.
package sdk

import (
	"context"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
)

type Client interface {
	core.API
	Subscribe(context.Context) (<-chan c.Event, error)
	CanSendOffline(ctx context.Context, convID string) (bool, error)
}

type LocalOptions struct {
	CompanyID   string // Subscription scope, not an authorization boundary.
	LocalHostID string
}
type local struct {
	*core.Service
	opts LocalOptions
}

// NewLocal wraps a trusted service. The caller owns the SQLite store and
// cancels subscriptions before closing it. This is not a cloud outbox.
func NewLocal(service *core.Service, opts LocalOptions) Client {
	return &local{service, opts}
}

func (l *local) CanSendOffline(ctx context.Context, id string) (bool, error) {
	v, err := l.GetConversation(ctx, id)
	if err != nil {
		return false, err
	}
	if v.CompanyID != l.opts.CompanyID || v.Archived {
		return false, nil
	}
	members, err := l.ListMembers(ctx, id)
	if err != nil {
		return false, err
	}
	return c.IsLocalFallbackEligible(members, l.opts.LocalHostID), nil
}

// Subscribe streams new commits through this service, starting at the current
// watermark. Slow readers catch up from the log without blocking writers.
// Cancellation or a store read failure closes the stream; resume with ListEvents.
func (l *local) Subscribe(ctx context.Context) (<-chan c.Event, error) {
	company := l.opts.CompanyID
	if company == "" {
		return nil, &c.Error{Code: c.Invalid, Message: "subscription company required"}
	}
	after, err := l.LatestSeq(ctx, company)
	if err != nil {
		return nil, err
	}
	out := make(chan c.Event)
	go func() {
		defer close(out)
		const page = 64
		for {
			changed := l.Changed()
			batch, err := l.ListEvents(ctx, company, after, page)
			if err != nil {
				return
			}
			for _, e := range batch {
				select {
				case <-ctx.Done():
					return
				case out <- e:
					after = e.Seq
				}
			}
			if len(batch) < page {
				select {
				case <-ctx.Done():
					return
				case <-changed:
				}
			}
		}
	}()
	return out, nil
}
