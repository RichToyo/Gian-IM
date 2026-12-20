package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	"github.com/gorilla/websocket"
)

// Both transports check current membership, even for an already-open socket.
// Final notifications need their original audience after the cascade.
func (s session) visible(ctx context.Context, e *c.Event) (bool, error) {
	if e.CompanyID != s.company {
		return false, nil
	}
	switch e.Type {
	case c.ConversationDeleted:
		var v struct {
			c.Conversation
			Audience []c.Actor `json:"audience"`
		}
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return false, err
		}
		for _, a := range v.Audience {
			if s.hasVisibleActor(a) {
				data, err := json.Marshal(v.Conversation)
				e.Payload = data
				return true, err
			}
		}
		return false, nil
	case c.MemberRemoved:
		var m c.Member
		if err := json.Unmarshal(e.Payload, &m); err != nil {
			return false, err
		}
		if s.hasVisibleActor(m.Actor) {
			return true, nil
		}
	case c.AskUpdated:
		var a c.Ask
		if err := json.Unmarshal(e.Payload, &a); err != nil {
			return false, err
		}
		if !s.hasVisibleActorID(a.RecipientID) && !s.hasVisibleActorID(a.SourceMemberID) {
			return false, nil
		}
	}
	return s.memberAny(ctx, e.ConversationID)
}

func (s session) events(ctx context.Context, after int64, limit int) ([]c.Event, error) {
	out := make([]c.Event, 0, limit)
	high, err := s.LatestSeq(ctx, s.company)
	if err != nil {
		return nil, err
	}
	for after < high {
		page, err := s.ListEvents(ctx, s.company, after, 128)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, e := range page {
			if e.Seq > high {
				return out, nil
			}
			after = e.Seq
			ok, err := s.visible(ctx, &e)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, e)
			}
			if len(out) == limit {
				return out, nil
			}
		}
	}
	return out, nil
}

func (s session) stream(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	events, err := sdk.NewLocal(s.Service, sdk.LocalOptions{CompanyID: s.company}).Subscribe(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	var workingCh <-chan WorkingEvent
	if s.working != nil {
		var unsubWorking func()
		workingCh, unsubWorking = s.working.Subscribe(s.company)
		defer unsubWorking()
	}
	up := websocket.Upgrader{Error: func(w http.ResponseWriter, _ *http.Request, _ int, _ error) { writeError(w, invalid) }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	if s.onWSConnect != nil {
		memberID := s.memberID
		if memberID == "" {
			memberID = s.actor.ID
		}
		disconnect := s.onWSConnect(s.deviceID, memberID, s.platform)
		if disconnect != nil {
			defer disconnect()
		}
	}
	conn.SetReadLimit(1024)
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(time.Minute)) })
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}()
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		case e, ok := <-events:
			if !ok {
				return
			}
			visible, err := s.visible(ctx, &e)
			if err != nil {
				return
			}
			if !visible {
				continue
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if conn.WriteJSON(e) != nil {
				return
			}
		case we, ok := <-workingCh:
			if !ok {
				return
			}
			visible, err := s.memberAny(ctx, we.ConversationID)
			if err != nil {
				return
			}
			if !visible {
				continue
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if conn.WriteJSON(we) != nil {
				return
			}
		}
	}
}
