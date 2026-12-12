package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/RichToyo/Gian-IM/server/migrations"
	"github.com/go-sql-driver/mysql"
)

// Open opens a MySQL 8.0 connection pool with UTC time parsing enabled.
func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("db: empty MySQL DSN")
	}
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("db: parse MySQL DSN: %w", err)
	}
	parsed.ParseTime = true
	parsed.Loc = time.UTC
	if parsed.Params == nil {
		parsed.Params = map[string]string{}
	}
	parsed.Params["charset"] = "utf8mb4"
	parsed.Params["time_zone"] = "'+00:00'"

	conn, err := sql.Open("mysql", parsed.FormatDSN())
	if err != nil {
		return nil, fmt.Errorf("db: open MySQL: %w", err)
	}
	conn.SetMaxOpenConns(25)
	conn.SetMaxIdleConns(10)
	conn.SetConnMaxLifetime(30 * time.Minute)
	conn.SetConnMaxIdleTime(5 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := conn.PingContext(pingCtx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("db: ping MySQL: %w", err)
	}
	return conn, nil
}

// Migrate applies all embedded *.sql migrations idempotently in lexical order.
func Migrate(ctx context.Context, conn *sql.DB) error {
	const createTracker = `
CREATE TABLE IF NOT EXISTS schema_migrations (
  version    VARCHAR(128) NOT NULL,
  applied_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;`

	if _, err := conn.ExecContext(ctx, createTracker); err != nil {
		return fmt.Errorf("db: ensure schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("db: read embedded migrations: %w", err)
	}

	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists string
		err := conn.QueryRowContext(ctx, "SELECT version FROM schema_migrations WHERE version = ?", name).Scan(&exists)
		if err == nil {
			continue
		}
		if err != sql.ErrNoRows {
			return fmt.Errorf("db: check migration %s: %w", name, err)
		}

		raw, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("db: read migration %s: %w", name, err)
		}

		for _, stmt := range SplitSQLStatements(string(raw)) {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("db: apply migration %s statement failed: %w", name, err)
			}
		}

		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", name); err != nil {
			return fmt.Errorf("db: record migration %s: %w", name, err)
		}
	}
	return nil
}

// SplitSQLStatements splits a SQL script into individual statements, stripping line comments.
func SplitSQLStatements(script string) []string {
	var stmts []string
	var cur strings.Builder
	inSingleQuote := false
	inDoubleQuote := false
	lines := strings.Split(script, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inSingleQuote && !inDoubleQuote && (trimmed == "" || strings.HasPrefix(trimmed, "--")) {
			continue
		}
		for i := 0; i < len(line); i++ {
			ch := line[i]
			if ch == '\'' && !inDoubleQuote && (i == 0 || line[i-1] != '\\') {
				inSingleQuote = !inSingleQuote
			} else if ch == '"' && !inSingleQuote && (i == 0 || line[i-1] != '\\') {
				inDoubleQuote = !inDoubleQuote
			}
			if ch == ';' && !inSingleQuote && !inDoubleQuote {
				s := strings.TrimSpace(cur.String())
				if s != "" {
					stmts = append(stmts, s)
				}
				cur.Reset()
				continue
			}
			cur.WriteByte(ch)
		}
		cur.WriteByte('\n')
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		stmts = append(stmts, tail)
	}
	return stmts
}
