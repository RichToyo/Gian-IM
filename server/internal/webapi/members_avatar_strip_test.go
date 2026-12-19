package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestWebListMembersStripsOversizedInlineAvatarsByDefault(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	adminSvc := admin.NewService(st, nil)

	_, code, err := adminSvc.CreateNewHumanEnrollmentCode(ctx, "owner", "Owner", time.Hour, "test")
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.EnrollDevice(ctx, store.EnrollInput{
		CodeHash:    id.HashEnrollmentCode(code),
		PublicKey:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		DeviceLabel: "Work Mac",
		Platform:    model.DevicePlatformMacOS,
	})
	if err != nil {
		t.Fatal(err)
	}

	hugeDataURL := "data:image/png;base64," + strings.Repeat("iVBORw0KGgoA", 52000)
	for i := 0; i < 4; i++ {
		metaBytes, _ := json.Marshal(map[string]any{
			"local_bot_id":  fmt.Sprintf("bot-%d", i),
			"dm_visibility": "all",
			"look": map[string]any{
				"kind":    "image",
				"color":   "ember",
				"letter":  "B",
				"dataUrl": hugeDataURL,
			},
		})
		if _, _, err := st.OnboardBot(ctx, store.OnboardBotInput{
			OwnerMemberID: res.Member.ID,
			HostDeviceID:  res.Device.ID,
			Handle:        fmt.Sprintf("web-heavy-bot-%d", i),
			DisplayName:   fmt.Sprintf("Web Heavy Bot %d", i),
			HostLabel:     "Work Mac",
			Metadata:      metaBytes,
		}); err != nil {
			t.Fatal(err)
		}
	}

	mux := http.NewServeMux()
	Register(mux, Deps{
		Store: st,
		MemberIDFromContext: func(ctx context.Context) (string, bool) {
			v, ok := ctx.Value(webTestContextKey{}).(string)
			return v, ok
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/web/members?kind=bot", nil)
	req = req.WithContext(context.WithValue(req.Context(), webTestContextKey{}, res.Member.ID))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/web/members: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() >= 32*1024 {
		t.Fatalf("GET /v1/web/members too large: %d bytes", rec.Body.Len())
	}

	reqFull := httptest.NewRequest(http.MethodGet, "/v1/web/members?kind=bot&include_avatars=1", nil)
	reqFull = reqFull.WithContext(context.WithValue(reqFull.Context(), webTestContextKey{}, res.Member.ID))
	recFull := httptest.NewRecorder()
	mux.ServeHTTP(recFull, reqFull)
	if recFull.Code != http.StatusOK {
		t.Fatalf("GET /v1/web/members?include_avatars=1: %d", recFull.Code)
	}
	if recFull.Body.Len() < 4*600*1024 {
		t.Fatalf("GET /v1/web/members?include_avatars=1 too small: %d bytes", recFull.Body.Len())
	}
}
