package ui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"
)

const (
	ansiHideCursor = "\033[?25l"
	ansiShowCursor = "\033[?25h"
	ansiClearToEnd = "\r\033[J"
)

// ErrPickerCanceled is returned when the user cancels the interactive selector (Esc, q, Ctrl+C).
var ErrPickerCanceled = errors.New("selection canceled")

// PickerItem represents one selectable sandbox entry in the interactive SSH menu.
type PickerItem struct {
	Name        string
	State       string
	Region      string
	TailscaleIP string
	MachineID   string
}

// SelectSandbox opens an interactive arrow-key + Enter selector on a real terminal.
func (t Theme) SelectSandbox(stdin io.Reader, out io.Writer, items []PickerItem) (int, error) {
	if len(items) == 0 {
		return -1, errors.New("no sandboxes available to select")
	}

	inFile, ok := stdin.(*os.File)
	if !ok || !IsTTY(inFile) || !IsTTY(out) {
		return -1, errors.New("terminal is not interactive; pass a sandbox name: tailbox ssh <name>")
	}

	return t.SelectWithCbreak(inFile, out, items, func() (func(), error) {
		return enableCbreak(inFile)
	})
}

// SelectWithCbreak runs the interactive selector using an injectable cbreak activator
// so unit tests can simulate raw keystrokes without a real PTY.
func (t Theme) SelectWithCbreak(
	in io.Reader,
	out io.Writer,
	items []PickerItem,
	enterCbreak func() (func(), error),
) (int, error) {
	if len(items) == 0 {
		return -1, errors.New("no sandboxes available to select")
	}

	restoreTerm, err := enterCbreak()
	if err != nil {
		return -1, fmt.Errorf("enabling raw terminal input: %w", err)
	}
	cleaned := false
	totalLines := len(items) + 1
	rendered := false

	cleanup := func() {
		if cleaned {
			return
		}
		cleaned = true
		if rendered {
			fmt.Fprintf(out, "\033[%dA%s", totalLines, ansiClearToEnd)
		}
		fmt.Fprint(out, ansiShowCursor)
		restoreTerm()
	}
	defer cleanup()

	fmt.Fprint(out, ansiHideCursor)

	maxName := 0
	maxRegion := 0
	for _, it := range items {
		if w := utf8.RuneCountInString(it.Name); w > maxName {
			maxName = w
		}
		if w := utf8.RuneCountInString(dash(it.Region)); w > maxRegion {
			maxRegion = w
		}
	}

	selected := 0
	draw := func(redraw bool) {
		if redraw {
			fmt.Fprintf(out, "\033[%dA", totalLines)
		}
		hint := "  ↑/↓ or j/k move · enter connect · 1-9 quick-pick · q/esc cancel"
		fmt.Fprintf(out, "%s%s\n", ansiClearLine, t.Muted(hint))

		pointer := ">"
		if t.Unicode {
			pointer = "❯"
		}

		for i, it := range items {
			reg := dash(it.Region)
			ip := dash(it.TailscaleIP)
			namePad := padSpaces(maxName - utf8.RuneCountInString(it.Name))
			regPad := padSpaces(maxRegion - utf8.RuneCountInString(reg))
			badge, _ := t.StatusBadge(it.State)
			numPrefix := fmt.Sprintf("%d.", i+1)

			if i == selected {
				fmt.Fprintf(
					out,
					"%s  %s %s %s%s   %s   %s%s   %s\n",
					ansiClearLine,
					t.BoldCyan(pointer),
					t.Cyan(numPrefix),
					t.BoldCyan(it.Name),
					namePad,
					badge,
					t.Bright(reg),
					regPad,
					t.Teal(ip),
				)
			} else {
				fmt.Fprintf(
					out,
					"%s    %s %s%s   %s   %s%s   %s\n",
					ansiClearLine,
					t.Slate(numPrefix),
					t.Muted(it.Name),
					namePad,
					badge,
					t.Slate(reg),
					regPad,
					t.Slate(ip),
				)
			}
		}
		rendered = true
	}

	draw(false)

	var buf [64]byte
	for {
		n, readErr := in.Read(buf[:])
		data := buf[:n]

		for i := 0; i < len(data); {
			// Handle ANSI escape sequences (\x1b[A, \x1b[B, \x1bOA, \x1bOB, \x1b[1;2A, etc.) vs bare Esc.
			if data[i] == 0x1b {
				if i+1 == len(data) {
					cleanup()
					return -1, ErrPickerCanceled
				}
				switch data[i+1] {
				case '[':
					j := i + 2
					for j < len(data) && (data[j] < 0x40 || data[j] > 0x7e) {
						j++
					}
					if j >= len(data) {
						i = len(data)
						continue
					}
					final := data[j]
					i = j + 1
					switch final {
					case 'A': // Up arrow
						selected = (selected - 1 + len(items)) % len(items)
						draw(true)
					case 'B': // Down arrow
						selected = (selected + 1) % len(items)
						draw(true)
					case 'H': // Home
						selected = 0
						draw(true)
					case 'F': // End
						selected = len(items) - 1
						draw(true)
					}
				case 'O':
					if i+2 >= len(data) {
						i = len(data)
						continue
					}
					final := data[i+2]
					i += 3
					switch final {
					case 'A':
						selected = (selected - 1 + len(items)) % len(items)
						draw(true)
					case 'B':
						selected = (selected + 1) % len(items)
						draw(true)
					case 'H':
						selected = 0
						draw(true)
					case 'F':
						selected = len(items) - 1
						draw(true)
					}
				default:
					i += 2
				}
				continue
			}

			b := data[i]
			i++

			switch b {
			case 0x03, 0x04, 'q', 'Q': // Ctrl+C, Ctrl+D, q
				cleanup()
				return -1, ErrPickerCanceled

			case '\r', '\n': // Enter
				cleanup()
				return selected, nil

			case 'k', 'K', 0x10: // Vim k or Ctrl+P (up)
				selected = (selected - 1 + len(items)) % len(items)
				draw(true)

			case 'j', 'J', 0x0e: // Vim j or Ctrl+N (down)
				selected = (selected + 1) % len(items)
				draw(true)

			default:
				if b >= '1' && b <= '9' {
					idx := int(b - '1')
					if idx < len(items) {
						selected = idx
						cleanup()
						return selected, nil
					}
				}
			}
		}

		if readErr != nil {
			cleanup()
			if errors.Is(readErr, io.EOF) {
				return -1, ErrPickerCanceled
			}
			return -1, readErr
		}
	}
}

func padSpaces(n int) string {
	if n <= 0 {
		return ""
	}
	var b [64]byte
	if n <= len(b) {
		for i := range n {
			b[i] = ' '
		}
		return string(b[:n])
	}
	out := make([]byte, n)
	for i := range out {
		out[i] = ' '
	}
	return string(out)
}
