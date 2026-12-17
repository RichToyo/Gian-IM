package reactions

import (
	"context"
	"errors"
	"testing"
	"time"
)

type memoryRepository struct {
	members   map[string]bool
	messages  map[string]string
	reactions map[string]map[string]bool
}

func (r *memoryRepository) MessageConversation(_ context.Context, messageID string) (string, error) {
	conversationID, ok := r.messages[messageID]
	if !ok {
		return "", ErrNotFound
	}
	return conversationID, nil
}
func (r *memoryRepository) IsActiveMember(_ context.Context, conversationID, memberID string) (bool, error) {
	return r.members[conversationID+"|"+memberID], nil
}
func (r *memoryRepository) Set(_ context.Context, messageID, memberID, emoji string, on bool, _ time.Time) error {
	if r.reactions[messageID] == nil {
		r.reactions[messageID] = map[string]bool{}
	}
	r.reactions[messageID][memberID+"|"+emoji] = on
	return nil
}
func (r *memoryRepository) Aggregate(_ context.Context, messageID, viewerID string) ([]Aggregate, error) {
	out := []Aggregate{}
	for key, on := range r.reactions[messageID] {
		if !on {
			continue
		}
		for i := range key {
			if key[i] != '|' {
				continue
			}
			memberID, emoji := key[:i], key[i+1:]
			found := -1
			for j := range out {
				if out[j].Emoji == emoji {
					found = j
				}
			}
			if found == -1 {
				out = append(out, Aggregate{Emoji: emoji, MemberIDs: []string{}})
				found = len(out) - 1
			}
			out[found].Count++
			out[found].MemberIDs = append(out[found].MemberIDs, memberID)
			out[found].Mine = out[found].Mine || memberID == viewerID
		}
	}
	return out, nil
}

func TestToggleIdempotentAggregationAndEvent(t *testing.T) {
	repo := &memoryRepository{members: map[string]bool{"conv|alice": true, "conv|bob": true}, messages: map[string]string{"msg": "conv"}, reactions: map[string]map[string]bool{}}
	events := []Event{}
	service := NewService(repo, func(_ context.Context, event Event) error {
		events = append(events, event)
		return nil
	})
	for i := 0; i < 2; i++ {
		items, err := service.Toggle(context.Background(), "conv", "msg", "alice", "👍", true)
		if err != nil || len(items) != 1 || items[0].Count != 1 || !items[0].Mine {
			t.Fatalf("idempotent on: items=%+v err=%v", items, err)
		}
	}
	if _, err := service.Toggle(context.Background(), "conv", "msg", "bob", "👍", true); err != nil {
		t.Fatal(err)
	}
	items, err := service.Toggle(context.Background(), "conv", "msg", "alice", "👍", false)
	if err != nil || len(items) != 1 || items[0].Count != 1 || items[0].Mine {
		t.Fatalf("off aggregation: %+v, %v", items, err)
	}
	if _, err := service.Toggle(context.Background(), "conv", "msg", "alice", "👍", false); err != nil {
		t.Fatalf("second off: %v", err)
	}
	if len(events) != 5 || events[0].Type != "reaction.updated" || !events[0].On || events[0].MemberID != "alice" {
		t.Fatalf("unexpected events: %+v", events)
	}
	if _, err := service.Toggle(context.Background(), "conv", "msg", "mallory", "👍", true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-member error = %v", err)
	}
}
