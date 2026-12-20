package webadmin

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	DefaultBackupDir       = "./data/backups"
	DefaultBackupRetention = 14
	DefaultBackupSchedule  = "03:00 daily"
)

func listBackupsInDir(dir string) ([]BackupItem, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []BackupItem{}, nil
	}
	if err != nil {
		return nil, err
	}
	items := make([]BackupItem, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		var id string
		switch {
		case strings.HasSuffix(name, ".sql.gz"):
			id = strings.TrimSuffix(name, ".sql.gz")
		case strings.HasSuffix(name, ".sql"):
			id = strings.TrimSuffix(name, ".sql")
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		status := "completed"
		if info.Size() == 0 {
			status = "empty"
		}
		trigger := "scheduled"
		lower := strings.ToLower(name)
		if strings.Contains(lower, "manual") {
			trigger = "manual"
		}
		items = append(items, BackupItem{
			ID:        id,
			Filename:  name,
			SizeBytes: info.Size(),
			CreatedAt: formatTime(info.ModTime().UTC()),
			Status:    status,
			Trigger:   trigger,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt != items[j].CreatedAt {
			return items[i].CreatedAt > items[j].CreatedAt
		}
		return items[i].Filename > items[j].Filename
	})
	return items, nil
}

func pruneOldBackups(dir string, retention int) error {
	if retention <= 0 {
		retention = DefaultBackupRetention
	}
	items, err := listBackupsInDir(dir)
	if err != nil {
		return err
	}
	if len(items) <= retention {
		return nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, item := range items[retention:] {
		target := filepath.Clean(filepath.Join(absDir, filepath.Base(item.Filename)))
		if filepath.Dir(target) != absDir {
			continue
		}
		_ = os.Remove(target)
	}
	return nil
}

func createBackupFile(ctx context.Context, dir string, retention int, now time.Time, dumpFn func(context.Context, io.Writer) error) (BackupItem, error) {
	if strings.TrimSpace(dir) == "" {
		dir = DefaultBackupDir
	}
	if retention <= 0 {
		retention = DefaultBackupRetention
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return BackupItem{}, err
	}
	var suffixBytes [3]byte
	_, _ = rand.Read(suffixBytes[:])
	stamp := now.UTC().Format("20060102T150405Z")
	id := fmt.Sprintf("gian-im-backup-%s-%s-manual", stamp, hex.EncodeToString(suffixBytes[:]))
	filename := id + ".sql.gz"
	finalPath := filepath.Join(dir, filename)

	tmp, err := os.CreateTemp(dir, ".backup-*.tmp")
	if err != nil {
		return BackupItem{}, err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return BackupItem{}, err
	}

	gz := gzip.NewWriter(tmp)
	gz.Name = id + ".sql"
	gz.ModTime = now.UTC()
	if err := dumpFn(ctx, gz); err != nil {
		_ = gz.Close()
		return BackupItem{}, err
	}
	if err := gz.Close(); err != nil {
		return BackupItem{}, err
	}
	if err := tmp.Sync(); err != nil {
		return BackupItem{}, err
	}
	if err := tmp.Close(); err != nil {
		return BackupItem{}, err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return BackupItem{}, err
	}
	committed = true

	info, err := os.Stat(finalPath)
	if err != nil {
		return BackupItem{}, err
	}
	_ = pruneOldBackups(dir, retention)
	return BackupItem{
		ID:        id,
		Filename:  filename,
		SizeBytes: info.Size(),
		CreatedAt: formatTime(info.ModTime().UTC()),
		Status:    "completed",
		Trigger:   "manual",
	}, nil
}

// DumpMySQL writes a SQL dump of the connected MySQL database using mysqldump
// when available (passing credentials via MYSQL_PWD, never CLI args) or a
// pure-Go SQL table exporter fallback.
func DumpMySQL(ctx context.Context, db *sql.DB, dsn string, w io.Writer) error {
	if strings.TrimSpace(dsn) != "" {
		if dumpBin, err := exec.LookPath("mysqldump"); err == nil {
			if err := runMySQLDump(ctx, dumpBin, dsn, w); err == nil {
				return nil
			}
		}
	}
	if db == nil {
		return errors.New("database connection is not available for backup")
	}
	return dumpMySQLPureGo(ctx, db, w)
}

func runMySQLDump(ctx context.Context, dumpBin, dsn string, w io.Writer) error {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return errors.New("invalid MySQL DSN for mysqldump")
	}
	args := []string{
		"--single-transaction",
		"--routines",
		"--triggers",
		"--quick",
		"--default-character-set=utf8mb4",
	}
	if cfg.User != "" {
		args = append(args, "--user="+cfg.User)
	}
	switch cfg.Net {
	case "unix":
		if cfg.Addr != "" {
			args = append(args, "--socket="+cfg.Addr)
		}
	default:
		if cfg.Addr != "" {
			host, port, splitErr := net.SplitHostPort(cfg.Addr)
			if splitErr == nil {
				if host != "" {
					args = append(args, "--host="+host)
				}
				if port != "" {
					args = append(args, "--port="+port)
				}
			} else {
				args = append(args, "--host="+cfg.Addr)
			}
		}
	}
	args = append(args, cfg.DBName)

	cmd := exec.CommandContext(ctx, dumpBin, args...)
	// Never pass password on argv; supply via MYSQL_PWD in child environment only.
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "MYSQL_PWD=") {
			env = append(env, kv)
		}
	}
	if cfg.Passwd != "" {
		env = append(env, "MYSQL_PWD="+cfg.Passwd)
	}
	cmd.Env = env
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return errors.New("mysqldump failed")
	}
	return nil
}

func dumpMySQLPureGo(ctx context.Context, db *sql.DB, w io.Writer) error {
	bw := bufio.NewWriterSize(w, 64*1024)
	if _, err := fmt.Fprintf(bw, "-- Gian-IM SQL Backup\n-- Generated at %s\nSET NAMES utf8mb4;\nSET FOREIGN_KEY_CHECKS=0;\n\n", time.Now().UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SHOW FULL TABLES WHERE Table_type = 'BASE TABLE'")
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var name, tableType string
		if err := rows.Scan(&name, &tableType); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	sort.Strings(tables)

	for _, table := range tables {
		if err := dumpTablePureGo(ctx, db, table, bw); err != nil {
			return err
		}
	}
	if _, err := bw.WriteString("SET FOREIGN_KEY_CHECKS=1;\n"); err != nil {
		return err
	}
	return bw.Flush()
}

func dumpTablePureGo(ctx context.Context, db *sql.DB, table string, w *bufio.Writer) error {
	quoted := quoteIdent(table)
	var tblName, createSQL string
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+quoted).Scan(&tblName, &createSQL); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "DROP TABLE IF EXISTS %s;\n%s;\n", quoted, createSQL); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT * FROM "+quoted)
	if err != nil {
		return err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	quotedCols := make([]string, len(cols))
	for i, c := range cols {
		quotedCols[i] = quoteIdent(c)
	}
	colList := strings.Join(quotedCols, ", ")
	rawVals := make([]any, len(cols))
	scanArgs := make([]any, len(cols))
	for i := range rawVals {
		scanArgs[i] = &rawVals[i]
	}

	for rows.Next() {
		if err := rows.Scan(scanArgs...); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "INSERT INTO %s (%s) VALUES (", quoted, colList); err != nil {
			return err
		}
		for i, val := range rawVals {
			if i > 0 {
				if _, err := w.WriteString(", "); err != nil {
					return err
				}
			}
			if _, err := w.WriteString(sqlLiteral(val)); err != nil {
				return err
			}
		}
		if _, err := w.WriteString(");\n"); err != nil {
			return err
		}
	}
	if _, err := w.WriteString("\n"); err != nil {
		return err
	}
	return rows.Err()
}

func quoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func sqlLiteral(val any) string {
	switch v := val.(type) {
	case nil:
		return "NULL"
	case bool:
		if v {
			return "1"
		}
		return "0"
	case int64:
		return fmt.Sprintf("%d", v)
	case uint64:
		return fmt.Sprintf("%d", v)
	case float64:
		return fmt.Sprintf("%g", v)
	case time.Time:
		return "'" + v.UTC().Format("2006-01-02 15:04:05.000") + "'"
	case []byte:
		return "'" + escapeSQLString(string(v)) + "'"
	case string:
		return "'" + escapeSQLString(v) + "'"
	default:
		return "'" + escapeSQLString(fmt.Sprint(v)) + "'"
	}
}

func escapeSQLString(s string) string {
	replacer := strings.NewReplacer(
		"\\", "\\\\",
		"'", "\\'",
		"\n", "\\n",
		"\r", "\\r",
		"\x00", "\\0",
	)
	return replacer.Replace(s)
}
