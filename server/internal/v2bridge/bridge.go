// Package v2bridge adapts existing signed devices and active web sessions to V2.
package v2bridge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/core"
	"github.com/RichToyo/Gian-IM/pkg/store/mysql"
	"github.com/RichToyo/Gian-IM/pkg/transport/httpapi"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

type resolver struct {
	db      *sql.DB
	devices *auth.Verifier
	web     *webauth.Handler
}

func Register(ctx context.Context, mux *http.ServeMux, db *sql.DB, devices *auth.Verifier, web *webauth.Handler, migrate bool) error {
	store := mysql.New(db)
	if migrate {
		if err := store.Migrate(ctx); err != nil {
			return err
		}
	}
	mux.Handle("/v2/", httpapi.New(core.New(store, nil, nil), resolver{db, devices, web}))
	return nil
}

func (a resolver) Authenticate(r *http.Request) (string, c.Actor, error) {
	unavailable := &c.Error{Code: c.Unavailable, Message: "identity lookup unavailable"}
	if r.Header.Get(auth.HeaderDeviceID) != "" {
		p, err := a.devices.Authenticate(r)
		if err != nil {
			if _, ok := model.AsAppError(err); !ok {
				return "", c.Actor{}, unavailable
			}
			return "", c.Actor{}, err
		}
		// A device without a unique web identity has no authoritative company.
		var company string
		err = a.db.QueryRowContext(r.Context(), "SELECT company_id FROM web_identities WHERE member_id=?", p.Member.ID).Scan(&company)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", c.Actor{}, unavailable
		}
		return company, c.Actor{ID: p.Member.ID, Kind: c.ActorKind(p.Member.Kind)}, err
	}
	cookie, err := r.Cookie(webauth.CookieName)
	if err != nil {
		return "", c.Actor{}, err
	}
	session, err := a.web.Service().Authenticate(r.Context(), cookie.Value, true)
	if err != nil {
		if errors.Is(err, webauth.ErrSessionExpired) || errors.Is(err, webauth.ErrSessionRevoked) {
			return "", c.Actor{}, err
		}
		return "", c.Actor{}, unavailable
	}
	if !a.web.AllowSessionRequest(r, session) {
		return "", c.Actor{}, &c.Error{Code: c.Forbidden, Message: "session not authorized"}
	}
	return session.Identity.Company.ID, c.Actor{ID: session.Identity.MemberID, Kind: c.Human}, nil
}
