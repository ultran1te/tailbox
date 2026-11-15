package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ultran1te/tailbox/internal/fly"
	"github.com/ultran1te/tailbox/internal/orchestrator"
	"github.com/ultran1te/tailbox/internal/tailscale"
)

const (
	defaultSandboxImage = "ghcr.io/ultran1te/tailbox-sandbox:latest"
	defaultUpTimeout    = 60 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	os.Exit(code)
}

func run(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if len(args) == 0 {
		printRootUsage(stderr)
		return 2
	}

	switch args[0] {
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return 0
	case "up":
		if err := runUp(ctx, args[1:], getenv, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintf(stderr, "tailbox up: %v\n", err)
			return 1
		}
		return 0
	case "ls":
		if err := runLS(ctx, args[1:], getenv, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintf(stderr, "tailbox ls: %v\n", err)
			return 1
		}
		return 0
	case "down":
		if err := runDown(ctx, args[1:], getenv, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintf(stderr, "tailbox down: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "tailbox: unknown subcommand %q\n\n", args[0])
		printRootUsage(stderr)
		return 2
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, `tailbox — zero-public-port ephemeral Linux sandboxes on Fly.io + Tailscale SSH

Usage:
  tailbox up [name] [-region iad] [-cpus 1] [-memory 256] [-ttl 30m] [-image <ref>] [-timeout 60s] [-json]
  tailbox ls [-json]
  tailbox down <name> [-json]

Required Environment Variables:
  TS_OAUTH_CLIENT_ID      Tailscale OAuth client ID
  TS_OAUTH_CLIENT_SECRET  Tailscale OAuth client secret
  FLY_API_TOKEN           Fly.io Machines API token
  FLY_APP_NAME            Target Fly.io application name

Optional Environment Variables:
  TS_TAILNET              Tailscale tailnet name (default: "-")
  TS_TAG                  Tailscale ACL tag for sandboxes (default: "tag:sandbox")
  TAILBOX_IMAGE           Default sandbox image (default: "ghcr.io/ultran1te/tailbox-sandbox:latest")`)
}

type envConfig struct {
	tsClientID     string
	tsClientSecret string
	tsTailnet      string
	tsTag          string
	flyToken       string
	flyAppName     string
	defaultImage   string
}

func loadEnvConfig(getenv func(string) string) (envConfig, error) {
	cfg := envConfig{
		tsClientID:     strings.TrimSpace(getenv("TS_OAUTH_CLIENT_ID")),
		tsClientSecret: strings.TrimSpace(getenv("TS_OAUTH_CLIENT_SECRET")),
		tsTailnet:      firstNonEmpty(getenv("TS_TAILNET"), tailscale.DefaultTailnet),
		tsTag:          firstNonEmpty(getenv("TS_TAG"), orchestrator.DefaultTag),
		flyToken:       strings.TrimSpace(getenv("FLY_API_TOKEN")),
		flyAppName:     strings.TrimSpace(getenv("FLY_APP_NAME")),
		defaultImage:   firstNonEmpty(getenv("TAILBOX_IMAGE"), defaultSandboxImage),
	}

	if cfg.tsClientID == "" {
		return envConfig{}, errors.New("missing required environment variable TS_OAUTH_CLIENT_ID")
	}
	if cfg.tsClientSecret == "" {
		return envConfig{}, errors.New("missing required environment variable TS_OAUTH_CLIENT_SECRET")
	}
	if cfg.flyToken == "" {
		return envConfig{}, errors.New("missing required environment variable FLY_API_TOKEN")
	}
	if cfg.flyAppName == "" {
		return envConfig{}, errors.New("missing required environment variable FLY_APP_NAME")
	}
	return cfg, nil
}

func buildOrchestrator(getenv func(string) string, cfg envConfig) (*orchestrator.Orchestrator, error) {
	var tsOpts []tailscale.Option
	tsOpts = append(tsOpts, tailscale.WithTailnet(cfg.tsTailnet))
	if tsURL := strings.TrimSpace(getenv("TS_API_URL")); tsURL != "" {
		tsOpts = append(tsOpts, tailscale.WithBaseURL(tsURL))
	}

	tsClient, err := tailscale.NewClient(cfg.tsClientID, cfg.tsClientSecret, tsOpts...)
	if err != nil {
		return nil, err
	}

	var flyOpts []fly.Option
	if flyURL := strings.TrimSpace(getenv("FLY_API_URL")); flyURL != "" {
		flyOpts = append(flyOpts, fly.WithBaseURL(flyURL))
	}

	flyClient, err := fly.NewClient(cfg.flyToken, cfg.flyAppName, flyOpts...)
	if err != nil {
		return nil, err
	}

	return orchestrator.New(
		tsClient,
		flyClient,
		orchestrator.WithDefaultTag(cfg.tsTag),
	)
}

func runUp(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultImg := firstNonEmpty(getenv("TAILBOX_IMAGE"), defaultSandboxImage)

	var (
		flagName string
		region   string
		cpus     int
		memoryMB int
		ttl      time.Duration
		image    string
		timeout  time.Duration
		asJSON   bool
	)
	fs.StringVar(&flagName, "name", "", "Sandbox name (optional; may also be passed positionally)")
	fs.StringVar(&region, "region", fly.DefaultRegion, "Fly.io region code")
	fs.IntVar(&cpus, "cpus", fly.DefaultCPUs, "Shared vCPU count")
	fs.IntVar(&memoryMB, "memory", fly.DefaultMemoryMB, "Memory allocation in MiB")
	fs.DurationVar(&ttl, "ttl", orchestrator.DefaultTTL, "Sandbox self-destruct TTL")
	fs.StringVar(&image, "image", defaultImg, "Sandbox container image reference (env: TAILBOX_IMAGE)")
	fs.DurationVar(&timeout, "timeout", defaultUpTimeout, "Maximum wait for Tailscale readiness")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: tailbox up [name] [-region iad] [-cpus 1] [-memory 256] [-ttl 30m] [-image <ref>] [-timeout 60s] [-json]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		return err
	}

	pos := fs.Args()
	name := strings.TrimSpace(flagName)
	if name == "" && len(pos) == 1 {
		name = strings.TrimSpace(pos[0])
		pos = nil
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(pos, " "))
	}
	if name != "" {
		if err := orchestrator.ValidateSandboxName(name); err != nil {
			return err
		}
	}

	cfg, err := loadEnvConfig(getenv)
	if err != nil {
		return err
	}
	orch, err := buildOrchestrator(getenv, cfg)
	if err != nil {
		return err
	}

	var statusFn func(string)
	if !asJSON {
		statusFn = func(msg string) {
			fmt.Fprintf(stderr, "==> %s\n", msg)
		}
	}

	sb, err := orch.Up(ctx, orchestrator.UpOptions{
		Name:        name,
		Image:       image,
		Region:      region,
		Tag:         cfg.tsTag,
		TTL:         ttl,
		CPUs:        cpus,
		MemoryMB:    memoryMB,
		WaitTimeout: timeout,
		OnStatus:    statusFn,
	})
	if err != nil {
		return err
	}

	if asJSON {
		return writeJSON(stdout, sb)
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "Name:\t%s\n", sb.Name)
	fmt.Fprintf(tw, "Region:\t%s\n", sb.Region)
	fmt.Fprintf(tw, "MachineID:\t%s\n", sb.MachineID)
	fmt.Fprintf(tw, "TailscaleIP:\t%s\n", sb.TailscaleIP)
	fmt.Fprintf(tw, "DNSName:\t%s\n", dashIfEmpty(sb.DNSName))
	fmt.Fprintf(tw, "SSH:\t%s\n", sb.SSHCommand)
	return tw.Flush()
}

func runLS(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	fs.BoolVar(&asJSON, "json", false, "Emit JSON array output")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: tailbox ls [-json]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}

	cfg, err := loadEnvConfig(getenv)
	if err != nil {
		return err
	}
	orch, err := buildOrchestrator(getenv, cfg)
	if err != nil {
		return err
	}

	sandboxes, err := orch.List(ctx)
	if err != nil {
		return err
	}

	if asJSON {
		return writeJSON(stdout, sandboxes)
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tREGION\tTAILSCALE IP\tDNS NAME\tMACHINE ID")
	for _, sb := range sandboxes {
		fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			dashIfEmpty(sb.Name),
			dashIfEmpty(sb.State),
			dashIfEmpty(sb.Region),
			dashIfEmpty(sb.TailscaleIP),
			dashIfEmpty(sb.DNSName),
			dashIfEmpty(sb.MachineID),
		)
	}
	return tw.Flush()
}

func runDown(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: tailbox down <name> [-json]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		return err
	}

	if fs.NArg() != 1 {
		return errors.New("sandbox name is required (usage: tailbox down <name> [-json])")
	}
	targetName := strings.TrimSpace(fs.Arg(0))
	if err := orchestrator.ValidateSandboxName(targetName); err != nil {
		return err
	}

	cfg, err := loadEnvConfig(getenv)
	if err != nil {
		return err
	}
	orch, err := buildOrchestrator(getenv, cfg)
	if err != nil {
		return err
	}

	res, err := orch.Down(ctx, targetName)
	if err != nil {
		return err
	}

	if asJSON {
		return writeJSON(stdout, res)
	}

	fmt.Fprintf(
		stdout,
		"destroyed sandbox %s (fly machines: %d, tailscale devices: %d)\n",
		res.Name,
		len(res.DestroyedMachineIDs),
		len(res.DeletedDeviceIDs),
	)
	return nil
}

// reorderFlagsFirst allows positional arguments such as `tailbox up mybox -region iad -json`
// and `tailbox down mybox -json` to work naturally with Go's standard library flag.FlagSet.
func reorderFlagsFirst(fs *flag.FlagSet, args []string) []string {
	type boolFlag interface {
		IsBoolFlag() bool
	}

	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}

		flags = append(flags, arg)
		if strings.Contains(arg, "=") {
			continue
		}

		name := strings.TrimLeft(arg, "-")
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}

	return append(flags, positionals...)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
