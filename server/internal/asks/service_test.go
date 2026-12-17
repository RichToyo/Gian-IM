package asks

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func testPublish() PublishInput {
	return PublishInput{CompanyID: "co", HostDeviceID: "dev", AskID: "ask", RecipientID: "owner",
		SourceMemberID: "bot", Question: "Deploy?", Options: []Option{{ID: "yes", Label: "Yes"}, {ID: "no", Label: "No"}},
		ExpiresAt: time.Now().Add(time.Hour)}
}

func TestAnswerRetryConflictAndAck(t *testing.T) {
	store := NewMemoryStore()
	var events []Event
	svc := NewService(store, func(_ context.Context, ev Event) { events = append(events, ev) })
	publish := testPublish()
	if _, created, err := svc.Publish(context.Background(), publish); err != nil || !created {
		t.Fatalf("publish: created=%v err=%v", created, err)
	}
	if _, created, err := svc.Publish(context.Background(), publish); err != nil || created {
		t.Fatalf("publish retry: created=%v err=%v", created, err)
	}
	answer := AnswerInput{CompanyID: "co", AskID: "ask", MemberID: "owner", AnswerID: "answer-1", OptionID: "yes"}
	ask, err := svc.Answer(context.Background(), answer)
	if err != nil || ask.Status != StatusAwaitingDevice {
		t.Fatalf("answer: %#v %v", ask, err)
	}
	retry, err := svc.Answer(context.Background(), answer)
	if err != nil || retry.Status != StatusAwaitingDevice {
		t.Fatalf("answer retry: %#v %v", retry, err)
	}
	answer.AnswerID = "answer-2"
	final, err := svc.Answer(context.Background(), answer)
	if !errors.Is(err, ErrAlreadyAnswered) || final.Status != StatusAwaitingDevice || final.SelectedOptionID == nil || *final.SelectedOptionID != "yes" {
		t.Fatalf("conflict must return final state: %#v %v", final, err)
	}
	pending, err := svc.Pending(context.Background(), "co", "dev")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %#v %v", pending, err)
	}
	acked, err := svc.Ack(context.Background(), AckInput{CompanyID: "co", HostDeviceID: "dev", AskID: "ask"})
	if err != nil || acked.Status != StatusAnswered || acked.AckedAt == nil {
		t.Fatalf("ack: %#v %v", acked, err)
	}
	if _, err := svc.Ack(context.Background(), AckInput{CompanyID: "co", HostDeviceID: "dev", AskID: "ask"}); err != nil {
		t.Fatalf("ack retry: %v", err)
	}
	wantTypes := []string{"conversation.created", "message.created", "ask.updated", "ask.updated", "ask.updated"}
	if len(events) != len(wantTypes) {
		t.Fatalf("events=%d want %d (%v)", len(events), len(wantTypes), events)
	}
	for i, want := range wantTypes {
		if events[i].Type != want {
			t.Fatalf("event[%d].Type=%q want %q", i, events[i].Type, want)
		}
	}

	// Second ask in the same DM emits message.created + ask.updated (no duplicate conversation.created).
	second := testPublish()
	second.AskID = "ask-2"
	second.Question = "Rollback?"
	events = nil
	if _, created, err := svc.Publish(context.Background(), second); err != nil || !created {
		t.Fatalf("second publish: created=%v err=%v", created, err)
	}
	if len(events) != 2 || events[0].Type != "message.created" || events[1].Type != "ask.updated" {
		t.Fatalf("second publish events=%+v want [message.created ask.updated]", events)
	}
}

func TestOwnerExpiryCancelAndValidation(t *testing.T) {
	svc := NewService(NewMemoryStore(), nil)
	in := testPublish()
	if _, _, err := svc.Publish(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	answer := AnswerInput{CompanyID: "co", AskID: "ask", MemberID: "other", AnswerID: "a", OptionID: "yes"}
	if _, err := svc.Answer(context.Background(), answer); !errors.Is(err, ErrForbidden) {
		t.Fatalf("owner check: %v", err)
	}
	answer.MemberID = "owner"
	answer.OptionID = "invalid"
	if _, err := svc.Answer(context.Background(), answer); !errors.Is(err, ErrValidation) {
		t.Fatalf("option check: %v", err)
	}
	if _, err := svc.Cancel(context.Background(), "co", "dev", "ask"); err != nil {
		t.Fatal(err)
	}
	answer.OptionID = "yes"
	if _, err := svc.Answer(context.Background(), answer); !errors.Is(err, ErrCancelled) {
		t.Fatalf("cancel check: %v", err)
	}

	in.AskID = "expired"
	in.ExpiresAt = time.Now().Add(time.Minute)
	if _, _, err := svc.Publish(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	svc.SetClockForTest(func() time.Time { return time.Now().Add(2 * time.Minute) })
	answer.AskID = "expired"
	ask, err := svc.Answer(context.Background(), answer)
	if !errors.Is(err, ErrExpired) || ask.Status != StatusExpired {
		t.Fatalf("expiry: %#v %v", ask, err)
	}
}

func TestConcurrentAnswersOnlyOneWins(t *testing.T) {
	svc := NewService(NewMemoryStore(), nil)
	if _, _, err := svc.Publish(context.Background(), testPublish()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.Answer(context.Background(), AnswerInput{CompanyID: "co", AskID: "ask", MemberID: "owner", AnswerID: string(rune('a' + i)), OptionID: "yes"})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	success, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			success++
		}
		if errors.Is(err, ErrAlreadyAnswered) {
			conflicts++
		}
	}
	if success != 1 || conflicts != 19 {
		t.Fatalf("success=%d conflicts=%d", success, conflicts)
	}
}
