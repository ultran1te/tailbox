package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/ultran1te/tailbox/internal/orchestrator"
	"github.com/ultran1te/tailbox/internal/ui"
)

// sandboxSelector allows tests to drive interactive picker selection deterministically.
type sandboxSelector func(stdin io.Reader, out io.Writer, theme ui.Theme, items []ui.PickerItem) (int, error)

func defaultSandboxSelector(stdin io.Reader, out io.Writer, theme ui.Theme, items []ui.PickerItem) (int, error) {
	return theme.SelectSandbox(stdin, out, items)
}

func runSSH(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	buildSSH sshCommandBuilder,
	selectFn sandboxSelector,
) error {
	if buildSSH == nil {
		buildSSH = defaultSSHCommandBuilder
	}
	if selectFn == nil {
		selectFn = defaultSandboxSelector
	}

	fs := flag.NewFlagSet("ssh", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var user string
	fs.StringVar(&user, "user", "root", "Remote SSH user")
	fs.StringVar(&user, "u", "root", "Remote SSH user (shorthand)")
	fs.Usage = func() {
		t := ui.Detect(stderr, getenv)
		fmt.Fprintln(stderr, t.RenderHeader("ssh", "interactive Tailscale SSH session (with arrow-key selector)"))
		fmt.Fprintln(stderr, "\nUsage:")
		fmt.Fprintln(stderr, "  tailbox ssh [-u root]          Open interactive arrow-key sandbox selector")
		fmt.Fprintln(stderr, "  tailbox ssh [-u root] <name>   Connect directly to a named sandbox")
		fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}

	if err := fs.Parse(reorderFlagsFirst(fs, args)); err != nil {
		return err
	}

	pos := fs.Args()
	if len(pos) > 1 {
		return fmt.Errorf("unexpected arguments: %s (usage: tailbox ssh [-u root] [name])", strings.Join(pos[1:], " "))
	}

	user = strings.TrimSpace(user)
	if !posixUserRe.MatchString(user) {
		return fmt.Errorf("invalid ssh user %q: must match ^[a-z_][a-z0-9_-]{0,31}$", user)
	}

	targetName := ""
	if len(pos) == 1 {
		targetName = strings.TrimSpace(pos[0])
		if err := orchestrator.ValidateSandboxName(targetName); err != nil {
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
	var sb *orchestrator.Sandbox

	if targetName != "" {
		resolved, resErr := orch.Resolve(ctx, targetName)
		if resErr != nil {
			return resErr
		}
		sb = resolved
	} else {
		sandboxes, listErr := orch.List(ctx)
		if listErr != nil {
			return listErr
		}
		if len(sandboxes) == 0 {
			fmt.Fprintln(stderr, errTheme.RenderHeader("ssh", cfg.flyAppName))
			fmt.Fprintln(stderr, "")
			glyph := "◌"
			if !errTheme.Unicode {
				glyph = "o"
			}
			fmt.Fprintf(stderr, "  %s %s\n", errTheme.Muted(glyph), errTheme.Muted("No active sandboxes — run 'tailbox up' to launch one."))
			return nil
		}

		ready := make([]orchestrator.Sandbox, 0, len(sandboxes))
		items := make([]ui.PickerItem, 0, len(sandboxes))
		for _, candidate := range sandboxes {
			if candidate.TailscaleIP == "" {
				continue
			}
			ready = append(ready, candidate)
			items = append(items, ui.PickerItem{
				Name:        candidate.Name,
				State:       candidate.State,
				Region:      candidate.Region,
				TailscaleIP: candidate.TailscaleIP,
				MachineID:   candidate.MachineID,
			})
		}

		if len(ready) == 0 {
			return fmt.Errorf("%d sandbox(es) found, but none have joined the tailnet yet (check 'tailbox ls')", len(sandboxes))
		}

		fmt.Fprintln(stderr, errTheme.RenderHeader("ssh", cfg.flyAppName))
		fmt.Fprintln(stderr, "")

		idx, pickErr := selectFn(stdin, stderr, errTheme, items)
		if pickErr != nil {
			if errors.Is(pickErr, ui.ErrPickerCanceled) {
				glyph := "◌"
				if !errTheme.Unicode {
					glyph = "o"
				}
				fmt.Fprintf(stderr, "  %s %s\n", errTheme.Muted(glyph), errTheme.Muted("Canceled."))
				return nil
			}
			return pickErr
		}
		if idx < 0 || idx >= len(ready) {
			return errors.New("invalid sandbox selection")
		}
		chosen := ready[idx]
		sb = &chosen
	}

	return connectInteractiveSSH(ctx, user, sb, errTheme, stdin, stdout, stderr, buildSSH)
}

func connectInteractiveSSH(
	ctx context.Context,
	user string,
	sb *orchestrator.Sandbox,
	errTheme ui.Theme,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	buildSSH sshCommandBuilder,
) error {
	if buildSSH == nil {
		buildSSH = defaultSSHCommandBuilder
	}

	fmt.Fprintf(
		stderr,
		"  %s Connecting to %s %s\n",
		errTheme.CheckGlyph(),
		errTheme.BoldCyan(sb.Name),
		errTheme.Muted(fmt.Sprintf("(%s@%s)", user, sb.TailscaleIP)),
	)

	sshArgs := []string{
		"-t",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		"-o", "ConnectTimeout=10",
		"--",
		user + "@" + sb.TailscaleIP,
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
