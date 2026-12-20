package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	v2mysql "github.com/RichToyo/Gian-IM/pkg/store/mysql"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/asks"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/avatar"
	"github.com/RichToyo/Gian-IM/server/internal/config"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/push"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/v2bridge"
	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
	"github.com/RichToyo/Gian-IM/server/internal/webapi"
	"github.com/RichToyo/Gian-IM/server/internal/webauth"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

func registerRemoteWeb(ctx context.Context, mux *http.ServeMux, apiSrv *api.Server, st store.Store, conn *sql.DB, verifier *auth.Verifier, hub *ws.Hub, cfg *config.Config, startedAt time.Time, logBuf *webadmin.LogBuffer) error {
	if conn == nil {
		return errors.New("remote web requires GIAN_IM_STORE=mysql")
	}
	webStore := webauth.NewMySQLStore(conn)
	webService, err := webauth.NewService(webStore, webauth.Config{
		TrustedOrigins: cfg.TrustedOrigins,
		LocalDevHTTP:   cfg.WebLocalDevHTTP,
		TrustProxy:     cfg.TrustProxyHeaders,
	})
	if err != nil {
		return fmt.Errorf("initialize web auth: %w", err)
	}
	webHandler := webauth.NewHandler(webService)
	var (
		publishEvent      func(context.Context, model.Event)
		isDeviceConnected func(string) bool
	)
	if hub != nil {
		webHandler.SetWakeSubscriber(hub.SubscribeWake)
		publishEvent = hub.Publish
		isDeviceConnected = hub.IsDeviceConnected
	}
	avatarStore := avatar.NewStore(filepath.Join(cfg.AttachmentRoot, "avatars"))
	if apiSrv != nil {
		apiSrv.SetAvatarStore(avatarStore)
	}
	adminBackend := webadmin.NewSQLBackend(conn)
	adminBackend.MySQLDSN = cfg.MySQLDSN
	adminBackend.IsDeviceConnected = isDeviceConnected
	adminBackend.Avatars = avatarStore
	webHandler.SetAuditLogger(func(ctx context.Context, companyID, actorID, action, targetType, targetID, result, ip, userAgent string, changes map[string]any) {
		_ = adminBackend.AppendAudit(ctx, webadmin.AuditEntry{
			ID:         id.NewULID(),
			CompanyID:  companyID,
			ActorID:    actorID,
			Action:     action,
			TargetType: targetType,
			TargetID:   targetID,
			Result:     result,
			IP:         ip,
			UserAgent:  userAgent,
			Changes:    webadmin.SanitizeChanges(changes),
			CreatedAt:  time.Now().UTC(),
		})
	})
	keySeed := cfg.SecretKey
	if keySeed == "" {
		keySeed = cfg.AdminPasswordHash
	}
	if keySeed == "" {
		keySeed = cfg.MySQLDSN
	}
	encKey := webadmin.DeriveEncryptionKey(keySeed)
	apnsSender := push.NewSender(push.SenderOptions{EncryptionKey: encKey})

	if os.Getenv("GIAN_IM_V2_ENABLED") == "true" {
		v2Store := v2mysql.New(conn)
		if cfg.AutoMigrate {
			if err := v2Store.Migrate(context.Background()); err != nil {
				return fmt.Errorf("migrate V2: %w", err)
			}
		}
		dispatcher := push.NewDispatcher(push.DispatcherOptions{
			Sender:  apnsSender,
			Tokens:  st,
			Configs: &adminAPNsConfigAdapter{backend: adminBackend},
			Members: &v2PushMemberReader{v2Store: v2Store, db: conn},
		})
		go func() {
			<-ctx.Done()
			dispatcher.Stop()
		}()
		var onWSConnect func(deviceID, memberID, platform string) func()
		if hub != nil {
			onWSConnect = func(deviceID, memberID, platform string) func() {
				return hub.TrackConnection(deviceID, memberID, model.DevicePlatform(platform))
			}
		}
		if err := v2bridge.RegisterWithOptions(context.Background(), mux, conn, verifier, webHandler, v2bridge.Options{
			Migrate:        cfg.AutoMigrate,
			Store:          v2Store,
			AttachmentRoot: cfg.AttachmentRoot,
			MaxAttachmentBytes: func(ctx context.Context, companyID string) int64 {
				if companyID == "" {
					return 25 * 1024 * 1024
				}
				settings, err := adminBackend.GetSettings(ctx, companyID)
				if err != nil || settings.MaxAttachmentBytes <= 0 {
					return 25 * 1024 * 1024
				}
				return settings.MaxAttachmentBytes
			},
			OnMessageCreated: dispatcher.Enqueue,
			OnWSConnect:      onWSConnect,
		}); err != nil {
			return fmt.Errorf("initialize V2: %w", err)
		}
	}
	if apiSrv != nil {
		apiSrv.SetCompanyResolver(func(ctx context.Context, memberID string) (string, error) {
			return v2bridge.ResolveCompanyID(ctx, conn, memberID)
		})
	}
	webStore.SetAdminInviteConsumer(func(ctx context.Context, codeHash string, now time.Time) (string, string, error) {
		var companyID string
		err := conn.QueryRowContext(ctx, "SELECT company_id FROM admin_invites WHERE code_hash=? AND purpose=?", codeHash, webadmin.PurposeWebRegister).Scan(&companyID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", webauth.ErrInviteInvalid
		}
		if err != nil {
			return "", "", err
		}
		invite, err := adminBackend.ConsumeInvite(ctx, companyID, codeHash, webadmin.PurposeWebRegister, now)
		if err != nil {
			return "", "", webauth.ErrInviteInvalid
		}
		targetMemberID := ""
		if invite.TargetMemberID != nil {
			targetMemberID = strings.TrimSpace(*invite.TargetMemberID)
		}
		return companyID, targetMemberID, nil
	})
	if apiSrv != nil {
		if ms, ok := st.(*store.MySQLStore); ok {
			apiSrv.SetAdminInviteEnroller(func(ctx context.Context, in api.AdminEnrollInput) (*store.EnrollResult, error) {
				return ms.EnrollDeviceFromAdminInvite(ctx, store.EnrollInput{
					CodeHash:    id.HashEnrollmentCode(in.EnrollmentCode),
					PublicKey:   in.PublicKey,
					DeviceLabel: in.DeviceLabel,
					Platform:    in.Platform,
				})
			})
		}
	}
	webapi.ConfigureAdmin(webadmin.Deps{
		Backend:   adminBackend,
		Sessions:  &sqlSessionService{db: conn},
		Logos:     newFileLogoStore(filepath.Join(cfg.AttachmentRoot, "logos")),
		Avatars:   avatarStore,
		Version:   buildVersion,
		Commit:    buildCommit,
		StartedAt: startedAt,
		WSStats: func() webadmin.WSConnections {
			if hub == nil {
				return webadmin.WSConnections{}
			}
			stats := hub.ConnectionStats()
			return webadmin.WSConnections{
				Total: stats.Total,
				Hosts: stats.Hosts,
				IOS:   stats.IOS,
				Web:   stats.Web,
			}
		},
		Limits: webadmin.ServerLimits{
			WSHeartbeatSeconds:           int(cfg.HeartbeatInterval.Seconds()),
			EnrollRateLimitMax:           cfg.EnrollRateLimitMax,
			EnrollRateLimitWindowSeconds: int(cfg.EnrollRateLimitWindow.Seconds()),
			AdminLoginMaxAttempts:        cfg.AdminLoginMaxAttempts,
			AdminLoginWindowSeconds:      int(cfg.AdminLoginWindow.Seconds()),
		},
		LogBuffer:     logBuf,
		EncryptionKey: encKey,
		APNsSender:    apnsSender,
		LookupPushTokens: func(ctx context.Context, _ string, deviceID string) ([]model.DevicePushToken, error) {
			return st.ListActivePushTokens(ctx, deviceID)
		},
		PrunePushToken: func(ctx context.Context, token string) error {
			return st.DeleteDevicePushTokenByValue(ctx, token)
		},
		OnDeviceRevoked: func(ctx context.Context, deviceID string) {
			_ = st.DeleteDevicePushTokens(ctx, deviceID)
			if hub != nil {
				hub.DisconnectDevice(deviceID, model.CodeAuthDeviceRevoked, "Device was revoked.")
			}
		},
		AttachmentRoot:  cfg.AttachmentRoot,
		BackupDir:       cfg.BackupDir,
		BackupRetention: cfg.BackupRetention,
		Authenticate: func(r *http.Request) (webadmin.Identity, error) {
			authContext, ok := webauth.FromContext(r.Context())
			if !ok {
				return webadmin.Identity{}, webauth.ErrSessionExpired
			}
			role := webadmin.RoleMember
			if authContext.Identity.Role == "owner" {
				role = webadmin.RoleOwner
			}
			return webadmin.Identity{Authenticated: true, CompanyID: authContext.Identity.Company.ID, MemberID: authContext.Identity.MemberID, SessionID: authContext.Session.ID, Role: role}, nil
		},
		CheckWrite: func(r *http.Request, _ webadmin.Identity) error {
			return webHandler.CheckWrite(r)
		},
		VerifyTOTP: func(ctx context.Context, identity webadmin.Identity, code string) error {
			var identityID string
			if err := conn.QueryRowContext(ctx, "SELECT id FROM web_identities WHERE company_id=? AND member_id=?", identity.CompanyID, identity.MemberID).Scan(&identityID); err != nil {
				return err
			}
			return webService.VerifyTOTP(ctx, identityID, code)
		},
	})

	reactionService := webapi.NewReactionService(conn, publishEvent)
	if apiSrv != nil {
		apiSrv.SetReactionService(reactionService)
	}

	webapi.Register(mux, webapi.Deps{
		WebAuth:           webHandler,
		Store:             st,
		DB:                conn,
		Avatars:           avatarStore,
		WebAuthMiddleware: webHandler.Middleware,
		MemberIDFromContext: func(ctx context.Context) (string, bool) {
			authContext, ok := webauth.FromContext(ctx)
			if !ok {
				return "", false
			}
			return authContext.Identity.MemberID, true
		},
		CompanyIDFromContext: func(ctx context.Context) (string, bool) {
			authContext, ok := webauth.FromContext(ctx)
			if !ok {
				return "", false
			}
			return authContext.Identity.Company.ID, true
		},
		PublishEvent:      publishEvent,
		IsDeviceConnected: isDeviceConnected,
		Reactions:         reactionService,
		AttachmentRoot:    cfg.AttachmentRoot,
		MaxAttachmentBytes: func(ctx context.Context) int64 {
			authContext, ok := webauth.FromContext(ctx)
			if !ok {
				return 25 * 1024 * 1024
			}
			settings, err := adminBackend.GetSettings(ctx, authContext.Identity.Company.ID)
			if err != nil || settings.MaxAttachmentBytes <= 0 {
				return 25 * 1024 * 1024
			}
			return settings.MaxAttachmentBytes
		},
		WebSenderDeviceID: func(ctx context.Context, memberID string) (string, error) {
			authContext, ok := webauth.FromContext(ctx)
			if !ok {
				return "", webauth.ErrSessionExpired
			}
			return webStore.WebSenderDeviceID(ctx, authContext.Session.ID, memberID)
		},
	})

	askService := asks.NewService(asks.NewMySQLStore(conn), func(ctx context.Context, event asks.Event) {
		payload := event.Payload
		if len(payload) == 0 {
			payload, _ = json.Marshal(map[string]any{"ask": event.Ask})
		}
		var convPtr *string
		if event.ConversationID != "" {
			conversationID := event.ConversationID
			convPtr = &conversationID
		}
		affected := event.AffectedMemberID
		if affected == nil && event.Type == "ask.updated" && event.Ask.TargetMemberID != "" {
			target := event.Ask.TargetMemberID
			affected = &target
		}
		if publishEvent != nil {
			publishEvent(ctx, model.Event{
				Seq:              event.Seq,
				EventID:          event.EventID,
				Type:             model.EventType(event.Type),
				ConversationID:   convPtr,
				ActorMemberID:    event.ActorMemberID,
				AffectedMemberID: affected,
				OccurredAt:       model.NewTimestamp(event.CreatedAt),
				Payload:          payload,
			})
		}
	})
	webapi.RegisterAskRoutes(mux, webapi.AskRouteDeps{
		Service: askService,
		CompanyIDFromContext: func(ctx context.Context) (string, bool) {
			principal, ok := auth.PrincipalFromContext(ctx)
			if !ok {
				return "", false
			}
			var companyID string
			err := conn.QueryRowContext(ctx, "SELECT company_id FROM web_identities WHERE member_id=? ORDER BY id LIMIT 1", principal.Member.ID).Scan(&companyID)
			return companyID, err == nil
		},
		DeviceAuth: func(next http.Handler) http.Handler {
			return verifier.Middleware(api.WriteError, next)
		},
		WebAuth: func(next http.Handler) http.Handler {
			return webHandler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authContext, ok := webauth.FromContext(r.Context())
				if !ok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, webapi.WithWebMember(r, webapi.WebMember{CompanyID: authContext.Identity.Company.ID, MemberID: authContext.Identity.MemberID}))
			}))
		},
	})
	return nil
}

type sqlSessionService struct{ db *sql.DB }

func (s *sqlSessionService) ListSessions(ctx context.Context, companyID, memberID, currentID string) ([]webadmin.WebSession, error) {
	now := time.Now().UTC()
	rows, err := s.db.QueryContext(ctx, `SELECT ws.id,wi.member_id,ws.ip,ws.user_agent,ws.created_at,ws.last_active_at,ws.expires_at
		FROM web_sessions ws JOIN web_identities wi ON wi.id=ws.identity_id
		WHERE wi.company_id=? AND wi.member_id=? AND ws.revoked_at IS NULL AND ws.expires_at>? AND ws.absolute_expires_at>? ORDER BY ws.created_at DESC`, companyID, memberID, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []webadmin.WebSession{}
	for rows.Next() {
		var item webadmin.WebSession
		var ip, userAgent sql.NullString
		var createdAt, lastActiveAt, expiresAt time.Time
		if err := rows.Scan(&item.ID, &item.MemberID, &ip, &userAgent, &createdAt, &lastActiveAt, &expiresAt); err != nil {
			return nil, err
		}
		item.DeviceLabel = "Remote Web"
		item.IP = nullableString(ip)
		item.UserAgent = nullableString(userAgent)
		item.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		item.LastActiveAt = lastActiveAt.UTC().Format(time.RFC3339Nano)
		item.ExpiresAt = expiresAt.UTC().Format(time.RFC3339Nano)
		item.Current = item.ID == currentID
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *sqlSessionService) RevokeSession(ctx context.Context, companyID, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE web_sessions ws JOIN web_identities wi ON wi.id=ws.identity_id
		SET ws.revoked_at=UTC_TIMESTAMP(3) WHERE wi.company_id=? AND ws.id=? AND ws.revoked_at IS NULL`, companyID, sessionID)
	return err
}

func (s *sqlSessionService) RevokeMemberSessions(ctx context.Context, companyID, memberID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE web_sessions ws JOIN web_identities wi ON wi.id=ws.identity_id
		SET ws.revoked_at=UTC_TIMESTAMP(3) WHERE wi.company_id=? AND wi.member_id=? AND ws.revoked_at IS NULL`, companyID, memberID)
	return err
}

func (s *sqlSessionService) RevokeAllSessions(ctx context.Context, companyID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE web_sessions ws JOIN web_identities wi ON wi.id=ws.identity_id
		SET ws.revoked_at=UTC_TIMESTAMP(3) WHERE wi.company_id=? AND ws.revoked_at IS NULL`, companyID)
	return err
}

func nullableString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}

type fileLogoStore struct{ root string }

func newFileLogoStore(root string) *fileLogoStore { return &fileLogoStore{root: root} }

func (s *fileLogoStore) Save(_ context.Context, companyID, contentType string, data []byte) (string, error) {
	extensions := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp", "image/svg+xml": ".svg"}
	extension, ok := extensions[contentType]
	if !ok {
		return "", errors.New("unsupported logo content type")
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return "", err
	}
	name := logoName(companyID) + extension
	tmp, err := os.CreateTemp(s.root, ".logo-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, filepath.Join(s.root, name)); err != nil {
		return "", err
	}
	return "/v1/web/logos/" + name, nil
}

func (s *fileLogoStore) Delete(_ context.Context, companyID string) error {
	matches, err := filepath.Glob(filepath.Join(s.root, logoName(companyID)+".*"))
	if err != nil {
		return err
	}
	for _, match := range matches {
		if err := os.Remove(match); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func logoName(companyID string) string {
	digest := sha256.Sum256([]byte(companyID))
	return hex.EncodeToString(digest[:16])
}

func registerLogoRoutes(mux *http.ServeMux, root string) {
	mux.HandleFunc("GET /v1/web/logos/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(root, "logos", name))
	})
}

type adminAPNsConfigAdapter struct {
	backend *webadmin.SQLBackend
}

func (a *adminAPNsConfigAdapter) LoadAPNsCredentials(ctx context.Context, companyID string) (push.APNsCredentials, bool, error) {
	cfg, _, err := a.backend.GetAPNsConfig(ctx, companyID)
	if err != nil {
		return push.APNsCredentials{}, false, err
	}
	if !cfg.Configured || len(cfg.P8KeyEnc) == 0 {
		return push.APNsCredentials{}, false, nil
	}
	return push.APNsCredentials{
		CompanyID:   companyID,
		TeamID:      cfg.TeamID,
		KeyID:       cfg.KeyID,
		Topic:       cfg.Topic,
		Environment: cfg.Environment,
		P8KeyEnc:    cfg.P8KeyEnc,
	}, true, nil
}

func (a *adminAPNsConfigAdapter) RecordAPNsDelivery(ctx context.Context, companyID string, deviceID *string, status, detail string, at time.Time) error {
	return a.backend.RecordAPNsDelivery(ctx, companyID, deviceID, status, detail, at)
}

type v2PushMemberReader struct {
	v2Store *v2mysql.Store
	db      *sql.DB
}

func (r *v2PushMemberReader) ListConversationMembers(ctx context.Context, convID string) ([]c.Member, error) {
	return r.v2Store.ListMembers(ctx, convID)
}

func (r *v2PushMemberReader) ResolveSenderName(ctx context.Context, memberID string) string {
	var displayName, handle string
	if err := r.db.QueryRowContext(ctx, "SELECT display_name, handle FROM members WHERE id = ?", memberID).Scan(&displayName, &handle); err == nil {
		if strings.TrimSpace(displayName) != "" {
			return strings.TrimSpace(displayName)
		}
		if strings.TrimSpace(handle) != "" {
			return strings.TrimSpace(handle)
		}
	}
	return memberID
}
