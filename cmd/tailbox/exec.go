package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ultran1te/tailbox/internal/fly"
	"github.com/ultran1te/tailbox/internal/orchestrator"
	"github.com/ultran1te/tailbox/internal/ui"
)

var posixUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("command exited with status %d", e.code)
}

type execJSONOutput struct {
	Sandbox     string   `json:"sandbox"`
	TailscaleIP string   `json:"tailscale_ip"`
	Command     []string `json:"command"`
	ExitCode    int      `json:"exit_code"`
	Stdout      string   `json:"stdout"`
	Stderr      string   `json:"stderr"`
	DurationMS  int64    `json:"duration_ms"`
}

// sshCommandBuilder allows unit tests to intercept outbound ssh process execution.
type sshCommandBuilder func(ctx context.Context, sshArgs []string) *exec.Cmd

func defaultSSHCommandBuilder(ctx context.Context, sshArgs []string) *exec.Cmd {
	return exec.CommandContext(ctx, "ssh", sshArgs...)
}

func runExec(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	buildSSH sshCommandBuilder,
) error {
	if buildSSH == nil {
		buildSSH = defaultSSHCommandBuilder
	}

	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultImg := firstNonEmpty(getenv("TAILBOX_IMAGE"), defaultSandboxImage)

	var (
		user       string
		forceTTY   bool
		disableTTY bool
		ephemeral  bool
		region     string
		cpus       int
		memoryMB   int
		ttl        time.Duration
		image      string
		timeout    time.Duration
		asJSON     bool
	)

	fs.StringVar(&user, "user", "root", "Remote SSH user")
	fs.StringVar(&user, "u", "root", "Remote SSH user (shorthand)")
	fs.BoolVar(&forceTTY, "t", false, "Force pseudo-terminal allocation")
	fs.BoolVar(&disableTTY, "T", false, "Disable pseudo-terminal allocation")
	fs.BoolVar(&ephemeral, "rm", false, "Provision a temporary sandbox, run command, and destroy it on exit")
	fs.StringVar(&region, "region", fly.DefaultRegion, "Fly.io region when using -rm")
	fs.IntVar(&cpus, "cpus", fly.DefaultCPUs, "Shared vCPU count when using -rm")
	fs.IntVar(&memoryMB, "memory", fly.DefaultMemoryMB, "Memory in MiB when using -rm")
	fs.DurationVar(&ttl, "ttl", orchestrator.DefaultTTL, "Max sandbox TTL when using -rm")
	fs.StringVar(&image, "image", defaultImg, "Sandbox image when using -rm")
	fs.DurationVar(&timeout, "timeout", defaultUpTimeout, "Tailscale readiness timeout when using -rm")
	fs.BoolVar(&asJSON, "json", false, "Capture output and emit structured JSON")
	fs.Usage = func() {
		theme := ui.Detect(stderr, getenv)
		fmt.Fprintln(stderr, theme.RenderHeader("exec", "run commands over Tailscale SSH"))
		fmt.Fprintln(stderr, "\nUsage:")
		fmt.Fprintln(stderr, "  tailbox exec [-u root] [-t] [-json] <name> [--] <command> [args...]")
		fmt.Fprintln(stderr, "  tailbox exec -rm [-region iad] [-cpus 1] [-memory 256] [-json] -- <command> [args...]")
		fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	targetName, remoteCmd, err := parseExecArgs(fs, args, &ephemeral)
	if err != nil {
		return err
	}

	user = strings.TrimSpace(user)
	if !posixUserRe.MatchString(user) {
		return fmt.Errorf("invalid ssh user %q: must match ^[a-z_][a-z0-9_-]{0,31}$", user)
	}
	if forceTTY && disableTTY {
		return errors.New("cannot specify both -t and -T")
	}
	if forceTTY && asJSON {
		return errors.New("cannot combine -t interactive TTY with -json capture")
	}
	if len(remoteCmd) == 0 {
		return errors.New("remote command is required (usage: tailbox exec <name> -- <command> [args...])")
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
	var sb *orchestrator.Sandbox

	if ephemeral {
		if targetName != "" {
			if err := orchestrator.ValidateSandboxName(targetName); err != nil {
				return err
			}
		}
		var tracker *ui.StepTracker
		var stepFn func(orchestrator.UpStepEvent)
		if !asJSON {
			fmt.Fprintln(stderr, errTheme.RenderHeader("exec", "ephemeral (-rm)"))
			tracker = ui.NewStepTracker(stderr, errTheme)
			stepFn = func(ev orchestrator.UpStepEvent) {
				if ev.Done {
					tracker.CompleteStep(ev.Step, ev.Total, ev.Message)
				} else {
					tracker.StartStep(ev.Step, ev.Total, ev.Message)
				}
			}
		}

		created, upErr := orch.Up(ctx, orchestrator.UpOptions{
			Name:        targetName,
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
			if upErr != nil {
				tracker.FailStep(upErr.Error())
			}
			tracker.Close()
		}
		if upErr != nil {
			return upErr
		}
		sb = created

		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if _, downErr := orch.Down(cleanupCtx, sb.Name); downErr != nil && !asJSON {
				fmt.Fprintf(stderr, "  %s cleanup warning for %s: %v\n", errTheme.CrossGlyph(), sb.Name, downErr)
			} else if !asJSON {
				fmt.Fprintf(stderr, "  %s Cleaned up ephemeral sandbox %s\n", errTheme.CheckGlyph(), errTheme.Cyan(sb.Name))
			}
		}()
	} else {
		if err := orchestrator.ValidateSandboxName(targetName); err != nil {
			return err
		}
		resolved, resErr := orch.Resolve(ctx, targetName)
		if resErr != nil {
			return resErr
		}
		sb = resolved
	}

	sshArgs := buildSSHArgs(user, sb.TailscaleIP, remoteCmd, forceTTY, disableTTY, asJSON, stdin, stdout)
	start := time.Now()

	if asJSON {
		outStr, errStr, exitCode, runErr := runSSHWithRetryCapture(ctx, buildSSH, sshArgs)
		if runErr != nil {
			return runErr
		}
		payload := execJSONOutput{
			Sandbox:     sb.Name,
			TailscaleIP: sb.TailscaleIP,
			Command:     remoteCmd,
			ExitCode:    exitCode,
			Stdout:      outStr,
			Stderr:      errStr,
			DurationMS:  time.Since(start).Milliseconds(),
		}
		if encErr := writeJSON(stdout, payload); encErr != nil {
			return encErr
		}
		if exitCode != 0 {
			return exitCodeError{code: exitCode}
		}
		return nil
	}

	exitCode, runErr := runSSHWithRetryStream(ctx, buildSSH, sshArgs, stdin, stdout, stderr)
	if runErr != nil {
		return runErr
	}
	if exitCode != 0 {
		return exitCodeError{code: exitCode}
	}
	return nil
}

func parseExecArgs(fs *flag.FlagSet, args []string, ephemeral *bool) (string, []string, error) {
	if dashIdx := slices.Index(args, "--"); dashIdx >= 0 {
		left := args[:dashIdx]
		right := args[dashIdx+1:]
		if err := fs.Parse(reorderFlagsFirst(fs, left)); err != nil {
			return "", nil, err
		}
		pos := fs.Args()
		if *ephemeral {
			if len(pos) > 1 {
				return "", nil, fmt.Errorf("unexpected arguments before '--': %s", strings.Join(pos, " "))
			}
			name := ""
			if len(pos) == 1 {
				name = strings.TrimSpace(pos[0])
			}
			return name, right, nil
		}
		if len(pos) != 1 {
			return "", nil, errors.New("sandbox name is required before '--' (or pass -rm for an ephemeral sandbox)")
		}
		return strings.TrimSpace(pos[0]), right, nil
	}

	// No explicit '--': parse tailbox flags up to the first positional argument,
	// preserving all flags belonging to the remote command verbatim.
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	rest := fs.Args()
	if *ephemeral {
		return "", rest, nil
	}
	if len(rest) == 0 {
		return "", nil, errors.New("sandbox name and command are required (usage: tailbox exec <name> -- <command> [args...])")
	}
	return strings.TrimSpace(rest[0]), rest[1:], nil
}

func buildSSHArgs(
	user, hostIP string,
	remoteCmd []string,
	forceTTY, disableTTY, asJSON bool,
	stdin io.Reader,
	stdout io.Writer,
) []string {
	sshArgs := []string{
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		"-o", "ConnectTimeout=10",
	}

	useTTY := false
	switch {
	case forceTTY:
		useTTY = true
	case disableTTY || asJSON:
		useTTY = false
	default:
		if rFile, ok := stdin.(io.Writer); ok && ui.IsTTY(rFile) && ui.IsTTY(stdout) {
			useTTY = false // Default non-TTY unless -t, matching docker exec behavior
		}
	}

	if useTTY {
		sshArgs = append(sshArgs, "-t")
	} else {
		sshArgs = append(sshArgs, "-T", "-o", "BatchMode=yes")
	}

	sshArgs = append(sshArgs, "--", user+"@"+hostIP, shellQuoteJoin(remoteCmd))
	return sshArgs
}

func runSSHWithRetryStream(
	ctx context.Context,
	buildSSH sshCommandBuilder,
	sshArgs []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) (int, error) {
	const maxAttempts = 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptStart := time.Now()
		var errBuf bytes.Buffer
		cmd := buildSSH(ctx, sshArgs)
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = io.MultiWriter(stderr, &errBuf)

		err := cmd.Run()
		if err == nil {
			return 0, nil
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return 1, fmt.Errorf("executing ssh: %w", err)
		}

		code := exitErr.ExitCode()
		if code == 255 &&
			attempt < maxAttempts &&
			ctx.Err() == nil &&
			time.Since(attemptStart) < 3*time.Second &&
			isTransientSSHError(errBuf.String()) {
			select {
			case <-ctx.Done():
				return 255, ctx.Err()
			case <-time.After(400 * time.Millisecond):
				continue
			}
		}
		return code, nil
	}
	return 255, nil
}

func runSSHWithRetryCapture(
	ctx context.Context,
	buildSSH sshCommandBuilder,
	sshArgs []string,
) (string, string, int, error) {
	const maxAttempts = 5
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var outBuf, errBuf bytes.Buffer
		cmd := buildSSH(ctx, sshArgs)
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf

		err := cmd.Run()
		if err == nil {
			return outBuf.String(), errBuf.String(), 0, nil
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return "", "", 1, fmt.Errorf("executing ssh: %w", err)
		}

		code := exitErr.ExitCode()
		if code == 255 && attempt < maxAttempts && ctx.Err() == nil && outBuf.Len() == 0 {
			select {
			case <-ctx.Done():
				return "", "", 255, ctx.Err()
			case <-time.After(400 * time.Millisecond):
				continue
			}
		}
		return outBuf.String(), errBuf.String(), code, nil
	}
	return "", "", 255, nil
}

func isTransientSSHError(stderrText string) bool {
	lower := strings.ToLower(stderrText)
	if lower == "" {
		return true
	}
	for _, marker := range []string{"connection reset", "connection refused", "timed out", "broken pipe", "exchange_identification"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// shellQuoteJoin safely quotes argv tokens into a POSIX sh command string for OpenSSH.
func shellQuoteJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@' || c == '=' || c == '+') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
