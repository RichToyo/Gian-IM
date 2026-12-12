package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/adminweb"
	"github.com/RichToyo/Gian-IM/server/internal/config"
	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func main() {
	if err := runCLI(context.Background(), os.Args[1:], os.Stdout, nil); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// runCLI executes gian-im-admin subcommands. When svcOverride is nil, it connects to MySQL using GIAN_IM_MYSQL_DSN.
func runCLI(ctx context.Context, args []string, out io.Writer, svcOverride *admin.Service) error {
	if len(args) == 0 {
		printUsage(out)
		return fmt.Errorf("missing command")
	}

	if args[0] == "hash-password" {
		return runHashPassword(args[1:], out)
	}

	svc := svcOverride
	var cleanup func()
	if svc == nil {
		cfg, err := config.LoadFromEnv()
		if err != nil {
			return err
		}
		sqlDB, err := db.Open(ctx, cfg.MySQLDSN)
		if err != nil {
			return err
		}
		cleanup = func() { _ = sqlDB.Close() }
		defer cleanup()

		if cfg.AutoMigrate {
			if err := db.Migrate(ctx, sqlDB); err != nil {
				return err
			}
		}
		svc = admin.NewService(store.NewMySQLStore(sqlDB), nil)
	}

	switch args[0] {
	case "enroll":
		return runEnroll(ctx, svc, args[1:], out)
	case "devices":
		return runDevices(ctx, svc, args[1:], out)
	case "members":
		return runMembers(ctx, svc, args[1:], out)
	default:
		printUsage(out)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runHashPassword(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("hash-password", flag.ContinueOnError)
	password := fs.String("password", "", "Plaintext admin password to hash with Argon2id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*password) == "" {
		return fmt.Errorf("--password is required")
	}
	hash, err := adminweb.HashPasswordArgon2id(*password)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, hash)
	return err
}

func runEnroll(ctx context.Context, svc *admin.Service, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("enroll requires subcommand: create | list | revoke")
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("enroll create", flag.ContinueOnError)
		newHuman := fs.Bool("new-human", false, "Create enrollment code for a new human member")
		handle := fs.String("handle", "", "Handle for new human member")
		name := fs.String("name", "", "Display name for new human member")
		memberID := fs.String("member", "", "Existing active human member_id")
		ttl := fs.Duration("ttl", admin.DefaultEnrollmentTTL, "Code TTL (default 15m, max 24h)")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}

		var (
			code      *model.EnrollmentCode
			plaintext string
			err       error
		)
		if *newHuman {
			if *memberID != "" {
				return fmt.Errorf("--new-human and --member are mutually exclusive")
			}
			code, plaintext, err = svc.CreateNewHumanEnrollmentCode(ctx, *handle, *name, *ttl, "cli")
		} else if *memberID != "" {
			code, plaintext, err = svc.CreateExistingHumanEnrollmentCode(ctx, *memberID, *ttl, "cli")
		} else {
			return fmt.Errorf("specify either --new-human --handle <h> --name <n> or --member <member_id>")
		}
		if err != nil {
			return err
		}

		if *jsonOut {
			return json.NewEncoder(out).Encode(map[string]any{
				"code_id":         code.ID,
				"enrollment_code": plaintext,
				"mode":            code.Mode,
				"expires_at":      code.ExpiresAt,
			})
		}
		fmt.Fprintf(out, "Code ID:         %s\n", code.ID)
		fmt.Fprintf(out, "Enrollment Code: %s\n", plaintext)
		fmt.Fprintf(out, "Mode:            %s\n", code.Mode)
		fmt.Fprintf(out, "Expires At:      %s\n", code.ExpiresAt.Time.UTC().Format(model.TimestampLayout))
		return nil

	case "list":
		codes, err := svc.ListEnrollmentCodes(ctx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tMODE\tTARGET\tSTATUS\tEXPIRES_AT")
		for _, c := range codes {
			target := ""
			if c.NewHandle != nil {
				target = "@" + *c.NewHandle
			} else if c.TargetMemberID != nil {
				target = *c.TargetMemberID
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.ID, c.Mode, target, c.Status(now), c.ExpiresAt.Time.UTC().Format(model.TimestampLayout))
		}
		return tw.Flush()

	case "revoke":
		if len(args) < 2 {
			return fmt.Errorf("usage: gian-im-admin enroll revoke <code_id>")
		}
		c, err := svc.RevokeEnrollmentCode(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Revoked enrollment code %s\n", c.ID)
		return nil

	default:
		return fmt.Errorf("unknown enroll subcommand %q", args[0])
	}
}

func runDevices(ctx context.Context, svc *admin.Service, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("devices requires subcommand: list | revoke")
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("devices list", flag.ContinueOnError)
		memberID := fs.String("member", "", "Filter by member_id")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		devices, err := svc.ListDevices(ctx, *memberID)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tMEMBER_ID\tLABEL\tPLATFORM\tSTATUS\tCREATED_AT")
		for _, d := range devices {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.MemberID, d.DeviceLabel, d.Platform, d.Status, d.CreatedAt.Time.UTC().Format(model.TimestampLayout))
		}
		return tw.Flush()

	case "revoke":
		if len(args) < 2 {
			return fmt.Errorf("usage: gian-im-admin devices revoke <device_id>")
		}
		dev, err := svc.RevokeDevice(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Revoked device %s (member %s)\n", dev.ID, dev.MemberID)
		return nil

	default:
		return fmt.Errorf("unknown devices subcommand %q", args[0])
	}
}

func runMembers(ctx context.Context, svc *admin.Service, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("members requires subcommand: list | offboard")
	}
	switch args[0] {
	case "list":
		members, err := svc.ListMembers(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tKIND\tHANDLE\tDISPLAY_NAME\tSTATUS\tHOST_DEVICE")
		for _, m := range members {
			hd := "-"
			if m.HostDeviceID != nil {
				hd = *m.HostDeviceID
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", m.ID, m.Kind, m.Handle, m.DisplayName, m.Status, hd)
		}
		return tw.Flush()

	case "offboard":
		if len(args) < 2 {
			return fmt.Errorf("usage: gian-im-admin members offboard <member_id>")
		}
		res, err := svc.OffboardMember(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Offboarded member %s (@%s): revoked %d devices, offboarded %d hosted bots\n",
			res.Member.ID, res.Member.Handle, len(res.RevokedDeviceIDs), len(res.OffboardedBots))
		return nil

	default:
		return fmt.Errorf("unknown members subcommand %q", args[0])
	}
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, `Gian-IM Server Admin CLI

Usage:
  gian-im-admin enroll create --new-human --handle <handle> --name <display_name> [--ttl 15m] [--json]
  gian-im-admin enroll create --member <member_id> [--ttl 15m] [--json]
  gian-im-admin enroll list
  gian-im-admin enroll revoke <code_id>
  gian-im-admin devices list [--member <member_id>]
  gian-im-admin devices revoke <device_id>
  gian-im-admin members list
  gian-im-admin members offboard <member_id>
  gian-im-admin hash-password --password <secret>`)
}
