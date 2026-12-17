package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/webauth"
)

func runOwnerInit(ctx context.Context, conn *sql.DB, out io.Writer) error {
	store := webauth.NewMySQLStore(conn)
	token, err := webauth.NewOpaqueToken()
	if err != nil {
		return fmt.Errorf("generate owner init token: %w", err)
	}
	token = "GIAN-INIT-" + strings.ToUpper(token)
	if err := store.CreateBootstrapToken(ctx, token, time.Now().UTC().Add(webauth.SetupExpiry)); err != nil {
		return fmt.Errorf("create owner init token: %w", err)
	}
	if _, err := fmt.Fprintf(out, "%s\nExpires in 15 minutes. Enter this token in the setup form; never place it in a URL.\n", token); err != nil {
		return fmt.Errorf("print owner init token: %w", err)
	}
	return nil
}
