package httpapi

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

const DefaultWorkingTTL = 90 * time.Second

// WorkingItem describes an active ephemeral working/thinking status for an actor
// in a conversation (optionally scoped to a thread root).
type WorkingItem struct {
	ActorID   string    `json:"actor_id"`
	RootID    string    `json:"root_id,omitempty"`
	Phase     string    `json:"phase"`
	Label     string    `json:"label,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// WorkingResponse is returned by GET /v2/conversations/{id}/working.
type WorkingResponse struct {
	Items []WorkingItem `json:"items"`
}

// WorkingUpdateResponse is returned by POST /v2/conversations/{id}/working.
type WorkingUpdateResponse struct {
	OK             bool       `json:"ok"`
	ConversationID string     `json:"conversation_id"`
	ActorID        string     `json:"actor_id"`
	RootID         string     `json:"root_id,omitempty"`
	Phase          string     `json:"phase"`
	Label          string     `json:"label,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

// WorkingEvent is broadcast ephemerally over /v2/ws without persisting to im_v2_events.
// It carries top-level fields for lightweight WS clients as well as Payload/CreatedAt
// so contract.Event decoders can consume it cleanly too.
type WorkingEvent struct {
	Type           c.EventType     `json:"type"`
	CompanyID      string          `json:"company_id,omitempty"`
	ConversationID string          `json:"conversation_id"`
	ActorID        string          `json:"actor_id"`
	RootID         string          `json:"root_id,omitempty"`
	Phase          string          `json:"phase"`
	Label          string          `json:"label,omitempty"`
	UpdatedAt      time.Time       `json:"updated_at"`
	ExpiresAt      *time.Time      `json:"expires_at,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
}

type workingKey struct {
	companyID string
	convID    string
	actorID   string
	rootID    string
}

type workingHub struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	entries map[workingKey]WorkingItem
	subs    map[string]map[chan WorkingEvent]struct{}
}

func newWorkingHub(ttl time.Duration, now func() time.Time) *workingHub {
	if ttl <= 0 {
		ttl = DefaultWorkingTTL
	}
	if now == nil {
		now = time.Now
	}
	return &workingHub{
		ttl:     ttl,
		now:     now,
		entries: make(map[workingKey]WorkingItem),
		subs:    make(map[string]map[chan WorkingEvent]struct{}),
	}
}

func (w *workingHub) pruneLocked(now time.Time) {
	for k, item := range w.entries {
		if !item.ExpiresAt.After(now) {
			delete(w.entries, k)
		}
	}
}

func (w *workingHub) Set(companyID, convID, actorID, rootID, phase, label string) WorkingEvent {
	now := w.now().UTC()
	key := workingKey{
		companyID: companyID,
		convID:    convID,
		actorID:   actorID,
		rootID:    rootID,
	}

	var expiresPtr *time.Time
	w.mu.Lock()
	w.pruneLocked(now)
	if phase == c.WorkingPhaseIdle {
		delete(w.entries, key)
	} else {
		exp := now.Add(w.ttl)
		expiresPtr = &exp
		w.entries[key] = WorkingItem{
			ActorID:   actorID,
			RootID:    rootID,
			Phase:     phase,
			Label:     label,
			UpdatedAt: now,
			ExpiresAt: exp,
		}
	}

	payloadObj := struct {
		ActorID   string     `json:"actor_id"`
		RootID    string     `json:"root_id,omitempty"`
		Phase     string     `json:"phase"`
		Label     string     `json:"label,omitempty"`
		UpdatedAt time.Time  `json:"updated_at"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
	}{
		ActorID:   actorID,
		RootID:    rootID,
		Phase:     phase,
		Label:     label,
		UpdatedAt: now,
		ExpiresAt: expiresPtr,
	}
	payloadRaw, _ := json.Marshal(payloadObj)

	ev := WorkingEvent{
		Type:           c.WorkingUpdated,
		CompanyID:      companyID,
		ConversationID: convID,
		ActorID:        actorID,
		RootID:         rootID,
		Phase:          phase,
		Label:          label,
		UpdatedAt:      now,
		ExpiresAt:      expiresPtr,
		Payload:        payloadRaw,
		CreatedAt:      now,
	}

	targets := make([]chan WorkingEvent, 0, len(w.subs[companyID]))
	for ch := range w.subs[companyID] {
		targets = append(targets, ch)
	}
	w.mu.Unlock()

	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
		}
	}
	return ev
}

func (w *workingHub) List(companyID, convID string) []WorkingItem {
	now := w.now().UTC()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pruneLocked(now)
	items := make([]WorkingItem, 0)
	for k, item := range w.entries {
		if k.companyID == companyID && k.convID == convID && item.ExpiresAt.After(now) {
			items = append(items, item)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ActorID != items[j].ActorID {
			return items[i].ActorID < items[j].ActorID
		}
		return items[i].RootID < items[j].RootID
	})
	return items
}

func (w *workingHub) Subscribe(companyID string) (<-chan WorkingEvent, func()) {
	ch := make(chan WorkingEvent, 64)
	w.mu.Lock()
	set := w.subs[companyID]
	if set == nil {
		set = make(map[chan WorkingEvent]struct{})
		w.subs[companyID] = set
	}
	set[ch] = struct{}{}
	w.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.mu.Lock()
			if set := w.subs[companyID]; set != nil {
				delete(set, ch)
				if len(set) == 0 {
					delete(w.subs, companyID)
				}
			}
			w.mu.Unlock()
		})
	}
}
