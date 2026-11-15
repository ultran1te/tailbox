package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ANSI TrueColor palette crafted for tailbox (mesh indigo -> electric cyan -> mint).
const (
	ansiReset     = "\033[0m"
	ansiBold      = "\033[1m"
	ansiClearLine = "\r\033[K"

	colorIndigo = "\033[38;2;129;140;248m" // #818CF8
	colorViolet = "\033[38;2;167;139;250m" // #A78BFA
	colorCyan   = "\033[38;2;56;189;248m"  // #38BDF8
	colorTeal   = "\033[38;2;45;212;191m"  // #2DD4BF
	colorMint   = "\033[38;2;52;211;153m"  // #34D399
	colorAmber  = "\033[38;2;251;191;36m"  // #FBBF24
	colorCoral  = "\033[38;2;248;113;113m" // #F87171
	colorSlate  = "\033[38;2;100;116;139m" // #64748B
	colorMuted  = "\033[38;2;148;163;184m" // #94A3B8
	colorBright = "\033[1;38;2;248;250;252m"
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Theme controls terminal styling, Unicode glyphs, and interactive animations.
type Theme struct {
	Color       bool
	Unicode     bool
	Interactive bool
}

// Detect inspects the output writer and process environment (NO_COLOR, TERM)
// to select an appropriate Theme automatically.
func Detect(w io.Writer, getenv func(string) string) Theme {
	term := ""
	noColor := ""
	if getenv != nil {
		term = strings.TrimSpace(getenv("TERM"))
		noColor = getenv("NO_COLOR")
	}

	tty := IsTTY(w)
	isDumb := strings.EqualFold(term, "dumb")
	colorOK := tty && !isDumb && noColor == ""
	unicodeOK := !isDumb

	return Theme{
		Color:       colorOK,
		Unicode:     unicodeOK,
		Interactive: tty && !isDumb,
	}
}

// IsTTY reports whether w is backed by a character device terminal.
func IsTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func (t Theme) wrap(code, s string) string {
	if !t.Color || s == "" {
		return s
	}
	return code + s + ansiReset
}

// Cyan styles text in tailbox's primary electric cyan.
func (t Theme) Cyan(s string) string { return t.wrap(colorCyan, s) }

// BoldCyan styles text in bold electric cyan.
func (t Theme) BoldCyan(s string) string { return t.wrap(ansiBold+colorCyan, s) }

// Indigo styles text in mesh indigo.
func (t Theme) Indigo(s string) string { return t.wrap(colorIndigo, s) }

// Violet styles text in soft violet.
func (t Theme) Violet(s string) string { return t.wrap(colorViolet, s) }

// Teal styles text in bright teal.
func (t Theme) Teal(s string) string { return t.wrap(colorTeal, s) }

// Mint styles text in success mint green.
func (t Theme) Mint(s string) string { return t.wrap(colorMint, s) }

// Amber styles text in warning/pending amber.
func (t Theme) Amber(s string) string { return t.wrap(colorAmber, s) }

// Coral styles text in error coral red.
func (t Theme) Coral(s string) string { return t.wrap(colorCoral, s) }

// Slate styles text in dim border slate.
func (t Theme) Slate(s string) string { return t.wrap(colorSlate, s) }

// Muted styles text in muted metadata gray-blue.
func (t Theme) Muted(s string) string { return t.wrap(colorMuted, s) }

// Bright styles text in bold bright white.
func (t Theme) Bright(s string) string { return t.wrap(colorBright, s) }

// Hyperlink wraps visible text in an OSC 8 terminal hyperlink (\033]8;;url\033\\text\033]8;;\033\\)
// when interactive color output is enabled, falling back to plain text otherwise.
func (t Theme) Hyperlink(rawURL, label string) string {
	if !t.Color || !t.Interactive || rawURL == "" || label == "" {
		return label
	}
	for i := 0; i < len(rawURL); i++ {
		if rawURL[i] < 0x20 || rawURL[i] == 0x7f {
			return label
		}
	}
	return "\033]8;;" + rawURL + "\033\\" + label + "\033]8;;\033\\"
}

// CheckGlyph returns a styled checkmark icon.
func (t Theme) CheckGlyph() string {
	if t.Unicode {
		return t.Mint("✔")
	}
	return t.Mint("[ok]")
}

// CrossGlyph returns a styled failure icon.
func (t Theme) CrossGlyph() string {
	if t.Unicode {
		return t.Coral("✖")
	}
	return t.Coral("[err]")
}

// InfoGlyph returns a styled info/arrow icon.
func (t Theme) InfoGlyph() string {
	if t.Unicode {
		return t.Cyan("◆")
	}
	return t.Cyan("*")
}

// RenderBanner returns the multi-line tailbox terminal logo and tagline.
func (t Theme) RenderBanner() string {
	if !t.Unicode {
		return strings.Join([]string{
			"  +---+    TAILBOX",
			" +--+--+   zero-port firecracker sandboxes . tailscale ssh",
			"  +---+",
		}, "\n")
	}

	wordRow1 := "▀█▀ ▄▀█ █ █░░ █▄▄ █▀█ ▀▄▀"
	wordRow2 := " █  █▀█ █ █▄▄ █▄█ █▄█ █░█"

	emblem1 := t.Indigo("  ⬡───⬡   ")
	emblem2 := t.Indigo(" ⬡──") + t.Teal("◈") + t.Cyan("──⬡  ")
	emblem3 := t.Cyan("  ⬡───⬡   ")

	line1 := emblem1 + t.gradientLine(wordRow1)
	line2 := emblem2 + t.gradientLine(wordRow2)
	line3 := emblem3 + t.Muted("zero-port firecracker sandboxes · tailscale ssh")

	return strings.Join([]string{line1, line2, line3}, "\n")
}

// RenderHeader returns a compact single-line branded header for subcommands.
func (t Theme) RenderHeader(subcommand, detail string) string {
	icon := "+"
	dot := "·"
	if t.Unicode {
		icon = "⬡"
		dot = "·"
	}
	head := "  " + t.Teal(icon) + " " + t.BoldCyan("tailbox") + " " + t.Slate(dot) + " " + t.Violet(subcommand)
	if strings.TrimSpace(detail) != "" {
		head += " " + t.Muted(detail)
	}
	return head
}

func (t Theme) gradientLine(s string) string {
	if !t.Color {
		return s
	}
	runes := []rune(s)
	n := len(runes)
	if n == 0 {
		return ""
	}
	// Smooth RGB interpolation: Indigo (#818CF8) -> Cyan (#38BDF8) -> Teal (#2DD4BF)
	const (
		r0, g0, b0 = 129, 140, 248
		r1, g1, b1 = 56, 189, 248
		r2, g2, b2 = 45, 212, 191
	)
	var sb strings.Builder
	sb.WriteString(ansiBold)
	for i, ch := range runes {
		if ch == ' ' {
			sb.WriteRune(' ')
			continue
		}
		var r, g, b int
		denom := max(n-1, 1)
		pos := float64(i) / float64(denom)
		if pos < 0.5 {
			u := pos * 2.0
			r = int(float64(r0) + u*float64(r1-r0))
			g = int(float64(g0) + u*float64(g1-g0))
			b = int(float64(b0) + u*float64(b1-b0))
		} else {
			u := (pos - 0.5) * 2.0
			r = int(float64(r1) + u*float64(r2-r1))
			g = int(float64(g1) + u*float64(g2-g1))
			b = int(float64(b1) + u*float64(b2-b1))
		}
		fmt.Fprintf(&sb, "\033[38;2;%d;%d;%dm%c", r, g, b, ch)
	}
	sb.WriteString(ansiReset)
	return sb.String()
}

// RenderBar renders a sleek determinate progress bar of width cells for completed/total.
func (t Theme) RenderBar(completed, total, width int) string {
	if width <= 0 {
		width = 16
	}
	if total <= 0 {
		total = 1
	}
	if completed < 0 {
		completed = 0
	}
	if completed > total {
		completed = total
	}

	filled := (completed * width) / total
	empty := width - filled

	fillChar := "#"
	emptyChar := "-"
	if t.Unicode {
		fillChar = "━"
		emptyChar = "─"
	}

	filledPart := t.Mint(strings.Repeat(fillChar, filled))
	emptyPart := t.Slate(strings.Repeat(emptyChar, empty))
	pct := (completed * 100) / total
	return fmt.Sprintf("%s%s %s", filledPart, emptyPart, t.Muted(fmt.Sprintf("%3d%%", pct)))
}

// StatusBadge returns a color-coded status indicator with aligned visible text.
func (t Theme) StatusBadge(state string) (styled string, plainWidth int) {
	s := strings.ToLower(strings.TrimSpace(state))
	if s == "" {
		s = "unknown"
	}

	if !t.Unicode {
		plain := "[" + s + "]"
		switch s {
		case "started", "ready":
			return t.Mint(plain), len(plain)
		case "pending", "starting", "created":
			return t.Amber(plain), len(plain)
		default:
			return t.Coral(plain), len(plain)
		}
	}

	switch s {
	case "started", "ready":
		plain := "● " + s
		return t.Mint(plain), utf8.RuneCountInString(plain)
	case "pending", "starting", "created":
		plain := "◐ " + s
		return t.Amber(plain), utf8.RuneCountInString(plain)
	case "orphan", "orphaned":
		plain := "◌ " + s
		return t.Amber(plain), utf8.RuneCountInString(plain)
	default:
		plain := "○ " + s
		return t.Muted(plain), utf8.RuneCountInString(plain)
	}
}

// CardField represents a key-value row in a summary box card.
type CardField struct {
	Label     string
	Value     string
	Highlight string // "name", "status", "cmd", "ip", or ""
	LinkURL   string // Optional OSC 8 hyperlink URL (preserves visible alignment)
}

// RenderCard draws a rounded Unicode (or ASCII) summary box with aligned key-value rows.
func (t Theme) RenderCard(title string, fields []CardField) string {
	maxLabel := 0
	maxVal := 0
	for _, f := range fields {
		lw := utf8.RuneCountInString(f.Label)
		if lw > maxLabel {
			maxLabel = lw
		}
		vw := utf8.RuneCountInString(f.Value)
		if f.Highlight == "status" {
			_, vw = t.StatusBadge(f.Value)
		}
		if vw > maxVal {
			maxVal = vw
		}
	}

	innerWidth := maxLabel + 3 + maxVal + 4
	titleRunes := utf8.RuneCountInString(title)
	if titleRunes+6 > innerWidth {
		innerWidth = titleRunes + 6
	}

	tl, tr, bl, br, h, v := "+", "+", "+", "+", "-", "|"
	if t.Unicode {
		tl, tr, bl, br, h, v = "╭", "╮", "╰", "╯", "─", "│"
	}

	var out strings.Builder
	topFill := innerWidth - titleRunes - 3
	if topFill < 1 {
		topFill = 1
	}
	topLine := t.Slate(tl+h+" ") + t.BoldCyan(title) + t.Slate(" "+strings.Repeat(h, topFill)+tr)
	out.WriteString(topLine)
	out.WriteByte('\n')

	for _, f := range fields {
		labelPad := maxLabel - utf8.RuneCountInString(f.Label)
		var renderedVal string
		var valWidth int

		switch f.Highlight {
		case "status":
			renderedVal, valWidth = t.StatusBadge(f.Value)
		case "name":
			renderedVal = t.BoldCyan(f.Value)
			valWidth = utf8.RuneCountInString(f.Value)
		case "ip":
			renderedVal = t.Teal(f.Value)
			valWidth = utf8.RuneCountInString(f.Value)
		case "cmd":
			renderedVal = t.Bright(f.Value)
			valWidth = utf8.RuneCountInString(f.Value)
		default:
			renderedVal = f.Value
			valWidth = utf8.RuneCountInString(f.Value)
		}
		if f.LinkURL != "" {
			renderedVal = t.Hyperlink(f.LinkURL, renderedVal)
		}

		rightPad := innerWidth - (2 + maxLabel + 3 + valWidth)
		if rightPad < 1 {
			rightPad = 1
		}

		row := t.Slate(v) + "  " +
			t.Muted(f.Label) + strings.Repeat(" ", labelPad) + "   " +
			renderedVal + strings.Repeat(" ", rightPad) +
			t.Slate(v)
		out.WriteString(row)
		out.WriteByte('\n')
	}

	bottomLine := t.Slate(bl + strings.Repeat(h, innerWidth) + br)
	out.WriteString(bottomLine)
	return out.String()
}

// TableRow represents a single row in the styled sandbox table.
type TableRow struct {
	Name        string
	State       string
	Region      string
	TailscaleIP string
	DNSName     string
	MachineID   string
}

// RenderSandboxTable renders an aligned table with color-coded status badges that never
// misaligns columns when ANSI escape codes are present.
func (t Theme) RenderSandboxTable(rows []TableRow) string {
	if len(rows) == 0 {
		glyph := "◌"
		if !t.Unicode {
			glyph = "o"
		}
		return fmt.Sprintf("  %s %s", t.Muted(glyph), t.Muted("No active sandboxes — run 'tailbox up' to launch one."))
	}

	headers := [6]string{"NAME", "STATE", "REGION", "TAILSCALE IP", "DNS NAME", "MACHINE ID"}
	widths := [6]int{}
	for i, h := range headers {
		widths[i] = len(h)
	}

	type preparedRow struct {
		plain  [6]string
		widths [6]int
		badge  string
	}

	prep := make([]preparedRow, len(rows))
	startedCount := 0
	for i, r := range rows {
		if strings.EqualFold(r.State, "started") || strings.EqualFold(r.State, "ready") {
			startedCount++
		}
		badgeStr, badgeW := t.StatusBadge(r.State)
		vals := [6]string{
			dash(r.Name),
			dash(r.State),
			dash(r.Region),
			dash(r.TailscaleIP),
			dash(r.DNSName),
			dash(r.MachineID),
		}
		ws := [6]int{
			utf8.RuneCountInString(vals[0]),
			badgeW,
			utf8.RuneCountInString(vals[2]),
			utf8.RuneCountInString(vals[3]),
			utf8.RuneCountInString(vals[4]),
			utf8.RuneCountInString(vals[5]),
		}
		for c := range 6 {
			if ws[c] > widths[c] {
				widths[c] = ws[c]
			}
		}
		prep[i] = preparedRow{plain: vals, widths: ws, badge: badgeStr}
	}

	var out strings.Builder
	// Header row
	out.WriteString("  ")
	for c, h := range headers {
		cell := t.Muted(h)
		if c < 5 {
			out.WriteString(cell)
			out.WriteString(strings.Repeat(" ", widths[c]-len(h)+3))
		} else {
			out.WriteString(cell)
		}
	}
	out.WriteByte('\n')

	// Divider line
	divChar := "-"
	if t.Unicode {
		divChar = "─"
	}
	totalW := 0
	for c := range 6 {
		totalW += widths[c]
		if c < 5 {
			totalW += 3
		}
	}
	out.WriteString("  " + t.Slate(strings.Repeat(divChar, totalW)) + "\n")

	// Data rows
	for _, p := range prep {
		out.WriteString("  ")
		styledCols := [6]string{
			t.BoldCyan(p.plain[0]),
			p.badge,
			p.plain[2],
			t.Teal(p.plain[3]),
			t.Muted(p.plain[4]),
			t.Muted(p.plain[5]),
		}
		for c := range 6 {
			out.WriteString(styledCols[c])
			if c < 5 {
				pad := widths[c] - p.widths[c] + 3
				out.WriteString(strings.Repeat(" ", pad))
			}
		}
		out.WriteByte('\n')
	}

	noun := "sandboxes"
	if len(rows) == 1 {
		noun = "sandbox"
	}
	footer := fmt.Sprintf("  %s", t.Muted(fmt.Sprintf("%d %s (%d ready)", len(rows), noun, startedCount)))
	out.WriteByte('\n')
	out.WriteString(footer)
	return out.String()
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// StepTracker renders an animated spinner + determinate progress bar + step checkmarks
// on interactive terminals, falling back cleanly to line-oriented output when non-interactive.
type StepTracker struct {
	w     io.Writer
	theme Theme

	mu        sync.Mutex
	active    bool
	step      int
	total     int
	message   string
	stepStart time.Time
	frameIdx  int
	closed    bool

	stopCh chan struct{}
	doneCh chan struct{}
}

// NewStepTracker starts a concurrency-safe step & progress bar renderer writing to w.
func NewStepTracker(w io.Writer, theme Theme) *StepTracker {
	st := &StepTracker{
		w:         w,
		theme:     theme,
		stepStart: time.Now(),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}

	if theme.Interactive {
		go st.loop()
	} else {
		close(st.doneCh)
	}
	return st
}

func (st *StepTracker) loop() {
	defer close(st.doneCh)
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-st.stopCh:
			return
		case <-ticker.C:
			st.mu.Lock()
			if st.active && !st.closed {
				st.frameIdx = (st.frameIdx + 1) % len(spinnerFrames)
				st.renderActiveLocked()
			}
			st.mu.Unlock()
		}
	}
}

func (st *StepTracker) renderActiveLocked() {
	if !st.theme.Interactive || st.w == nil {
		return
	}
	spin := st.theme.Cyan(spinnerFrames[st.frameIdx])
	completed := max(st.step-1, 0)
	bar := st.theme.RenderBar(completed, max(st.total, 1), 14)
	elapsed := st.theme.Slate(formatElapsed(time.Since(st.stepStart)))
	fmt.Fprintf(st.w, "%s  %s %s  %s %s", ansiClearLine, spin, bar, st.message, elapsed)
}

// StartStep updates the active in-progress step shown on the loading bar.
func (st *StepTracker) StartStep(step, total int, message string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.w == nil {
		return
	}
	st.active = true
	st.step = step
	st.total = total
	st.message = message
	st.stepStart = time.Now()
	if st.theme.Interactive {
		st.renderActiveLocked()
	}
}

// CompleteStep marks the current step complete with a checkmark and elapsed duration.
func (st *StepTracker) CompleteStep(step, total int, message string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.w == nil {
		return
	}
	dur := time.Since(st.stepStart)
	if st.theme.Interactive {
		fmt.Fprint(st.w, ansiClearLine)
	}
	st.active = false
	st.step = step
	st.total = total
	fmt.Fprintf(st.w, "  %s %s  %s\n", st.theme.CheckGlyph(), message, st.theme.Slate(formatElapsed(dur)))
}

// FailStep clears any active spinner bar and prints a failure line with a cross icon.
func (st *StepTracker) FailStep(message string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.w == nil {
		return
	}
	if st.theme.Interactive && st.active {
		fmt.Fprint(st.w, ansiClearLine)
	}
	st.active = false
	fmt.Fprintf(st.w, "  %s %s\n", st.theme.CrossGlyph(), st.theme.Coral(message))
}

// Close stops background rendering and clears any unfinished transient spinner line.
func (st *StepTracker) Close() {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		<-st.doneCh
		return
	}
	wasActive := st.active
	st.active = false
	st.closed = true
	close(st.stopCh)
	st.mu.Unlock()

	<-st.doneCh

	if st.theme.Interactive && wasActive && st.w != nil {
		st.mu.Lock()
		fmt.Fprint(st.w, ansiClearLine)
		st.mu.Unlock()
	}
}

func formatElapsed(d time.Duration) string {
	if d < 100*time.Millisecond {
		return fmt.Sprintf("%dms", max(int(d.Milliseconds()), 1))
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}
