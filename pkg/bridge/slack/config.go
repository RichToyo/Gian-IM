// Package slack implements a single-app bidirectional bridge between Gian-IM (V2 SDK)
// and Slack (Web API + Socket Mode).
package slack

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultSlackAPIBaseURL = "https://slack.com/api"
	DefaultStateDirName    = ".gian-slack-bridge"
	DefaultDeviceLabel     = "gian-slack-bridge"
)

// Config holds runtime configuration for the Gian-IM <-> Slack bridge.
type Config struct {
	SlackBotToken    string
	SlackAppToken    string
	SlackUserToken   string
	SlackOwnerUserID string
	SlackAPIBaseURL  string

	GianIMURL        string
	StateDir         string
	EnrollInviteCode string
	DeviceLabel      string

	// ChannelMap maps Gian-IM conversation ID -> Slack channel ID.
	ChannelMap   map[string]string
	AutoChannels bool
	Backfill     int
}

// DefaultStateDir returns ~/.gian-slack-bridge (or .gian-slack-bridge if home cannot be resolved).
func DefaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return DefaultStateDirName
	}
	return filepath.Join(home, DefaultStateDirName)
}

// ExpandPath expands a leading "~/" to the user's home directory.
func ExpandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// LoadEnvFile parses KEY=VALUE lines from an env file.
// Blank lines and lines starting with '#' are ignored; optional leading "export "
// and surrounding single or double quotes are stripped.
func LoadEnvFile(path string) (map[string]string, error) {
	path = ExpandPath(path)
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	values := make(map[string]string)
	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("env file %s line %d: expected KEY=VALUE", path, lineNo)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		values[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// LoadConfig loads configuration from an optional env file and process environment variables.
// Process environment variables take precedence over values in envFile.
func LoadConfig(envFile string) (Config, error) {
	fileVars := map[string]string{}
	if strings.TrimSpace(envFile) != "" {
		parsed, err := LoadEnvFile(envFile)
		if err != nil {
			return Config{}, err
		}
		fileVars = parsed
	}

	get := func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(fileVars[key])
	}

	cfg := Config{
		SlackBotToken:    get("SLACK_BOT_TOKEN"),
		SlackAppToken:    get("SLACK_APP_TOKEN"),
		SlackUserToken:   get("SLACK_USER_TOKEN"),
		SlackOwnerUserID: get("SLACK_OWNER_USER_ID"),
		SlackAPIBaseURL:  get("SLACK_API_BASE_URL"),
		GianIMURL:        strings.TrimRight(get("GIAN_IM_URL"), "/"),
		StateDir:         ExpandPath(get("GIAN_BRIDGE_STATE_DIR")),
		EnrollInviteCode: get("GIAN_ENROLL_INVITE_CODE"),
		DeviceLabel:      get("GIAN_DEVICE_LABEL"),
		ChannelMap:       make(map[string]string),
	}

	if cfg.SlackAPIBaseURL == "" {
		cfg.SlackAPIBaseURL = DefaultSlackAPIBaseURL
	}
	if cfg.StateDir == "" {
		cfg.StateDir = DefaultStateDir()
	}
	if cfg.DeviceLabel == "" {
		cfg.DeviceLabel = DefaultDeviceLabel
	}

	if rawMap := get("SLACK_CHANNEL_MAP"); rawMap != "" {
		parsed, err := ParseChannelMap(rawMap)
		if err != nil {
			return Config{}, err
		}
		cfg.ChannelMap = parsed
	}

	if rawAuto := get("SLACK_AUTO_CHANNELS"); rawAuto != "" {
		b, err := strconv.ParseBool(rawAuto)
		if err != nil {
			return Config{}, fmt.Errorf("invalid SLACK_AUTO_CHANNELS value %q: %w", rawAuto, err)
		}
		cfg.AutoChannels = b
	}

	if rawBackfill := get("SLACK_BACKFILL"); rawBackfill != "" {
		n, err := strconv.Atoi(rawBackfill)
		if err != nil || n < 0 {
			return Config{}, fmt.Errorf("invalid SLACK_BACKFILL value %q", rawBackfill)
		}
		cfg.Backfill = n
	}

	return cfg, nil
}

// ParseChannelMap parses "gian_conv_id=slack_chan_id,..." pairs.
func ParseChannelMap(raw string) (map[string]string, error) {
	out := make(map[string]string)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid SLACK_CHANNEL_MAP entry %q: expected gian_conv_id=slack_chan_id", entry)
		}
		gianID := strings.TrimSpace(parts[0])
		slackID := strings.TrimSpace(parts[1])
		if gianID == "" || slackID == "" {
			return nil, fmt.Errorf("invalid SLACK_CHANNEL_MAP entry %q: empty ID", entry)
		}
		out[gianID] = slackID
	}
	return out, nil
}

// Validate checks that all required settings for running the bridge are present.
func (c Config) Validate() error {
	var missing []string
	if c.SlackBotToken == "" {
		missing = append(missing, "SLACK_BOT_TOKEN")
	}
	if c.SlackAppToken == "" {
		missing = append(missing, "SLACK_APP_TOKEN")
	}
	if c.SlackOwnerUserID == "" {
		missing = append(missing, "SLACK_OWNER_USER_ID")
	}
	if c.GianIMURL == "" {
		missing = append(missing, "GIAN_IM_URL")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required configuration: %s", strings.Join(missing, ", "))
	}
	if c.Backfill < 0 {
		return errors.New("backfill count must be non-negative")
	}
	return nil
}

// RedactedSummary returns a safe log string that never exposes tokens or secrets.
func (c Config) RedactedSummary() string {
	return fmt.Sprintf(
		"gian_im_url=%q state_dir=%q owner_user_id=%q user_token_set=%t channel_map_entries=%d auto_channels=%t backfill=%d",
		c.GianIMURL,
		c.StateDir,
		c.SlackOwnerUserID,
		c.SlackUserToken != "",
		len(c.ChannelMap),
		c.AutoChannels,
		c.Backfill,
	)
}
