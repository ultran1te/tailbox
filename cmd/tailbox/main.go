package main

import (
	"bufio"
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
	"time"

	"github.com/ultran1te/tailbox/internal/fly"
	"github.com/ultran1te/tailbox/internal/orchestrator"
	"github.com/ultran1te/tailbox/internal/tailscale"
	"github.com/ultran1te/tailbox/internal/ui"
)

const (
	defaultSandboxImage = "ghcr.io/ultran1te/tailbox-sandbox:latest"
	defaultUpTimeout    = 60 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	getenv := withDotEnvFallback(os.Getenv, ".env")
	code := run(ctx, os.Args[1:], getenv, os.Stdin, os.Stdout, os.Stderr, nil)
	os.Exit(code)
}

func run(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sshBuilder sshCommandBuilder,
) int {
	if len(args) == 0 {
		printRootUsage(stderr, getenv)
		return 2
	}

	errTheme := ui.Detect(stderr, getenv)

	switch args[0] {
	case "__complete":
		return runHiddenComplete(ctx, args[1:], getenv, stdout)
	case "-h", "--help", "help":
		printRootUsage(stdout, getenv)
		return 0
	case "completion":
		if err := runCompletion(args[1:], getenv, stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox completion: "+err.Error()))
			return 1
		}
		return 0
	case "up":
		if err := runUp(ctx, args[1:], getenv, stdin, stdout, stderr, sshBuilder); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			var codeErr exitCodeError
			if errors.As(err, &codeErr) {
				return codeErr.code
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox up: "+err.Error()))
			return 1
		}
		return 0
	case "ls":
		if err := runLS(ctx, args[1:], getenv, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox ls: "+err.Error()))
			return 1
		}
		return 0
	case "down":
		if err := runDown(ctx, args[1:], getenv, stdout, stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox down: "+err.Error()))
			return 1
		}
		return 0
	case "ssh":
		if err := runSSH(ctx, args[1:], getenv, stdin, stdout, stderr, sshBuilder, nil); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			var codeErr exitCodeError
			if errors.As(err, &codeErr) {
				return codeErr.code
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox ssh: "+err.Error()))
			return 1
		}
		return 0
	case "exec":
		if err := runExec(ctx, args[1:], getenv, stdin, stdout, stderr, sshBuilder); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			var codeErr exitCodeError
			if errors.As(err, &codeErr) {
				return codeErr.code
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.CrossGlyph(), errTheme.Coral("tailbox exec: "+err.Error()))
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "  %s %s\n\n", errTheme.CrossGlyph(), errTheme.Coral(fmt.Sprintf("unknown subcommand %q", args[0])))
		printRootUsage(stderr, getenv)
		return 2
	}
}

func printRootUsage(w io.Writer, getenv func(string) string) {
	t := ui.Detect(w, getenv)
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, t.RenderBanner())
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.Indigo("COMMANDS"))
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("up        "), "Provision a disposable sandbox and wait for Tailscale SSH")
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("ls        "), "List active, pending, and orphaned sandboxes")
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("ssh       "), "Connect interactively via Tailscale SSH (arrow-key menu or name)")
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("exec      "), "Execute a command inside a sandbox (or ephemeral -rm)")
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("down      "), "Destroy one, several, or all managed sandboxes")
	fmt.Fprintf(w, "    %s    %s\n", t.BoldCyan("completion"), "Generate shell tab-completion (bash, zsh, fish)")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.Indigo("USAGE"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox up")+" "+t.Muted("[name] [-ssh] [-region iad] [-cpus 1] [-memory 256] [-ttl 30m] [-json]"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox ls")+" "+t.Muted("[-json]"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox ssh")+" "+t.Muted("[-u root] [name]"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox exec")+" "+t.Muted("[-u root] [-t] [-rm] [-json] [name] -- <cmd> [args...]"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox down")+" "+t.Muted("[name...] [-all] [-json]"))
	fmt.Fprintln(w, "    "+t.Bright("tailbox completion")+" "+t.Muted("<bash|zsh|fish>"))
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.Indigo("ENVIRONMENT"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("TS_OAUTH_CLIENT_ID    "), t.Muted("Tailscale OAuth client ID (required)"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("TS_OAUTH_CLIENT_SECRET"), t.Muted("Tailscale OAuth client secret (required)"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("FLY_API_TOKEN         "), t.Muted("Fly.io Machines API token (required)"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("FLY_APP_NAME          "), t.Muted("Target Fly.io app name (required)"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("TS_TAILNET            "), t.Muted("Tailnet organization (default: \"-\")"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("TS_TAG                "), t.Muted("Sandbox ACL tag (default: \"tag:sandbox\")"))
	fmt.Fprintf(w, "    %s   %s\n", t.Teal("TAILBOX_IMAGE         "), t.Muted("Sandbox image (default: \""+defaultSandboxImage+"\")"))
	fmt.Fprintln(w, "")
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
	tsOpts := []tailscale.Option{
		tailscale.WithTailnet(cfg.tsTailnet),
	}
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

func runUp(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	buildSSH sshCommandBuilder,
) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultImg := firstNonEmpty(getenv("TAILBOX_IMAGE"), defaultSandboxImage)

	var (
		flagName   string
		region     string
		cpus       int
		memoryMB   int
		ttl        time.Duration
		image      string
		timeout    time.Duration
		connectSSH bool
		user       string
		asJSON     bool
	)
	fs.StringVar(&flagName, "name", "", "Sandbox name (optional; may also be passed positionally)")
	fs.StringVar(&region, "region", fly.DefaultRegion, "Fly.io region code")
	fs.IntVar(&cpus, "cpus", fly.DefaultCPUs, "Shared vCPU count")
	fs.IntVar(&memoryMB, "memory", fly.DefaultMemoryMB, "Memory allocation in MiB")
	fs.DurationVar(&ttl, "ttl", orchestrator.DefaultTTL, "Sandbox self-destruct TTL")
	fs.StringVar(&image, "image", defaultImg, "Sandbox container image reference (env: TAILBOX_IMAGE)")
	fs.DurationVar(&timeout, "timeout", defaultUpTimeout, "Maximum wait for Tailscale readiness")
	fs.BoolVar(&connectSSH, "ssh", false, "Immediately open an interactive Tailscale SSH session when ready")
	fs.StringVar(&user, "user", "root", "Remote SSH user when using -ssh")
	fs.StringVar(&user, "u", "root", "Remote SSH user shorthand when using -ssh")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	fs.Usage = func() {
		t := ui.Detect(stderr, getenv)
		fmt.Fprintln(stderr, t.RenderHeader("up", "provision a zero-port Firecracker sandbox"))
		fmt.Fprintln(stderr, "\nUsage: tailbox up [name] [-ssh] [-u root] [-region iad] [-cpus 1] [-memory 256] [-ttl 30m] [-image <ref>] [-timeout 60s] [-json]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		return err
	}

	if connectSSH && asJSON {
		return errors.New("cannot combine -ssh interactive session with -json output")
	}
	user = strings.TrimSpace(user)
	if !posixUserRe.MatchString(user) {
		return fmt.Errorf("invalid ssh user %q: must match ^[a-z_][a-z0-9_-]{0,31}$", user)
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

	errTheme := ui.Detect(stderr, getenv)
	outTheme := ui.Detect(stdout, getenv)

	var tracker *ui.StepTracker
	var stepFn func(orchestrator.UpStepEvent)
	if !asJSON {
		fmt.Fprintln(stderr, errTheme.RenderHeader("up", fmt.Sprintf("region=%s · ttl=%s", region, ttl)))
		tracker = ui.NewStepTracker(stderr, errTheme)
		stepFn = func(ev orchestrator.UpStepEvent) {
			if ev.Done {
				tracker.CompleteStep(ev.Step, ev.Total, ev.Message)
			} else {
				tracker.StartStep(ev.Step, ev.Total, ev.Message)
			}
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
		OnStep:      stepFn,
	})
	if tracker != nil {
		tracker.Close()
	}
	if err != nil {
		return err
	}

	if asJSON {
		return writeJSON(stdout, sb)
	}

	if IsSameStreamOrBothTTY(stdout, stderr) {
		fmt.Fprintln(stderr, "")
	}
	sshCmd := sb.SSHCommand
	if user != "root" {
		sshCmd = fmt.Sprintf("ssh %s@%s", user, sb.Name)
	}
	sshLink := fmt.Sprintf("ssh://%s@%s", user, firstNonEmpty(sb.TailscaleIP, sb.Name))

	card := outTheme.RenderCard("Sandbox Ready", []ui.CardField{
		{Label: "Name", Value: sb.Name, Highlight: "name"},
		{Label: "Status", Value: sb.State, Highlight: "status"},
		{Label: "Region", Value: sb.Region},
		{Label: "Machine ID", Value: sb.MachineID},
		{Label: "Tailscale IP", Value: sb.TailscaleIP, Highlight: "ip"},
		{Label: "DNS Name", Value: dashIfEmpty(sb.DNSName)},
		{Label: "SSH", Value: sshCmd, Highlight: "cmd", LinkURL: sshLink},
		{Label: "Quick SSH", Value: fmt.Sprintf("tailbox ssh %s", sb.Name), Highlight: "cmd"},
		{Label: "Exec", Value: fmt.Sprintf("tailbox exec %s -- <cmd>", sb.Name), Highlight: "cmd"},
	})
	fmt.Fprintln(stdout, card)

	if connectSSH {
		fmt.Fprintln(stderr, "")
		return connectInteractiveSSH(ctx, user, sb, errTheme, stdin, stdout, stderr, buildSSH)
	}
	return nil
}

func runLS(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var asJSON bool
	fs.BoolVar(&asJSON, "json", false, "Emit JSON array output")
	fs.Usage = func() {
		t := ui.Detect(stderr, getenv)
		fmt.Fprintln(stderr, t.RenderHeader("ls", "list active and orphaned sandboxes"))
		fmt.Fprintln(stderr, "\nUsage: tailbox ls [-json]")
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

	outTheme := ui.Detect(stdout, getenv)
	fmt.Fprintln(stdout, outTheme.RenderHeader("ls", cfg.flyAppName))
	fmt.Fprintln(stdout, "")

	rows := make([]ui.TableRow, len(sandboxes))
	for i, sb := range sandboxes {
		rows[i] = ui.TableRow{
			Name:        sb.Name,
			State:       sb.State,
			Region:      sb.Region,
			TailscaleIP: sb.TailscaleIP,
			DNSName:     sb.DNSName,
			MachineID:   sb.MachineID,
		}
	}
	fmt.Fprintln(stdout, outTheme.RenderSandboxTable(rows))
	return nil
}

func runDown(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		allFlag bool
		asJSON  bool
	)
	fs.BoolVar(&allFlag, "all", false, "Destroy all managed sandboxes (also triggered when no names are given)")
	fs.BoolVar(&allFlag, "a", false, "Destroy all managed sandboxes (shorthand)")
	fs.BoolVar(&asJSON, "json", false, "Emit JSON output")
	fs.Usage = func() {
		t := ui.Detect(stderr, getenv)
		fmt.Fprintln(stderr, t.RenderHeader("down", "destroy one, multiple, or all sandboxes"))
		fmt.Fprintln(stderr, "\nUsage:")
		fmt.Fprintln(stderr, "  tailbox down <name> [name2 ...] [-json]   Destroy specific sandbox(es)")
		fmt.Fprintln(stderr, "  tailbox down [-all] [-json]               Destroy ALL managed sandboxes")
		fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		return err
	}

	names := fs.Args()
	if allFlag && len(names) > 0 {
		return errors.New("cannot combine -all with specific sandbox names")
	}
	for _, n := range names {
		if err := orchestrator.ValidateSandboxName(strings.TrimSpace(n)); err != nil {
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

	errTheme := ui.Detect(stderr, getenv)
	outTheme := ui.Detect(stdout, getenv)

	downAllMode := allFlag || len(names) == 0

	var tracker *ui.StepTracker
	var onEvent func(orchestrator.DownEvent)
	if !asJSON {
		detail := fmt.Sprintf("%d target(s)", len(names))
		if downAllMode {
			detail = "all managed sandboxes"
		}
		fmt.Fprintln(stderr, errTheme.RenderHeader("down", detail))
		tracker = ui.NewStepTracker(stderr, errTheme)
		onEvent = func(ev orchestrator.DownEvent) {
			if !ev.Done {
				tracker.StartStep(ev.Index, ev.Total, fmt.Sprintf("Destroying %q [%d/%d]", ev.Name, ev.Index, ev.Total))
				return
			}
			if ev.Err != nil {
				tracker.FailStep(fmt.Sprintf("%s: %v", ev.Name, ev.Err))
				return
			}
			mCount := 0
			dCount := 0
			if ev.Result != nil {
				mCount = len(ev.Result.DestroyedMachineIDs)
				dCount = len(ev.Result.DeletedDeviceIDs)
			}
			tracker.CompleteStep(
				ev.Index,
				ev.Total,
				fmt.Sprintf("Destroyed %s  (fly: %d, tailscale: %d)", outTheme.Cyan(ev.Name), mCount, dCount),
			)
		}
	}

	var (
		results []orchestrator.DownResult
		downErr error
	)
	if downAllMode {
		results, downErr = orch.DownAll(ctx, onEvent)
	} else {
		results, downErr = orch.DownMany(ctx, names, onEvent)
	}
	if tracker != nil {
		tracker.Close()
	}

	if asJSON {
		// Preserve single-object shape when tearing down a single explicit sandbox,
		// and emit a JSON array for multi-target or clean-all operations.
		if !downAllMode && len(names) == 1 {
			if downErr != nil {
				return downErr
			}
			if len(results) == 1 {
				return writeJSON(stdout, results[0])
			}
		}
		if encErr := writeJSON(stdout, results); encErr != nil {
			return encErr
		}
		return downErr
	}

	if downErr != nil {
		return downErr
	}

	if len(results) == 0 {
		fmt.Fprintf(stdout, "  %s %s\n", outTheme.CheckGlyph(), outTheme.Muted("No active sandboxes to clean up."))
		return nil
	}

	noun := "sandboxes"
	if len(results) == 1 {
		noun = "sandbox"
	}
	fmt.Fprintf(stdout, "  %s Cleaned up %d %s.\n", outTheme.InfoGlyph(), len(results), noun)
	return nil
}

func IsSameStreamOrBothTTY(a, b io.Writer) bool {
	return ui.IsTTY(a) && ui.IsTTY(b)
}

// withDotEnvFallback returns a getenv function that checks process env vars first,
// falling back to key=value entries parsed from dotEnvPath if present.
func withDotEnvFallback(baseGetenv func(string) string, dotEnvPath string) func(string) string {
	dotMap := parseDotEnvFile(dotEnvPath)
	if len(dotMap) == 0 {
		return baseGetenv
	}
	return func(key string) string {
		if v := baseGetenv(key); v != "" {
			return v
		}
		return dotMap[key]
	}
}

func parseDotEnvFile(path string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	vals := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			vals[k] = v
		}
	}
	return vals
}

// reorderFlagsFirst allows positional arguments such as `tailbox up mybox -region iad -json`
// and `tailbox down mybox1 mybox2 -json` to work naturally with Go's standard library flag.FlagSet.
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
