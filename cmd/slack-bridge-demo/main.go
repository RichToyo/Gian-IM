// Command slack-bridge-demo runs a standalone single-app bidirectional bridge
// between Gian-IM (V2 SDK + Ed25519 device auth) and Slack (Web API + Socket Mode).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"

	slackbridge "github.com/RichToyo/Gian-IM/pkg/bridge/slack"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		envFile           string
		botAppsFile       string
		enrollCode        string
		listConversations bool
		backfill          int
		autoChannels      bool
		stateDir          string
		thinkingEmoji     string
		doneEmoji         string
	)

	flag.StringVar(&envFile, "env-file", "", "Path to env file (default: ~/.gian-slack-bridge.env if present)")
	flag.StringVar(&botAppsFile, "bot-apps-file", "", "Path to JSON file with per-bot native Slack Apps (default: ~/.gian-slack-bridge-bots.json if present)")
	flag.StringVar(&enrollCode, "enroll", "", "Enroll a new bridge device once using a Gian-IM invite/enrollment code")
	flag.BoolVar(&listConversations, "list-conversations", false, "List Gian-IM conversations and Slack channels, then exit")
	flag.IntVar(&backfill, "backfill", -1, "Backfill the latest N main-timeline messages (+ thread replies) per mapped conversation on startup")
	flag.BoolVar(&autoChannels, "auto-channels", false, "Auto-create or reuse private Slack channels for unmapped Gian-IM conversations")
	flag.StringVar(&stateDir, "state-dir", "", "Override GIAN_BRIDGE_STATE_DIR (default: ~/.gian-slack-bridge)")
	flag.StringVar(&thinkingEmoji, "thinking-emoji", "", "Slack emoji shortcode for bot working/thinking indicator (default: gian_thinking; 'off' or 'none' disables)")
	flag.StringVar(&doneEmoji, "done-emoji", "", "Slack emoji shortcode for bot completion reaction (default: white_check_mark; 'off' or 'none' disables)")
	flag.Parse()

	logger := log.New(os.Stderr, "", log.LstdFlags)

	resolvedEnvFile := strings.TrimSpace(envFile)
	if resolvedEnvFile == "" {
		defaultEnv := slackbridge.ExpandPath("~/.gian-slack-bridge.env")
		if _, err := os.Stat(defaultEnv); err == nil {
			resolvedEnvFile = defaultEnv
		}
	}

	cfg, err := slackbridge.LoadConfig(resolvedEnvFile)
	if err != nil {
		logger.Printf("error loading configuration: %v", err)
		return 1
	}
	if strings.TrimSpace(stateDir) != "" {
		cfg.StateDir = slackbridge.ExpandPath(stateDir)
	}
	if backfill >= 0 {
		cfg.Backfill = backfill
	}
	if autoChannels {
		cfg.AutoChannels = true
	}
	if strings.TrimSpace(thinkingEmoji) != "" {
		cfg.ThinkingEmoji = slackbridge.NormalizeThinkingEmoji(thinkingEmoji)
	}
	if strings.TrimSpace(doneEmoji) != "" {
		cfg.DoneEmoji = slackbridge.NormalizeDoneEmoji(doneEmoji)
	}

	resolvedBotAppsFile := strings.TrimSpace(botAppsFile)
	if resolvedBotAppsFile != "" {
		resolvedBotAppsFile = slackbridge.ExpandPath(resolvedBotAppsFile)
		apps, err := slackbridge.LoadBotAppsFile(resolvedBotAppsFile)
		if err != nil {
			logger.Printf("error loading bot apps file: %v", err)
			return 1
		}
		cfg.BotAppsFile = resolvedBotAppsFile
		cfg.BotApps = apps
	} else if cfg.BotAppsFile == "" {
		defaultBotApps := slackbridge.DefaultBotAppsFile()
		if _, err := os.Stat(defaultBotApps); err == nil {
			apps, err := slackbridge.LoadBotAppsFile(defaultBotApps)
			if err != nil {
				logger.Printf("error loading default bot apps file %s: %v", defaultBotApps, err)
				return 1
			}
			cfg.BotAppsFile = defaultBotApps
			cfg.BotApps = apps
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Mode 1: One-time device enrollment.
	if strings.TrimSpace(enrollCode) != "" {
		if cfg.GianIMURL == "" {
			logger.Printf("error: GIAN_IM_URL is required for --enroll")
			return 1
		}
		id, err := slackbridge.Enroll(ctx, nil, cfg.GianIMURL, enrollCode, cfg.DeviceLabel, cfg.StateDir)
		if err != nil {
			logger.Printf("enrollment failed: %v", err)
			return 1
		}
		fmt.Printf("Enrolled bridge device successfully.\n")
		fmt.Printf("  state_dir:  %s\n", cfg.StateDir)
		fmt.Printf("  device_id:  %s\n", id.DeviceID)
		fmt.Printf("  member_id:  %s\n", id.MemberID)
		if id.CompanyID != "" {
			fmt.Printf("  company_id: %s\n", id.CompanyID)
		}
		if id.Handle != "" {
			fmt.Printf("  handle:     %s\n", id.Handle)
		}
		fmt.Printf("  key_file:   %s (chmod 600)\n", filepath.Join(cfg.StateDir, "device.json"))
		return 0
	}

	// Mode 2: List Gian-IM conversations and Slack channels for easy channel mapping.
	if listConversations {
		if cfg.GianIMURL == "" {
			logger.Printf("error: GIAN_IM_URL is required for --list-conversations")
			return 1
		}
		if cfg.SlackBotToken == "" {
			logger.Printf("error: SLACK_BOT_TOKEN is required for --list-conversations")
			return 1
		}
		bridge, err := slackbridge.NewFromConfig(ctx, cfg, logger)
		if err != nil {
			logger.Printf("init failed: %v", err)
			return 1
		}
		defer bridge.Close()

		overview, err := bridge.ListOverview(ctx)
		if err != nil {
			logger.Printf("list conversations failed: %v", err)
			return 1
		}
		printOverview(overview)
		return 0
	}

	// Mode 3: Run bidirectional bridge.
	if err := cfg.Validate(); err != nil {
		logger.Printf("invalid configuration: %v", err)
		return 1
	}
	bridge, err := slackbridge.NewFromConfig(ctx, cfg, logger)
	if err != nil {
		logger.Printf("init failed: %v", err)
		return 1
	}
	defer bridge.Close()

	if err := bridge.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Printf("bridge exited with error: %v", err)
		return 1
	}
	logger.Printf("[bridge] shutdown complete")
	return 0
}

func printOverview(ov slackbridge.ConversationOverview) {
	fmt.Println("=== Gian-IM Conversations ===")
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "GIAN_CONV_ID\tKIND\tNAME/SLUG\tARCHIVED\tMAPPED_SLACK_CHANNEL")
	for _, item := range ov.GianConversations {
		mapped := item.SlackChannelID
		if mapped == "" {
			mapped = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\n",
			item.Conversation.ID,
			item.Conversation.Kind,
			item.DisplayLabel,
			item.Conversation.Archived,
			mapped,
		)
	}
	_ = tw.Flush()

	fmt.Println()
	fmt.Println("=== Slack Channels ===")
	tw2 := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw2, "SLACK_CHANNEL_ID\tNAME\tPRIVATE\tBOT_IS_MEMBER")
	for _, ch := range ov.SlackChannels {
		fmt.Fprintf(tw2, "%s\t#%s\t%t\t%t\n", ch.ID, ch.Name, ch.IsPrivate, ch.IsMember)
	}
	_ = tw2.Flush()
}
