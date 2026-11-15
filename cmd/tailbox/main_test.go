package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ultran1te/tailbox/internal/ui"
)

func newMockControlPlane(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()

	var mu sync.Mutex
	var events []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"Bearer","expires_in":3600}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tailnet/-/devices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"devices": [
					{
						"id": "dev-1",
						"hostname": "tbx-one",
						"name": "tbx-one.tailnet.ts.net.",
						"addresses": ["100.77.0.1"],
						"tags": ["tag:sandbox"]
					},
					{
						"id": "dev-2",
						"hostname": "tbx-two",
						"name": "tbx-two.tailnet.ts.net.",
						"addresses": ["100.77.0.2"],
						"tags": ["tag:sandbox"]
					}
				]
			}`))

		case r.Method == http.MethodGet && r.URL.Path == "/apps/test-app/machines":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{
					"id": "m-1",
					"name": "tbx-one",
					"state": "started",
					"region": "iad",
					"config": {"metadata": {"tailbox_managed": "true", "tailbox_name": "tbx-one"}}
				},
				{
					"id": "m-2",
					"name": "tbx-two",
					"state": "started",
					"region": "ord",
					"config": {"metadata": {"tailbox_managed": "true", "tailbox_name": "tbx-two"}}
				}
			]`))

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/apps/test-app/machines/"):
			mu.Lock()
			events = append(events, "fly:"+strings.TrimPrefix(r.URL.Path, "/apps/test-app/machines/"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v2/device/"):
			mu.Lock()
			events = append(events, "ts:"+strings.TrimPrefix(r.URL.Path, "/api/v2/device/"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]string, len(events))
		copy(cp, events)
		return cp
	}
}

func makeTestEnv(srvURL string) func(string) string {
	env := map[string]string{
		"TS_OAUTH_CLIENT_ID":     "cid",
		"TS_OAUTH_CLIENT_SECRET": "csec",
		"FLY_API_TOKEN":          "ftok",
		"FLY_APP_NAME":           "test-app",
		"TS_API_URL":             srvURL,
		"FLY_API_URL":            srvURL,
		"NO_COLOR":               "1",
	}
	return func(k string) string {
		return env[k]
	}
}

func TestCLIExecStreamJSONAndExitCode(t *testing.T) {
	t.Parallel()

	srv, _ := newMockControlPlane(t)
	getenv := makeTestEnv(srv.URL)

	var capturedSSHArgs []string
	fakeSSH := func(ctx context.Context, sshArgs []string) *exec.Cmd {
		capturedSSHArgs = append([]string(nil), sshArgs...)
		return exec.CommandContext(ctx, "sh", "-c", "printf 'hello from sandbox\\n'; exit 0")
	}

	// 1. Exec without '--' preserves remote command flags like '-a'
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"exec", "tbx-one", "uname", "-a"}, getenv, strings.NewReader(""), &stdout, &stderr, fakeSSH)
	if code != 0 {
		t.Fatalf("run(exec) code = %d, stderr = %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "hello from sandbox" {
		t.Errorf("stdout = %q, want 'hello from sandbox'", stdout.String())
	}
	joinedSSH := strings.Join(capturedSSHArgs, " ")
	if !strings.Contains(joinedSSH, "root@100.77.0.1 uname -a") {
		t.Errorf("unexpected ssh args: %v", capturedSSHArgs)
	}

	// 2. Exec with '-json' and non-zero remote exit code propagates exit code + JSON output
	fakeSSHExit7 := func(ctx context.Context, _ []string) *exec.Cmd {
		return exec.CommandContext(ctx, "sh", "-c", "printf 'out-text'; printf 'err-text' >&2; exit 7")
	}
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), []string{"exec", "-json", "tbx-two", "--", "sh", "-c", "echo hi world"}, getenv, strings.NewReader(""), &stdout, &stderr, fakeSSHExit7)
	if code != 7 {
		t.Fatalf("expected propagated exit code 7, got %d (stderr=%s)", code, stderr.String())
	}
	var parsed execJSONOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal exec json: %v (raw=%s)", err, stdout.String())
	}
	if parsed.Sandbox != "tbx-two" || parsed.TailscaleIP != "100.77.0.2" || parsed.ExitCode != 7 || parsed.Stdout != "out-text" || parsed.Stderr != "err-text" {
		t.Errorf("unexpected exec JSON payload: %+v", parsed)
	}
}

func TestCLIDownMultiListAndDownAll(t *testing.T) {
	t.Parallel()

	t.Run("multi-list down", func(t *testing.T) {
		t.Parallel()
		srv, getEvents := newMockControlPlane(t)
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"down", "tbx-one", "tbx-two", "-json"}, makeTestEnv(srv.URL), nil, &stdout, &stderr, nil)
		if code != 0 {
			t.Fatalf("down multi code = %d, stderr = %s", code, stderr.String())
		}
		events := getEvents()
		if len(events) != 4 {
			t.Fatalf("expected 4 delete calls (2 fly + 2 ts), got %v", events)
		}
	})

	t.Run("bare tailbox down cleans up all sandboxes", func(t *testing.T) {
		t.Parallel()
		srv, getEvents := newMockControlPlane(t)
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"down"}, makeTestEnv(srv.URL), nil, &stdout, &stderr, nil)
		if code != 0 {
			t.Fatalf("bare down code = %d, stderr = %s", code, stderr.String())
		}
		events := getEvents()
		if len(events) != 4 {
			t.Fatalf("expected bare down to clean all 4 resources, got %v", events)
		}
		if !strings.Contains(stdout.String(), "Cleaned up 2 sandboxes") {
			t.Errorf("unexpected stdout: %q", stdout.String())
		}
	})
}

func TestCLITabCompletionAndDotEnvFallback(t *testing.T) {
	t.Parallel()

	srv, _ := newMockControlPlane(t)
	getenv := makeTestEnv(srv.URL)

	// 1. Dynamic completion on `down` returns both sandboxes, then filters out already-typed ones!
	var out bytes.Buffer
	run(context.Background(), []string{"__complete", "down", "--", ""}, getenv, nil, &out, &bytes.Buffer{}, nil)
	got := strings.Fields(out.String())
	if strings.Join(got, ",") != "tbx-one,tbx-two" {
		t.Fatalf("__complete down = %v, want [tbx-one tbx-two]", got)
	}

	out.Reset()
	run(context.Background(), []string{"__complete", "down", "tbx-one", "--", ""}, getenv, nil, &out, &bytes.Buffer{}, nil)
	got = strings.Fields(out.String())
	if strings.Join(got, ",") != "tbx-two" {
		t.Fatalf("__complete down after tbx-one = %v, want [tbx-two]", got)
	}

	// 2. Shell completion scripts generate cleanly for bash, zsh, and fish.
	for _, sh := range []string{"bash", "zsh", "fish"} {
		out.Reset()
		code := run(context.Background(), []string{"completion", sh}, getenv, nil, &out, &bytes.Buffer{}, nil)
		if code != 0 || !strings.Contains(out.String(), "__complete") {
			t.Errorf("completion %s failed: code=%d out=%q", sh, code, out.String())
		}
	}

	// 3. .env fallback parser loads values without overriding process env.
	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, ".env")
	content := "# comment\nFLY_APP_NAME=\"from-dotenv\"\nexport TS_TAG='tag:custom'\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(.env): %v", err)
	}
	merged := withDotEnvFallback(func(k string) string {
		if k == "FLY_APP_NAME" {
			return "from-process-env"
		}
		return ""
	}, envPath)
	if got := merged("FLY_APP_NAME"); got != "from-process-env" {
		t.Errorf("process env must win over .env, got %q", got)
	}
	if got := merged("TS_TAG"); got != "tag:custom" {
		t.Errorf("expected fallback TS_TAG=tag:custom, got %q", got)
	}
}

func TestCLISSHDirectPickerAndCompletion(t *testing.T) {
	t.Parallel()

	srv, _ := newMockControlPlane(t)
	getenv := makeTestEnv(srv.URL)

	// 1. Direct `tailbox ssh tbx-one` resolves Tailscale IP and allocates interactive TTY (-t).
	var capturedArgs []string
	fakeSSH := func(ctx context.Context, sshArgs []string) *exec.Cmd {
		capturedArgs = append([]string(nil), sshArgs...)
		return exec.CommandContext(ctx, "sh", "-c", "exit 0")
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"ssh", "tbx-one"}, getenv, strings.NewReader(""), &stdout, &stderr, fakeSSH)
	if code != 0 {
		t.Fatalf("run(ssh tbx-one) code = %d, stderr = %s", code, stderr.String())
	}
	joined := strings.Join(capturedArgs, " ")
	if !strings.Contains(joined, "-t") || !strings.HasSuffix(joined, "-- root@100.77.0.1") {
		t.Errorf("unexpected ssh args for direct connect: %v", capturedArgs)
	}

	// 2. Interactive `tailbox ssh` launches selector and connects to selected sandbox.
	capturedArgs = nil
	stdout.Reset()
	stderr.Reset()
	err := runSSH(
		context.Background(),
		[]string{"-u", "dev"},
		getenv,
		strings.NewReader(""),
		&stdout,
		&stderr,
		fakeSSH,
		func(_ io.Reader, _ io.Writer, _ ui.Theme, items []ui.PickerItem) (int, error) {
			if len(items) != 2 {
				t.Fatalf("expected 2 selectable sandboxes, got %d", len(items))
			}
			return 1, nil // Select tbx-two
		},
	)
	if err != nil {
		t.Fatalf("runSSH(picker) error = %v", err)
	}
	joined = strings.Join(capturedArgs, " ")
	if !strings.HasSuffix(joined, "-- dev@100.77.0.2") {
		t.Errorf("unexpected ssh args from picker: %v", capturedArgs)
	}

	// 3. Canceling the interactive selector exits cleanly (nil error) without invoking ssh.
	sshInvoked := false
	err = runSSH(
		context.Background(),
		nil,
		getenv,
		strings.NewReader(""),
		&stdout,
		&stderr,
		func(ctx context.Context, _ []string) *exec.Cmd {
			sshInvoked = true
			return exec.CommandContext(ctx, "sh", "-c", "exit 0")
		},
		func(_ io.Reader, _ io.Writer, _ ui.Theme, _ []ui.PickerItem) (int, error) {
			return -1, ui.ErrPickerCanceled
		},
	)
	if err != nil {
		t.Fatalf("expected nil error on picker cancel, got %v", err)
	}
	if sshInvoked {
		t.Error("ssh should not be invoked when picker is canceled")
	}

	// 4. Tab completion for `tailbox ssh <TAB>` lists live ready sandboxes.
	var compOut bytes.Buffer
	run(context.Background(), []string{"__complete", "ssh", "--", ""}, getenv, nil, &compOut, &bytes.Buffer{}, nil)
	if got := strings.Join(strings.Fields(compOut.String()), ","); got != "tbx-one,tbx-two" {
		t.Errorf("__complete ssh = %q, want 'tbx-one,tbx-two'", got)
	}
}

func TestCLIUpWithSSHFlag(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	machineCreated := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-up","token_type":"Bearer","expires_in":3600}`))

		case r.Method == http.MethodGet && r.URL.Path == "/apps/test-app/machines":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tailnet/-/devices":
			mu.Lock()
			created := machineCreated
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if !created {
				_, _ = w.Write([]byte(`{"devices":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"devices": [{
					"id": "dev-fresh",
					"hostname": "tbx-fresh",
					"name": "tbx-fresh.tailnet.ts.net.",
					"addresses": ["100.77.9.9"],
					"tags": ["tag:sandbox"]
				}]
			}`))

		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/tailnet/-/keys":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"k-1","key":"tskey-auth-test"}`))

		case r.Method == http.MethodPost && r.URL.Path == "/apps/test-app/machines":
			mu.Lock()
			machineCreated = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m-fresh","name":"tbx-fresh","state":"started","region":"iad"}`))

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	getenv := makeTestEnv(srv.URL)

	// Reject incompatible `-ssh -json` before provisioning anything.
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"up", "-ssh", "-json"}, getenv, strings.NewReader(""), &stdout, &stderr, nil); code != 1 {
		t.Fatalf("expected exit 1 for -ssh -json, got %d", code)
	}
	if machineCreated {
		t.Fatal("expected zero Fly machines created when flags are invalid")
	}

	var capturedSSH []string
	fakeSSH := func(ctx context.Context, sshArgs []string) *exec.Cmd {
		capturedSSH = append([]string(nil), sshArgs...)
		return exec.CommandContext(ctx, "sh", "-c", "exit 0")
	}

	stdout.Reset()
	stderr.Reset()
	code := run(context.Background(), []string{"up", "tbx-fresh", "-ssh"}, getenv, strings.NewReader(""), &stdout, &stderr, fakeSSH)
	if code != 0 {
		t.Fatalf("run(up -ssh) code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ssh root@tbx-fresh") {
		t.Errorf("expected Sandbox Ready card on stdout, got:\n%s", stdout.String())
	}
	joined := strings.Join(capturedSSH, " ")
	if !strings.Contains(joined, "-t") || !strings.HasSuffix(joined, "-- root@100.77.9.9") {
		t.Errorf("unexpected ssh args from up -ssh: %v", capturedSSH)
	}
}
