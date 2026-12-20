// Package slack implements a single-app bidirectional bridge between Gian-IM (V2 SDK)
// and Slack (Web API + Socket Mode).
package slack

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultSlackAPIBaseURL       = "https://slack.com/api"
	DefaultStateDirName          = ".gian-slack-bridge"
	DefaultBotAppsFileName       = ".gian-slack-bridge-bots.json"
	DefaultDeviceLabel           = "gian-slack-bridge"
	DefaultThinkingEmoji         = "gian_thinking"
	DefaultFallbackThinkingEmoji = "hourglass_flowing_sand"
	DefaultDoneEmoji             = "white_check_mark"
)

// BotAppConfig describes an optional dedicated native Slack App for a specific Gian-IM bot.
type BotAppConfig struct {
	GianMemberID     string `json:"gian_member_id"`
	DisplayName      string `json:"display_name"`
	SlackAppID       string `json:"slack_app_id"`
	SlackBotUserID   string `json:"slack_bot_user_id"`
	SlackBotID       string `json:"slack_bot_id"`
	SlackDMChannelID string `json:"slack_dm_channel_id"`
	SlackBotToken    string `json:"slack_bot_token"`
	SlackAppToken    string `json:"slack_app_token"`
}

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

	// BotAppsFile is the optional JSON file path defining per-bot native Slack Apps.
	BotAppsFile string
	// BotApps holds configured per-bot native Slack Apps for hybrid mode.
	BotApps []BotAppConfig

	// ThinkingEmoji is the Slack emoji shortcode (without surrounding ':') used for
	// the dynamic bot working/thinking indicator. Special values "off" or "none" disable it.
	ThinkingEmoji string

	// DoneEmoji is the Slack emoji shortcode (without surrounding ':') added as a
	// completion reaction on the owner's message when a bot finishes replying.
	// Special values "off" or "none" disable it.
	DoneEmoji string
}

// NormalizeThinkingEmoji trims whitespace and optional leading/trailing ':' characters
// from a thinking emoji setting. Empty input defaults to DefaultThinkingEmoji;
// "off" or "none" (case-insensitive) normalize to "off".
func NormalizeThinkingEmoji(raw string) string {
	return normalizeEmojiSetting(raw, DefaultThinkingEmoji)
}

// NormalizeDoneEmoji trims whitespace and optional leading/trailing ':' characters
// from a done emoji setting. Empty input defaults to DefaultDoneEmoji;
// "off" or "none" (case-insensitive) normalize to "off".
func NormalizeDoneEmoji(raw string) string {
	return normalizeEmojiSetting(raw, DefaultDoneEmoji)
}

func normalizeEmojiSetting(raw, defaultVal string) string {
	v := strings.TrimSpace(raw)
	v = strings.Trim(v, ":")
	v = strings.TrimSpace(v)
	if v == "" {
		return defaultVal
	}
	if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") {
		return "off"
	}
	return v
}

// DefaultStateDir returns ~/.gian-slack-bridge (or .gian-slack-bridge if home cannot be resolved).
func DefaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return DefaultStateDirName
	}
	return filepath.Join(home, DefaultStateDirName)
}

// DefaultBotAppsFile returns ~/.gian-slack-bridge-bots.json (or .gian-slack-bridge-bots.json if home cannot be resolved).
func DefaultBotAppsFile() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return DefaultBotAppsFileName
	}
	return filepath.Join(home, DefaultBotAppsFileName)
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
		ThinkingEmoji:    NormalizeThinkingEmoji(get("SLACK_THINKING_EMOJI")),
		DoneEmoji:        NormalizeDoneEmoji(get("SLACK_DONE_EMOJI")),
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

	if rawBotAppsFile := get("SLACK_BOT_APPS_FILE"); rawBotAppsFile != "" {
		cfg.BotAppsFile = ExpandPath(rawBotAppsFile)
		apps, err := LoadBotAppsFile(cfg.BotAppsFile)
		if err != nil {
			return Config{}, err
		}
		cfg.BotApps = apps
	}

	return cfg, nil
}

// LoadBotAppsFile reads and validates a JSON array of per-bot Slack App configurations.
func LoadBotAppsFile(path string) ([]BotAppConfig, error) {
	path = ExpandPath(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read bot apps file %s: %w", path, err)
	}
	var apps []BotAppConfig
	if err := json.Unmarshal(raw, &apps); err != nil {
		return nil, fmt.Errorf("parse bot apps file %s: %w", path, err)
	}
	seen := make(map[string]struct{}, len(apps))
	for i := range apps {
		apps[i].GianMemberID = strings.TrimSpace(apps[i].GianMemberID)
		apps[i].DisplayName = strings.TrimSpace(apps[i].DisplayName)
		apps[i].SlackAppID = strings.TrimSpace(apps[i].SlackAppID)
		apps[i].SlackBotUserID = strings.TrimSpace(apps[i].SlackBotUserID)
		apps[i].SlackBotID = strings.TrimSpace(apps[i].SlackBotID)
		apps[i].SlackDMChannelID = strings.TrimSpace(apps[i].SlackDMChannelID)
		apps[i].SlackBotToken = strings.TrimSpace(apps[i].SlackBotToken)
		apps[i].SlackAppToken = strings.TrimSpace(apps[i].SlackAppToken)
		if err := validateBotAppConfig(i, apps[i], seen); err != nil {
			return nil, fmt.Errorf("bot apps file %s: %w", path, err)
		}
	}
	return apps, nil
}

func validateBotAppConfig(idx int, app BotAppConfig, seen map[string]struct{}) error {
	if app.GianMemberID == "" {
		return fmt.Errorf("bot_apps[%d]: missing gian_member_id", idx)
	}
	if _, dup := seen[app.GianMemberID]; dup {
		return fmt.Errorf("bot_apps[%d]: duplicate gian_member_id %q", idx, app.GianMemberID)
	}
	seen[app.GianMemberID] = struct{}{}
	if app.SlackBotToken == "" {
		return fmt.Errorf("bot_apps[%d] (%s): missing slack_bot_token", idx, app.GianMemberID)
	}
	if app.SlackAppToken == "" {
		return fmt.Errorf("bot_apps[%d] (%s): missing slack_app_token", idx, app.GianMemberID)
	}
	return nil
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
	seen := make(map[string]struct{}, len(c.BotApps))
	for i, app := range c.BotApps {
		if err := validateBotAppConfig(i, app, seen); err != nil {
			return err
		}
	}
	return nil
}

// RedactedSummary returns a safe log string that never exposes tokens or secrets.
func (c Config) RedactedSummary() string {
	return fmt.Sprintf(
		"gian_im_url=%q state_dir=%q owner_user_id=%q user_token_set=%t channel_map_entries=%d auto_channels=%t backfill=%d bot_apps=%d thinking_emoji=%q done_emoji=%q",
		c.GianIMURL,
		c.StateDir,
		c.SlackOwnerUserID,
		c.SlackUserToken != "",
		len(c.ChannelMap),
		c.AutoChannels,
		c.Backfill,
		len(c.BotApps),
		NormalizeThinkingEmoji(c.ThinkingEmoji),
		NormalizeDoneEmoji(c.DoneEmoji),
	)
}
