package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ultran1te/tailbox/internal/ui"
)

var flyRegions = []string{
	"ams", "arn", "atl", "bom", "cdg", "dfw", "ewr", "fra",
	"gru", "hkg", "iad", "jnb", "lax", "lhr", "mad", "nrt",
	"ord", "scl", "sea", "sin", "sjc", "syd", "yyz",
}

const bashCompletionScript = `# tailbox bash completion
_tailbox_completions() {
    local cur="${COMP_WORDS[COMP_CWORD]}"
    local bin="${COMP_WORDS[0]}"
    local prev_count=$((COMP_CWORD - 1))
    local -a prev_words=()
    if (( prev_count > 0 )); then
        prev_words=("${COMP_WORDS[@]:1:$prev_count}")
    fi

    local IFS=$'\n'
    local raw
    raw=$("$bin" __complete "${prev_words[@]}" -- "$cur" 2>/dev/null)
    if [[ -n "$raw" ]]; then
        COMPREPLY=($(compgen -W "$raw" -- "$cur"))
    else
        COMPREPLY=()
    fi
}
complete -F _tailbox_completions tailbox ./tailbox
`

const zshCompletionScript = `#compdef tailbox
_tailbox() {
    local bin="${words[1]}"
    local cur="${words[CURRENT]}"
    local prev_len=$((CURRENT - 2))
    local -a prev_words=()
    if (( prev_len > 0 )); then
        prev_words=("${words[@]:2:$prev_len}")
    fi

    local -a candidates
    candidates=("${(@f)$("$bin" __complete "${prev_words[@]}" -- "$cur" 2>/dev/null)}")
    candidates=(${candidates:#})
    if (( ${#candidates[@]} > 0 )); then
        compadd -a candidates
    fi
}
compdef _tailbox tailbox ./tailbox
`

const fishCompletionScript = `# tailbox fish completion
function __tailbox_complete
    set -l tokens (commandline -opc)
    set -l cur (commandline -ct)
    set -l bin $tokens[1]
    set -e tokens[1]
    $bin __complete $tokens -- $cur 2>/dev/null
end
complete -c tailbox -f -a "(__tailbox_complete)"
`

func runCompletion(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printCompletionHelp(stderr, getenv)
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("unexpected arguments: %s (usage: tailbox completion <bash|zsh|fish>)", strings.Join(args[1:], " "))
	}

	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "bash":
		_, err := io.WriteString(stdout, bashCompletionScript)
		return err
	case "zsh":
		_, err := io.WriteString(stdout, zshCompletionScript)
		return err
	case "fish":
		_, err := io.WriteString(stdout, fishCompletionScript)
		return err
	default:
		return fmt.Errorf("unsupported shell %q: choose bash, zsh, or fish", args[0])
	}
}

func printCompletionHelp(w io.Writer, getenv func(string) string) {
	t := ui.Detect(w, getenv)
	fmt.Fprintln(w, t.RenderHeader("completion", "shell tab-completion (commands, flags & live sandbox names)"))
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.BoldCyan("Bash")+"  "+t.Muted("(current shell or ~/.bashrc):"))
	fmt.Fprintln(w, "    "+t.Bright(`eval "$(./tailbox completion bash)"`))
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.BoldCyan("Zsh")+"   "+t.Muted("(current shell or ~/.zshrc):"))
	fmt.Fprintln(w, "    "+t.Bright(`eval "$(./tailbox completion zsh)"`))
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  "+t.BoldCyan("Fish")+"  "+t.Muted("(~/.config/fish/completions/tailbox.fish):"))
	fmt.Fprintln(w, "    "+t.Bright(`tailbox completion fish | source`))
}

// runHiddenComplete implements `tailbox __complete [prevWords...] -- <cur>` for dynamic tab completion.
func runHiddenComplete(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) int {
	prevWords := args
	cur := ""
	if sep := slices.Index(args, "--"); sep >= 0 {
		prevWords = args[:sep]
		if sep+1 < len(args) {
			cur = args[sep+1]
		}
	}

	candidates := computeCompletions(ctx, prevWords, cur, getenv)
	for _, c := range candidates {
		if strings.HasPrefix(c, cur) {
			fmt.Fprintln(stdout, c)
		}
	}
	return 0
}

func computeCompletions(ctx context.Context, prevWords []string, cur string, getenv func(string) string) []string {
	topCommands := []string{"up", "ls", "ssh", "exec", "down", "completion", "help"}
	if len(prevWords) == 0 {
		return topCommands
	}

	sub := prevWords[0]
	rest := prevWords[1:]
	lastPrev := ""
	if len(rest) > 0 {
		lastPrev = rest[len(rest)-1]
	}

	switch sub {
	case "completion":
		if len(rest) == 0 {
			return []string{"bash", "zsh", "fish"}
		}
		return nil

	case "ls":
		return []string{"-json"}

	case "up":
		if lastPrev == "-region" {
			return flyRegions
		}
		if lastPrev == "-cpus" {
			return []string{"1", "2", "4", "8"}
		}
		if lastPrev == "-memory" {
			return []string{"256", "512", "1024", "2048", "4096"}
		}
		if lastPrev == "-ttl" {
			return []string{"15m", "30m", "1h", "2h", "4h"}
		}
		if lastPrev == "-u" || lastPrev == "-user" {
			return []string{"root"}
		}
		return []string{"-ssh", "-u", "-user", "-name", "-region", "-cpus", "-memory", "-ttl", "-image", "-timeout", "-json"}

	case "down":
		if strings.HasPrefix(cur, "-") {
			return []string{"-all", "-json"}
		}
		already := make(map[string]bool, len(rest))
		for _, w := range rest {
			if !strings.HasPrefix(w, "-") {
				already[w] = true
			}
		}
		names := fetchLiveSandboxNames(ctx, getenv, false)
		out := make([]string, 0, len(names))
		for _, n := range names {
			if !already[n] {
				out = append(out, n)
			}
		}
		if len(out) == 0 && cur == "" && len(rest) == 0 {
			return []string{"-all", "-json"}
		}
		return out

	case "ssh":
		if lastPrev == "-u" || lastPrev == "-user" {
			return []string{"root"}
		}
		if strings.HasPrefix(cur, "-") {
			return []string{"-u", "-user"}
		}
		if !hasSSHPositionalTarget(rest) {
			return fetchLiveSandboxNames(ctx, getenv, true)
		}
		return nil

	case "exec":
		if slices.Contains(rest, "--") {
			return nil
		}
		if lastPrev == "-region" {
			return flyRegions
		}
		if lastPrev == "-u" || lastPrev == "-user" {
			return []string{"root"}
		}
		if strings.HasPrefix(cur, "-") {
			return []string{"-u", "-user", "-t", "-T", "-rm", "-region", "-cpus", "-memory", "-ttl", "-image", "-timeout", "-json"}
		}
		// Only complete sandbox name before the first positional argument is selected.
		if !hasExecPositionalTarget(rest) {
			return fetchLiveSandboxNames(ctx, getenv, true)
		}
		return nil

	default:
		return nil
	}
}

func hasSSHPositionalTarget(words []string) bool {
	for i := 0; i < len(words); i++ {
		w := words[i]
		if strings.HasPrefix(w, "-") {
			if !strings.Contains(w, "=") && (w == "-u" || w == "-user") {
				i++
			}
			continue
		}
		return true
	}
	return false
}

func hasExecPositionalTarget(words []string) bool {
	takesValue := map[string]bool{
		"-u": true, "-user": true, "-region": true, "-cpus": true,
		"-memory": true, "-ttl": true, "-image": true, "-timeout": true,
	}
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "-rm" {
			return true
		}
		if strings.HasPrefix(w, "-") {
			if !strings.Contains(w, "=") && takesValue[w] {
				i++
			}
			continue
		}
		return true
	}
	return false
}

func fetchLiveSandboxNames(parentCtx context.Context, getenv func(string) string, readyOnly bool) []string {
	cfg, err := loadEnvConfig(getenv)
	if err != nil {
		return nil
	}
	orch, err := buildOrchestrator(getenv, cfg)
	if err != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(parentCtx, 2500*time.Millisecond)
	defer cancel()

	sandboxes, err := orch.List(ctx)
	if err != nil {
		return nil
	}

	names := make([]string, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if readyOnly && sb.TailscaleIP == "" {
			continue
		}
		names = append(names, sb.Name)
	}
	return names
}
