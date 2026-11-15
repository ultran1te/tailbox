package ui

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\]8;;[^\x1b\x07]*(?:\x1b\\|\x07)`)

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

func TestBannerCardAndTableAlignment(t *testing.T) {
	t.Parallel()

	rich := Theme{Color: true, Unicode: true, Interactive: true}
	plain := Theme{Color: false, Unicode: false, Interactive: false}

	banner := rich.RenderBanner()
	if !strings.Contains(banner, "\033[38;2;") {
		t.Error("expected TrueColor ANSI escape codes in rich banner")
	}
	plainBanner := plain.RenderBanner()
	if strings.Contains(plainBanner, "\033[") {
		t.Error("expected zero ANSI escape codes in plain banner")
	}

	cardFields := []CardField{
		{Label: "Name", Value: "tbx-8ae137", Highlight: "name"},
		{Label: "Status", Value: "started", Highlight: "status"},
		{Label: "Tailscale IP", Value: "100.75.216.84", Highlight: "ip"},
		{Label: "SSH", Value: "ssh root@tbx-8ae137", Highlight: "cmd", LinkURL: "ssh://root@100.75.216.84"},
	}
	card := rich.RenderCard("Sandbox Ready", cardFields)
	if !strings.Contains(card, "\033]8;;ssh://root@100.75.216.84\033\\") {
		t.Errorf("expected OSC 8 hyperlink in rich interactive card:\n%q", card)
	}
	plainCard := plain.RenderCard("Sandbox Ready", cardFields)
	if strings.Contains(plainCard, "\033]8;;") {
		t.Errorf("expected zero OSC 8 hyperlinks in plain card:\n%q", plainCard)
	}
	if got := rich.Hyperlink("ssh://bad\x1burl", "ssh root@tbx"); strings.Contains(got, "\033]8;;") {
		t.Errorf("expected control characters in URL to suppress OSC 8 sequence, got %q", got)
	}

	lines := strings.Split(card, "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 card lines, got %d:\n%s", len(lines), card)
	}
	expectedWidth := utf8.RuneCountInString(stripANSI(lines[0]))
	for i, line := range lines {
		gotW := utf8.RuneCountInString(stripANSI(line))
		if gotW != expectedWidth {
			t.Errorf("card line %d visible width = %d, want %d (%q)", i, gotW, expectedWidth, stripANSI(line))
		}
	}

	tbl := rich.RenderSandboxTable([]TableRow{
		{
			Name:        "tbx-8ae137",
			State:       "started",
			Region:      "iad",
			TailscaleIP: "100.75.216.84",
			DNSName:     "tbx-8ae137.tailnet.ts.net",
			MachineID:   "85770e5a49d068",
		},
		{
			Name:        "tbx-pending",
			State:       "pending",
			Region:      "ord",
			TailscaleIP: "",
			DNSName:     "",
			MachineID:   "91234abcd00001",
		},
	})
	plainTbl := stripANSI(tbl)
	if !strings.Contains(plainTbl, "● started") || !strings.Contains(plainTbl, "◐ pending") {
		t.Errorf("expected status badges in rendered table:\n%s", plainTbl)
	}
	if !strings.Contains(plainTbl, "2 sandboxes (1 ready)") {
		t.Errorf("expected summary footer in rendered table:\n%s", plainTbl)
	}
}

func TestStepTrackerInteractiveAndNonInteractive(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	st := NewStepTracker(&buf, Theme{Color: true, Unicode: true, Interactive: true})
	st.StartStep(1, 4, "Checking sandboxes")
	time.Sleep(100 * time.Millisecond)
	st.CompleteStep(1, 4, "Checked sandboxes")
	st.StartStep(2, 4, "Minting auth key")
	st.FailStep("Mint failed")
	st.Close()
	st.Close() // Idempotent double-close check

	out := stripANSI(buf.String())
	if !strings.Contains(out, "✔ Checked sandboxes") {
		t.Errorf("missing checkmark completion in output: %q", out)
	}
	if !strings.Contains(out, "✖ Mint failed") {
		t.Errorf("missing failure cross in output: %q", out)
	}
}

func TestSelectWithCbreakNavigationAndCleanup(t *testing.T) {
	t.Parallel()

	items := []PickerItem{
		{Name: "tbx-alpha", State: "started", Region: "iad", TailscaleIP: "100.75.0.1", MachineID: "m-1"},
		{Name: "tbx-bravo", State: "started", Region: "ord", TailscaleIP: "100.75.0.2", MachineID: "m-2"},
		{Name: "tbx-charlie", State: "started", Region: "lax", TailscaleIP: "100.75.0.3", MachineID: "m-3"},
	}

	cases := []struct {
		name    string
		keys    string
		wantIdx int
		wantErr error
	}{
		{
			name:    "down arrow then enter selects second item",
			keys:    "\x1b[B\r",
			wantIdx: 1,
		},
		{
			name:    "up arrow wraps around to last item",
			keys:    "\x1b[A\n",
			wantIdx: 2,
		},
		{
			name:    "vim j/k navigation",
			keys:    "jjk\r",
			wantIdx: 1,
		},
		{
			name:    "numeric quick-pick selects immediately",
			keys:    "3",
			wantIdx: 2,
		},
		{
			name:    "modifier arrow does not trigger numeric quick-pick",
			keys:    "\x1b[1;2B\r",
			wantIdx: 1,
		},
		{
			name:    "bare escape cancels cleanly",
			keys:    "\x1b",
			wantIdx: -1,
			wantErr: ErrPickerCanceled,
		},
		{
			name:    "ctrl-c cancels cleanly",
			keys:    "\x03",
			wantIdx: -1,
			wantErr: ErrPickerCanceled,
		},
		{
			name:    "q cancels cleanly",
			keys:    "q",
			wantIdx: -1,
			wantErr: ErrPickerCanceled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			restoreCount := 0
			enterCbreak := func() (func(), error) {
				return func() {
					restoreCount++
				}, nil
			}

			theme := Theme{Color: true, Unicode: true, Interactive: true}
			gotIdx, err := theme.SelectWithCbreak(strings.NewReader(tc.keys), &out, items, enterCbreak)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if gotIdx != tc.wantIdx {
				t.Errorf("gotIdx = %d, want %d", gotIdx, tc.wantIdx)
			}
			if restoreCount != 1 {
				t.Errorf("restoreTerm called %d times, want 1", restoreCount)
			}
			raw := out.String()
			if !strings.Contains(raw, ansiHideCursor) {
				t.Error("expected cursor hide sequence in picker output")
			}
			if !strings.HasSuffix(raw, ansiShowCursor) {
				t.Error("expected picker output to end by restoring cursor visibility")
			}
		})
	}
}

func TestSelectSandboxRejectsNonTTY(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	theme := Theme{Color: false, Unicode: false, Interactive: false}
	_, err := theme.SelectSandbox(strings.NewReader(""), &out, []PickerItem{
		{Name: "tbx-alpha", State: "started", Region: "iad", TailscaleIP: "100.75.0.1"},
	})
	if err == nil || !strings.Contains(err.Error(), "tailbox ssh <name>") {
		t.Fatalf("expected non-TTY guidance error, got %v", err)
	}
}
