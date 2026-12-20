package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// SocketModeEnvelope represents a top-level Slack Socket Mode WebSocket frame.
type SocketModeEnvelope struct {
	EnvelopeID             string          `json:"envelope_id"`
	Type                   string          `json:"type"`
	Payload                json.RawMessage `json:"payload"`
	AcceptsResponsePayload bool            `json:"accepts_response_payload"`
	Reason                 string          `json:"reason,omitempty"`
}

// EventsAPIWrapper wraps the inner event inside an events_api Socket Mode payload.
type EventsAPIWrapper struct {
	Type    string          `json:"type"`
	EventID string          `json:"event_id"`
	Event   json.RawMessage `json:"event"`
}

// SlackFile represents a file attached to a Slack message event.
type SlackFile struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Mimetype           string `json:"mimetype"`
	Size               int64  `json:"size"`
	URLPrivate         string `json:"url_private"`
	URLPrivateDownload string `json:"url_private_download"`
}

// SlackMessagePayload represents a nested message object inside message_changed events.
type SlackMessagePayload struct {
	Type     string      `json:"type"`
	Subtype  string      `json:"subtype"`
	User     string      `json:"user"`
	BotID    string      `json:"bot_id"`
	Text     string      `json:"text"`
	TS       string      `json:"ts"`
	ThreadTS string      `json:"thread_ts"`
	Files    []SlackFile `json:"files"`
}

// SlackReactionItem represents the target item in reaction_added / reaction_removed events.
type SlackReactionItem struct {
	Type    string `json:"type"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// SlackEvent represents the union of Slack Events API fields handled by the bridge.
type SlackEvent struct {
	Type            string               `json:"type"`
	Subtype         string               `json:"subtype"`
	Channel         string               `json:"channel"`
	ChannelType     string               `json:"channel_type"`
	User            string               `json:"user"`
	BotID           string               `json:"bot_id"`
	Text            string               `json:"text"`
	TS              string               `json:"ts"`
	EventTS         string               `json:"event_ts"`
	ThreadTS        string               `json:"thread_ts"`
	DeletedTS       string               `json:"deleted_ts"`
	Files           []SlackFile          `json:"files"`
	Message         *SlackMessagePayload `json:"message,omitempty"`
	PreviousMessage *SlackMessagePayload `json:"previous_message,omitempty"`
	Reaction        string               `json:"reaction"`
	Item            *SlackReactionItem   `json:"item,omitempty"`
}

// SocketModeRunner connects to Slack Socket Mode, ACKs every envelope immediately,
// dispatches events_api frames, and reconnects automatically on disconnect or refresh.
type SocketModeRunner struct {
	label     string
	slack     *SlackClient
	dialer    *websocket.Dialer
	logger    *log.Logger
	onEvent   func(context.Context, SlackEvent)
	onConnect func()
}

// NewSocketModeRunner creates a SocketModeRunner.
func NewSocketModeRunner(slackClient *SlackClient, logger *log.Logger, onEvent func(context.Context, SlackEvent)) *SocketModeRunner {
	return NewNamedSocketModeRunner("slack-ws", slackClient, logger, onEvent)
}

// NewNamedSocketModeRunner creates a SocketModeRunner with a custom log tag (never containing secrets).
func NewNamedSocketModeRunner(label string, slackClient *SlackClient, logger *log.Logger, onEvent func(context.Context, SlackEvent)) *SocketModeRunner {
	if logger == nil {
		logger = log.Default()
	}
	if label == "" {
		label = "slack-ws"
	}
	return &SocketModeRunner{
		label:   label,
		slack:   slackClient,
		dialer:  websocket.DefaultDialer,
		logger:  logger,
		onEvent: onEvent,
	}
}

// Run blocks until ctx is cancelled, maintaining an auto-reconnecting Socket Mode connection.
func (r *SocketModeRunner) Run(ctx context.Context) error {
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		refreshRequested, err := r.runOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if refreshRequested {
			backoff = time.Second
			continue
		}
		if err != nil {
			r.logger.Printf("[%s] disconnected: %v (reconnecting in %s)", r.label, err, backoff)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (r *SocketModeRunner) runOnce(ctx context.Context) (bool, error) {
	wsURL, err := r.slack.OpenSocketModeConnection(ctx)
	if err != nil {
		return false, err
	}
	conn, _, err := r.dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stop()

	var writeMu sync.Mutex
	ack := func(envelopeID string) error {
		if envelopeID == "" {
			return nil
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return conn.WriteJSON(map[string]string{"envelope_id": envelopeID})
	}

	if r.onConnect != nil {
		r.onConnect()
	}

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		var env SocketModeEnvelope
		if err := conn.ReadJSON(&env); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		// Immediately acknowledge every envelope that carries an envelope_id.
		if env.EnvelopeID != "" {
			if err := ack(env.EnvelopeID); err != nil {
				return false, err
			}
		}

		switch env.Type {
		case "hello":
			r.logger.Printf("[%s] socket mode connected", r.label)
		case "disconnect":
			r.logger.Printf("[%s] disconnect frame received (reason=%q), reconnecting", r.label, env.Reason)
			return true, nil
		case "events_api":
			var wrapper EventsAPIWrapper
			if err := json.Unmarshal(env.Payload, &wrapper); err != nil {
				r.logger.Printf("[%s] ignore malformed events_api wrapper: %v", r.label, err)
				continue
			}
			var ev SlackEvent
			if err := json.Unmarshal(wrapper.Event, &ev); err != nil {
				r.logger.Printf("[%s] ignore malformed inner event: %v", r.label, err)
				continue
			}
			if r.onEvent != nil {
				wg.Add(1)
				go func(event SlackEvent) {
					defer wg.Done()
					r.onEvent(ctx, event)
				}(ev)
			}
		default:
			// Ignore other envelope types (interactive, slash_commands, etc.).
			if env.Type == "" {
				return false, errors.New("empty socket mode envelope type")
			}
		}
	}
}
