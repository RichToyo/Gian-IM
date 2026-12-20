package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr            string
	StoreBackend          string
	MySQLDSN              string
	AutoMigrate           bool
	AdminWebEnabled       bool
	AdminPasswordHash     string
	CookieSecure          bool
	EnrollRateLimitMax    int
	EnrollRateLimitWindow time.Duration
	AdminLoginMaxAttempts int
	AdminLoginWindow      time.Duration
	HeartbeatInterval     time.Duration
	TrustProxyHeaders     bool
	AttachmentRoot        string
	BackupDir             string
	BackupRetention       int
	SecretKey             string
	TrustedOrigins        []string
	WebLocalDevHTTP       bool
}

func LoadFromEnv() (*Config, error) {
	cfg := &Config{
		ListenAddr:            envString("GIAN_IM_LISTEN_ADDR", ":8080"),
		StoreBackend:          strings.ToLower(envString("GIAN_IM_STORE", "mysql")),
		MySQLDSN:              strings.TrimSpace(os.Getenv("GIAN_IM_MYSQL_DSN")),
		AutoMigrate:           envBool("GIAN_IM_AUTO_MIGRATE", true),
		AdminWebEnabled:       envBool("GIAN_IM_ADMIN_WEB_ENABLED", false),
		AdminPasswordHash:     strings.TrimSpace(os.Getenv("GIAN_IM_ADMIN_PASSWORD_HASH")),
		CookieSecure:          envBool("GIAN_IM_COOKIE_SECURE", false),
		EnrollRateLimitMax:    envInt("GIAN_IM_ENROLL_RATE_LIMIT_MAX", 10),
		EnrollRateLimitWindow: envDuration("GIAN_IM_ENROLL_RATE_LIMIT_WINDOW", 15*time.Minute),
		AdminLoginMaxAttempts: envInt("GIAN_IM_ADMIN_LOGIN_MAX_ATTEMPTS", 5),
		AdminLoginWindow:      envDuration("GIAN_IM_ADMIN_LOGIN_WINDOW", 15*time.Minute),
		HeartbeatInterval:     envDuration("GIAN_IM_WS_HEARTBEAT_INTERVAL", 25*time.Second),
		TrustProxyHeaders:     envBool("GIAN_IM_TRUST_PROXY_HEADERS", false),
		AttachmentRoot:        envString("GIAN_IM_ATTACHMENT_ROOT", "./data/attachments"),
		BackupDir:             envString("GIAN_IM_BACKUP_DIR", "./data/backups"),
		BackupRetention:       envInt("GIAN_IM_BACKUP_RETENTION", 14),
		SecretKey:             strings.TrimSpace(os.Getenv("GIAN_IM_SECRET_KEY")),
		TrustedOrigins:        strings.Split(envString("GIAN_IM_TRUSTED_ORIGINS", "https://gian-remote.fun"), ","),
		WebLocalDevHTTP:       envBool("GIAN_IM_WEB_LOCAL_DEV_HTTP", false),
	}

	if cfg.StoreBackend != "mysql" && cfg.StoreBackend != "memory" {
		return nil, fmt.Errorf("GIAN_IM_STORE must be 'mysql' or 'memory'")
	}
	if cfg.EnrollRateLimitMax <= 0 {
		return nil, fmt.Errorf("GIAN_IM_ENROLL_RATE_LIMIT_MAX must be positive")
	}
	if cfg.AdminLoginMaxAttempts <= 0 {
		return nil, fmt.Errorf("GIAN_IM_ADMIN_LOGIN_MAX_ATTEMPTS must be positive")
	}
	if cfg.HeartbeatInterval < time.Second {
		return nil, fmt.Errorf("GIAN_IM_WS_HEARTBEAT_INTERVAL must be at least 1s")
	}
	if cfg.BackupRetention <= 0 {
		return nil, fmt.Errorf("GIAN_IM_BACKUP_RETENTION must be positive")
	}
	return cfg, nil
}

func envString(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
