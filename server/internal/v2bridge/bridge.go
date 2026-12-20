// Package v2bridge adapts existing signed devices and active web sessions to V2.
package v2bridge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store"
	"github.com/RichToyo/Gian-IM/pkg/store/mysql"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

// Directory abstracts V1 member/company/host lookups (backed by SQL in production).
type Directory interface {
	ResolveCompanyID(ctx context.Context, memberID string) (string, error)
	ListHostedBots(ctx context.Context, deviceID, ownerMemberID, companyID string) ([]string, error)
	ResolveActor(ctx context.Context, companyID, memberID string) (c.Actor, error)
}

type Options struct {
	Migrate            bool
	AttachmentRoot     string
	MaxAttachmentBytes func(ctx context.Context, companyID string) int64
	Store              store.Store
	Directory          Directory
	Attachments        httpapi.AttachmentStore
	OnMessageCreated   func(conv c.Conversation, msg c.Message)
	OnWSConnect        func(deviceID, memberID, platform string) func()
	WorkingTTL         time.Duration
}

type resolver struct {
	dir     Directory
	devices *auth.Verifier
	web     *webauth.Handler
}

var (
	_ httpapi.Authenticator           = resolver{}
	_ httpapi.MultiActorAuthenticator = resolver{}
	_ httpapi.HostResolver            = resolver{}
)

func Register(ctx context.Context, mux *http.ServeMux, db *sql.DB, devices *auth.Verifier, web *webauth.Handler, migrate bool) error {
	return RegisterWithOptions(ctx, mux, db, devices, web, Options{Migrate: migrate})
}

func RegisterWithOptions(ctx context.Context, mux *http.ServeMux, db *sql.DB, devices *auth.Verifier, web *webauth.Handler, opts Options) error {
	st := opts.Store
	if st == nil {
		ms := mysql.New(db)
		if opts.Migrate {
			if err := ms.Migrate(ctx); err != nil {
				return err
			}
		}
		st = ms
	}
	attStore := opts.Attachments
	if attStore == nil && db != nil && strings.TrimSpace(opts.AttachmentRoot) != "" {
		s, err := newV2AttachmentStore(ctx, db, opts.AttachmentRoot, opts.MaxAttachmentBytes, opts.Migrate)
		if err != nil {
			return err
		}
		attStore = s
	}
	dir := opts.Directory
	if dir == nil && db != nil {
		dir = sqlDirectory{db: db}
	}
	r := resolver{dir: dir, devices: devices, web: web}
	var hostResolver httpapi.HostResolver
	if dir != nil {
		hostResolver = r
	}
	svc := core.New(st, nil, nil)
	if opts.OnMessageCreated != nil {
		svc.SetOnMessageCreated(opts.OnMessageCreated)
	}
	mux.Handle("/v2/", httpapi.NewWithOptions(svc, r, httpapi.Options{
		HostResolver: hostResolver,
		Attachments:  attStore,
		WorkingTTL:   opts.WorkingTTL,
		OnWSConnect:  opts.OnWSConnect,
	}))
	return nil
}

// ResolveCompanyID resolves a member's authoritative company ID from web_identities,
// falling back to the single web_companies row when COUNT(*) == 1.
func ResolveCompanyID(ctx context.Context, db *sql.DB, memberID string) (string, error) {
	if db == nil {
		return "", sql.ErrNoRows
	}
	var company string
	err := db.QueryRowContext(ctx, "SELECT company_id FROM web_identities WHERE member_id=? LIMIT 1", memberID).Scan(&company)
	if err == nil {
		return company, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM web_companies ORDER BY id LIMIT 2")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return "", sql.ErrNoRows
}

type sqlDirectory struct {
	db *sql.DB
}

func (d sqlDirectory) ResolveCompanyID(ctx context.Context, memberID string) (string, error) {
	return ResolveCompanyID(ctx, d.db, memberID)
}

func (d sqlDirectory) ListHostedBots(ctx context.Context, deviceID, ownerMemberID, companyID string) ([]string, error) {
	rows, err := d.db.QueryContext(ctx,
		"SELECT id, COALESCE(owner_member_id, '') FROM members WHERE kind='bot' AND host_device_id=? AND status='active' ORDER BY id",
		deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bots []string
	for rows.Next() {
		var botID, botOwner string
		if err := rows.Scan(&botID, &botOwner); err != nil {
			return nil, err
		}
		if botOwner != "" && botOwner != ownerMemberID {
			ownerCo, err := ResolveCompanyID(ctx, d.db, botOwner)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return nil, err
			}
			if ownerCo != companyID {
				continue
			}
		}
		bots = append(bots, botID)
	}
	return bots, rows.Err()
}

func (d sqlDirectory) ResolveActor(ctx context.Context, companyID, memberID string) (c.Actor, error) {
	var kind, status, ownerID, hostDeviceID string
	err := d.db.QueryRowContext(ctx,
		"SELECT kind, status, COALESCE(owner_member_id, ''), COALESCE(host_device_id, '') FROM members WHERE id = ?",
		memberID,
	).Scan(&kind, &status, &ownerID, &hostDeviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member not found"}
	}
	if err != nil {
		return c.Actor{}, &c.Error{Code: c.Unavailable, Message: "member lookup unavailable"}
	}
	if status != "active" {
		return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member is not active"}
	}
	ownerToCheck := memberID
	if kind == "bot" {
		ownerToCheck = ownerID
	}
	resolvedCompany, err := ResolveCompanyID(ctx, d.db, ownerToCheck)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member company not found"}
		}
		return c.Actor{}, &c.Error{Code: c.Unavailable, Message: "company lookup unavailable"}
	}
	if resolvedCompany != companyID {
		return c.Actor{}, &c.Error{Code: c.NotFound, Message: "member not in company"}
	}
	actor := c.Actor{Kind: c.ActorKind(kind), ID: memberID}
	if kind == "bot" {
		actor.HostID = hostDeviceID
	}
	return actor, nil
}

func (a resolver) Authenticate(r *http.Request) (string, c.Actor, error) {
	ac, err := a.AuthenticateMulti(r)
	if err != nil {
		return "", c.Actor{}, err
	}
	return ac.CompanyID, ac.Actor, nil
}

func (a resolver) AuthenticateMulti(r *http.Request) (httpapi.AuthContext, error) {
	unavailable := &c.Error{Code: c.Unavailable, Message: "identity lookup unavailable"}
	asBotID := strings.TrimSpace(r.Header.Get(c.HeaderAsBotID))
	if r.Header.Get(auth.HeaderDeviceID) != "" {
		p, err := a.devices.Authenticate(r)
		if err != nil {
			if _, ok := model.AsAppError(err); !ok {
				return httpapi.AuthContext{}, unavailable
			}
			return httpapi.AuthContext{}, err
		}
		if a.dir == nil {
			return httpapi.AuthContext{}, sql.ErrNoRows
		}
		company, err := a.dir.ResolveCompanyID(r.Context(), p.Member.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return httpapi.AuthContext{}, err
			}
			return httpapi.AuthContext{}, unavailable
		}
		human := c.Actor{ID: p.Member.ID, Kind: c.ActorKind(p.Member.Kind), HostID: p.Device.ID}
		visible := []c.Actor{human}
		botIDs, err := a.dir.ListHostedBots(r.Context(), p.Device.ID, p.Member.ID, company)
		if err != nil {
			return httpapi.AuthContext{}, unavailable
		}
		hostedBots := make(map[string]c.Actor, len(botIDs))
		for _, botID := range botIDs {
			botActor := c.Actor{Kind: c.Bot, ID: botID, HostID: p.Device.ID}
			visible = append(visible, botActor)
			hostedBots[botID] = botActor
		}
		actor := human
		if asBotID != "" {
			botActor, ok := hostedBots[asBotID]
			if !ok {
				return httpapi.AuthContext{}, &c.Error{Code: c.Forbidden, Message: "bot not hosted by authenticated device"}
			}
			actor = botActor
		}
		return httpapi.AuthContext{
			CompanyID:     company,
			Actor:         actor,
			VisibleActors: visible,
			DeviceID:      p.Device.ID,
			MemberID:      p.Member.ID,
			Platform:      string(p.Device.Platform),
		}, nil
	}
	if a.web == nil {
		return httpapi.AuthContext{}, errors.New("unauthenticated")
	}
	cookie, err := r.Cookie(webauth.CookieName)
	if err != nil {
		return httpapi.AuthContext{}, err
	}
	session, err := a.web.Service().Authenticate(r.Context(), cookie.Value, true)
	if err != nil {
		if errors.Is(err, webauth.ErrSessionExpired) || errors.Is(err, webauth.ErrSessionRevoked) {
			return httpapi.AuthContext{}, err
		}
		return httpapi.AuthContext{}, unavailable
	}
	if !a.web.AllowSessionRequest(r, session) {
		return httpapi.AuthContext{}, &c.Error{Code: c.Forbidden, Message: "session not authorized"}
	}
	if asBotID != "" {
		return httpapi.AuthContext{}, &c.Error{Code: c.Forbidden, Message: "web session cannot impersonate a bot"}
	}
	actor := c.Actor{ID: session.Identity.MemberID, Kind: c.Human}
	return httpapi.AuthContext{
		CompanyID:     session.Identity.Company.ID,
		Actor:         actor,
		VisibleActors: []c.Actor{actor},
		MemberID:      session.Identity.MemberID,
	}, nil
}

func (a resolver) ResolveActor(ctx context.Context, companyID, memberID string) (c.Actor, error) {
	if a.dir == nil {
		return c.Actor{}, &c.Error{Code: c.Unavailable, Message: "member lookup unavailable"}
	}
	return a.dir.ResolveActor(ctx, companyID, memberID)
}
