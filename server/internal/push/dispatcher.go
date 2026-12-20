package push

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

const (
	defaultQueueSize   = 256
	defaultWorkerCount = 4
)

// PushTokenStore abstracts active iOS push token queries and invalid-token pruning.
type PushTokenStore interface {
	ListActivePushTokensByMember(ctx context.Context, memberID string) ([]model.DevicePushToken, error)
	DeleteDevicePushTokenByValue(ctx context.Context, token string) error
}

// APNsConfigStore abstracts reading company APNs credentials and recording delivery stats.
type APNsConfigStore interface {
	LoadAPNsCredentials(ctx context.Context, companyID string) (APNsCredentials, bool, error)
	RecordAPNsDelivery(ctx context.Context, companyID string, deviceID *string, status, detail string, at time.Time) error
}

// MemberReader reads conversation members and resolves human-readable sender names.
type MemberReader interface {
	ListConversationMembers(ctx context.Context, convID string) ([]c.Member, error)
	ResolveSenderName(ctx context.Context, memberID string) string
}

// DispatcherOptions configures the bounded asynchronous APNs message dispatcher.
type DispatcherOptions struct {
	Sender      *Sender
	Tokens      PushTokenStore
	Configs     APNsConfigStore
	Members     MemberReader
	Workers     int
	QueueSize   int
	SendTimeout time.Duration
	Now         func() time.Time
	OnComplete  func(companyID, deviceID string, res SendResult)
}

type messageJob struct {
	conv c.Conversation
	msg  c.Message
}

// Dispatcher asynchronously dispatches APNs notifications for newly created V2
// messages using a bounded worker pool so SendMessage is never blocked.
type Dispatcher struct {
	sender      *Sender
	tokens      PushTokenStore
	configs     APNsConfigStore
	members     MemberReader
	sendTimeout time.Duration
	now         func() time.Time
	onComplete  func(companyID, deviceID string, res SendResult)

	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan messageJob
	wg      sync.WaitGroup
	closeMu sync.Mutex
	closed  bool
}

// NewDispatcher starts a bounded worker pool for asynchronous APNs dispatch.
func NewDispatcher(opts DispatcherOptions) *Dispatcher {
	workers := opts.Workers
	if workers <= 0 {
		workers = defaultWorkerCount
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}
	timeout := opts.SendTimeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{
		sender:      opts.Sender,
		tokens:      opts.Tokens,
		configs:     opts.Configs,
		members:     opts.Members,
		sendTimeout: timeout,
		now:         nowFn,
		onComplete:  opts.OnComplete,
		ctx:         ctx,
		cancel:      cancel,
		queue:       make(chan messageJob, queueSize),
	}
	for range workers {
		d.wg.Add(1)
		go d.worker()
	}
	return d
}

// Enqueue schedules APNs push delivery without blocking the caller.
func (d *Dispatcher) Enqueue(conv c.Conversation, msg c.Message) {
	if d == nil || d.sender == nil || d.tokens == nil || d.configs == nil || d.members == nil {
		return
	}
	if msg.DeletedAt != nil || strings.TrimSpace(conv.CompanyID) == "" {
		return
	}
	d.closeMu.Lock()
	defer d.closeMu.Unlock()
	if d.closed {
		return
	}
	select {
	case d.queue <- messageJob{conv: conv, msg: msg}:
	default:
		slog.Warn("apns push queue full; dropping notification", "conversation_id", conv.ID, "message_id", msg.ID)
	}
}

// Stop stops accepting new jobs, drains queued work up to timeout, and waits for workers.
func (d *Dispatcher) Stop() {
	if d == nil {
		return
	}
	d.closeMu.Lock()
	if !d.closed {
		d.closed = true
		close(d.queue)
	}
	d.closeMu.Unlock()
	d.wg.Wait()
	d.cancel()
}

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for job := range d.queue {
		d.process(job)
	}
}

func (d *Dispatcher) process(job messageJob) {
	ctx, cancel := context.WithTimeout(d.ctx, d.sendTimeout)
	defer cancel()

	members, err := d.members.ListConversationMembers(ctx, job.conv.ID)
	if err != nil {
		return
	}

	// Collect active iOS push tokens for human conversation members other than the sender.
	var targets []model.DevicePushToken
	seenToken := make(map[string]struct{})
	for _, m := range members {
		if m.Actor.Kind != c.Human || m.Actor.ID == "" || m.Actor.ID == job.msg.Sender.ID {
			continue
		}
		toks, err := d.tokens.ListActivePushTokensByMember(ctx, m.Actor.ID)
		if err != nil {
			continue
		}
		for _, tok := range toks {
			if tok.Token == "" {
				continue
			}
			if _, dup := seenToken[tok.Token]; dup {
				continue
			}
			seenToken[tok.Token] = struct{}{}
			targets = append(targets, tok)
		}
	}
	if len(targets) == 0 {
		return
	}

	creds, configured, err := d.configs.LoadAPNsCredentials(ctx, job.conv.CompanyID)
	if err != nil || !configured || len(creds.P8KeyEnc) == 0 {
		return
	}

	senderName := d.members.ResolveSenderName(ctx, job.msg.Sender.ID)
	payload := BuildMessagePayload(job.conv, job.msg, senderName)

	for _, tok := range targets {
		env := strings.ToLower(strings.TrimSpace(tok.Environment))
		if env != EnvSandbox && env != EnvProduction {
			env = creds.Environment
		}
		topic := strings.TrimSpace(creds.Topic)
		if topic == "" {
			topic = strings.TrimSpace(tok.BundleID)
		}
		if topic == "" {
			continue
		}

		res := d.sender.Send(ctx, creds, tok.Token, env, topic, payload)
		if res.InvalidToken {
			_ = d.tokens.DeleteDevicePushTokenByValue(ctx, tok.Token)
		}
		status := "failed"
		if res.OK {
			status = "sent"
		}
		devID := tok.DeviceID
		_ = d.configs.RecordAPNsDelivery(ctx, job.conv.CompanyID, &devID, status, res.Detail, d.now())
		if d.onComplete != nil {
			d.onComplete(job.conv.CompanyID, devID, res)
		}
	}
}
