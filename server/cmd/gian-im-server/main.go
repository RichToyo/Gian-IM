package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/adminweb"
	"github.com/RichToyo/Gian-IM/server/internal/api"
	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/config"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/RichToyo/Gian-IM/server/internal/webadmin"
	"github.com/RichToyo/Gian-IM/server/internal/ws"
)

var (
	buildVersion = "v0.1.0"
	buildCommit  = "dev"
)

func main() {
	startedAt := time.Now().UTC()
	logBuf := webadmin.NewLogBuffer(webadmin.DefaultLogBufferCapacity)
	slog.SetDefault(slog.New(logBuf.NewSlogHandler(slog.NewTextHandler(os.Stderr, nil))))

	cfg, err := config.LoadFromEnv()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	// Fail fast on malformed /admin password hash before touching DB.
	if cfg.AdminWebEnabled {
		if err := adminweb.ValidatePasswordHash(cfg.AdminPasswordHash); err != nil {
			log.Fatalf("startup refused: %v", err)
		}
	}

	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "owner-init" {
			log.Fatalf("usage: %s [owner-init]", os.Args[0])
		}
		conn, err := db.Open(context.Background(), cfg.MySQLDSN)
		if err != nil {
			log.Fatalf("database connection failed: %v", err)
		}
		defer conn.Close()
		if err := runOwnerInit(context.Background(), conn, os.Stdout); err != nil {
			log.Fatalf("owner initialization failed: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var st store.Store
	var sqlDB *sql.DB
	switch cfg.StoreBackend {
	case "memory":
		st = store.NewMemoryStore()
		log.Printf("gian-im-server: using in-memory store (non-persistent mode)")
	default:
		sqlDB, err = db.Open(ctx, cfg.MySQLDSN)
		if err != nil {
			log.Fatalf("database connection failed: %v", err)
		}
		defer func() { _ = sqlDB.Close() }()

		if cfg.AutoMigrate {
			if err := db.Migrate(ctx, sqlDB); err != nil {
				log.Fatalf("database migration failed: %v", err)
			}
			log.Printf("gian-im-server: database migrations verified")
		}
		st = store.NewMySQLStore(sqlDB)
	}
	hub := ws.NewHub(st, cfg.HeartbeatInterval)
	verifier := auth.NewVerifier(st)
	adminSvc := admin.NewService(st, hub)

	apiSrv := api.NewServer(st, verifier, hub, api.Options{
		EnrollRateLimitMax:    cfg.EnrollRateLimitMax,
		EnrollRateLimitWindow: cfg.EnrollRateLimitWindow,
		TrustProxyHeaders:     cfg.TrustProxyHeaders,
	})

	adminWebHandler, err := adminweb.New(adminSvc, adminweb.Options{
		Enabled:           cfg.AdminWebEnabled,
		PasswordHash:      cfg.AdminPasswordHash,
		CookieSecure:      cfg.CookieSecure,
		LoginMaxAttempts:  cfg.AdminLoginMaxAttempts,
		LoginWindow:       cfg.AdminLoginWindow,
		TrustProxyHeaders: cfg.TrustProxyHeaders,
	})
	if err != nil {
		log.Fatalf("admin web initialization failed: %v", err)
	}

	mux := http.NewServeMux()
	if err := registerRemoteWeb(ctx, mux, apiSrv, st, sqlDB, verifier, hub, cfg, startedAt, logBuf); err != nil {
		log.Fatalf("remote web initialization failed: %v", err)
	}
	registerLogoRoutes(mux, cfg.AttachmentRoot)
	apiSrv.RegisterRoutes(mux)
	adminWebHandler.RegisterRoutes(mux)

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("listen error: %v", err)
	}

	httpServer := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("gian-im-server %s (%s) listening on %s (store=%s admin_web=%v)", buildVersion, buildCommit, ln.Addr().String(), cfg.StoreBackend, cfg.AdminWebEnabled)
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("gian-im-server: shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
}
