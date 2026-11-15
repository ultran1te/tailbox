package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestCreateMachineZeroPortPayloadAndSecretRedaction(t *testing.T) {
	t.Parallel()

	const (
		flyToken = "FlyV1 fm2_super_secret_token_value"
		authKey  = "tskey-auth-k999-secret-ephemeral-key"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.RequestURI != "/apps/my%2Ffly-app/machines" {
			t.Errorf("RequestURI = %q, want /apps/my%%2Ffly-app/machines", r.RequestURI)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+flyToken {
			t.Errorf("Authorization = %q, want Bearer <token>", got)
		}

		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}

		var body map[string]any
		if err := json.Unmarshal(rawBody, &body); err != nil {
			t.Fatalf("Unmarshal request: %v", err)
		}

		// Top-level name & region MUST sit outside config.
		if got := body["name"]; got != "tbx-agent01" {
			t.Errorf("top-level name = %v, want tbx-agent01", got)
		}
		if got := body["region"]; got != "iad" {
			t.Errorf("top-level region = %v, want iad", got)
		}
		if _, exists := body["services"]; exists {
			t.Errorf("top-level services must be omitted, got %v", body["services"])
		}

		cfg, ok := body["config"].(map[string]any)
		if !ok {
			t.Fatalf("missing config object: %v", body)
		}
		if _, exists := cfg["name"]; exists {
			t.Errorf("name must not appear inside config: %v", cfg["name"])
		}
		if _, exists := cfg["region"]; exists {
			t.Errorf("region must not appear inside config: %v", cfg["region"])
		}
		// Zero-port invariant: services MUST be completely absent from config.
		if _, exists := cfg["services"]; exists {
			t.Errorf("config.services MUST be omitted for zero public ports, got %v", cfg["services"])
		}

		if got := cfg["image"]; got != "registry.fly.io/tailbox-sandbox:latest" {
			t.Errorf("config.image = %v, want registry.fly.io/tailbox-sandbox:latest", got)
		}
		if got, ok := cfg["auto_destroy"].(bool); !ok || !got {
			t.Errorf("config.auto_destroy = %v, want true", cfg["auto_destroy"])
		}

		restart, _ := cfg["restart"].(map[string]any)
		if got := restart["policy"]; got != "no" {
			t.Errorf("config.restart.policy = %v, want \"no\"", got)
		}

		env, _ := cfg["env"].(map[string]any)
		if env["TS_AUTHKEY"] != authKey {
			t.Errorf("env.TS_AUTHKEY = %v, want %q", env["TS_AUTHKEY"], authKey)
		}
		if env["SANDBOX_NAME"] != "tbx-agent01" {
			t.Errorf("env.SANDBOX_NAME = %v, want tbx-agent01", env["SANDBOX_NAME"])
		}
		if env["SANDBOX_TTL_SECONDS"] != "900" {
			t.Errorf("env.SANDBOX_TTL_SECONDS = %v, want \"900\"", env["SANDBOX_TTL_SECONDS"])
		}

		meta, _ := cfg["metadata"].(map[string]any)
		if meta["tailbox_managed"] != "true" {
			t.Errorf("metadata.tailbox_managed = %v, want \"true\"", meta["tailbox_managed"])
		}
		if meta["tailbox_name"] != "tbx-agent01" {
			t.Errorf("metadata.tailbox_name = %v, want \"tbx-agent01\"", meta["tailbox_name"])
		}

		guest, _ := cfg["guest"].(map[string]any)
		if guest["cpu_kind"] != "shared" {
			t.Errorf("guest.cpu_kind = %v, want \"shared\"", guest["cpu_kind"])
		}
		if cpus, ok := guest["cpus"].(float64); !ok || int(cpus) != 2 {
			t.Errorf("guest.cpus = %v, want 2", guest["cpus"])
		}
		if mem, ok := guest["memory_mb"].(float64); !ok || int(mem) != 1024 {
			t.Errorf("guest.memory_mb = %v, want 1024", guest["memory_mb"])
		}

		// Simulate Fly echoing back config.env in the HTTP response to verify
		// Machine never retains or re-serializes TS_AUTHKEY.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "148ed69a0b1289",
			"name": "tbx-agent01",
			"state": "started",
			"region": "iad",
			"created_at": "2026-11-14T23:10:00Z",
			"config": {
				"image": "registry.fly.io/tailbox-sandbox:latest",
				"env": {"TS_AUTHKEY": "` + authKey + `"},
				"metadata": {"tailbox_managed": "true", "tailbox_name": "tbx-agent01"},
				"guest": {"cpu_kind": "shared", "cpus": 2, "memory_mb": 1024},
				"auto_destroy": true
			}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(flyToken, "my/fly-app", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	req := CreateMachineRequest{
		Name:       "tbx-agent01",
		Region:     "iad",
		Image:      "registry.fly.io/tailbox-sandbox:latest",
		AuthKey:    authKey,
		TTLSeconds: 900,
		CPUs:       2,
		MemoryMB:   1024,
	}

	m, err := client.CreateMachine(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	if m.ID != "148ed69a0b1289" || m.Name != "tbx-agent01" || m.State != "started" || m.Region != "iad" {
		t.Errorf("unexpected machine: %+v", m)
	}
	if !m.IsManaged() || m.SandboxName() != "tbx-agent01" {
		t.Errorf("expected managed machine with sandbox name tbx-agent01: %+v", m)
	}

	reMarshaled, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("json.Marshal(Machine): %v", err)
	}

	outputs := []string{
		client.String(),
		fmt.Sprintf("%#v", client),
		req.String(),
		fmt.Sprintf("%#v", req),
		fmt.Sprintf("%+v", m),
		string(reMarshaled),
	}
	for _, out := range outputs {
		if strings.Contains(out, flyToken) || strings.Contains(out, authKey) {
			t.Errorf("output %q leaked secret material", out)
		}
	}
}

func TestListMachinesManagedFilteringAndDestroyIdempotency(t *testing.T) {
	t.Parallel()

	var destroyed sync.Map

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apps/tailbox-app/machines":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{
					"id": "m-managed-1",
					"name": "tbx-one",
					"state": "started",
					"region": "iad",
					"created_at": "2026-11-14T23:00:00Z",
					"config": {
						"metadata": {"tailbox_managed": "true", "tailbox_name": "tbx-one"}
					}
				},
				{
					"id": "m-unmanaged-2",
					"name": "other-worker",
					"state": "started",
					"region": "ord",
					"created_at": "2026-11-14T22:00:00Z",
					"config": {
						"metadata": {"role": "postgres"}
					}
				}
			]`))

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/apps/tailbox-app/machines/"):
			if r.URL.Query().Get("force") != "true" {
				t.Errorf("expected query force=true, got %q", r.URL.RawQuery)
			}
			id := strings.TrimPrefix(r.RequestURI, "/apps/tailbox-app/machines/")
			id = strings.TrimSuffix(id, "?force=true")
			if id == "m%2Fspecial" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if _, seen := destroyed.LoadOrStore(id, true); seen {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"machine not found"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient("tok-123", "tailbox-app", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	all, err := client.ListMachines(ctx)
	if err != nil {
		t.Fatalf("ListMachines: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("len(all) = %d, want 2", len(all))
	}

	managed, err := client.ListManagedMachines(ctx)
	if err != nil {
		t.Fatalf("ListManagedMachines: %v", err)
	}
	if len(managed) != 1 || managed[0].ID != "m-managed-1" {
		t.Fatalf("unexpected managed machines: %+v", managed)
	}

	// First destroy succeeds (200 OK).
	if err := client.DestroyMachine(ctx, "m-managed-1"); err != nil {
		t.Fatalf("first DestroyMachine: %v", err)
	}
	// Second destroy gets 404 Not Found and must succeed idempotently.
	if err := client.DestroyMachine(ctx, "m-managed-1"); err != nil {
		t.Fatalf("second DestroyMachine (404): got %v, want nil", err)
	}
	// Path-escaped machine ID verification.
	if err := client.DestroyMachine(ctx, "m/special"); err != nil {
		t.Fatalf("DestroyMachine escaped ID: %v", err)
	}
}

func TestFlyBoundedErrorBody(t *testing.T) {
	t.Parallel()

	oversized := strings.Repeat("E", 32*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(oversized))
	}))
	defer srv.Close()

	client, err := NewClient("secret-fly-token", "tailbox-app", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.ListMachines(context.Background())
	if err == nil {
		t.Fatal("expected error on 500 response")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError via errors.As, got %T (%v)", err, err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode = %d, want 500", apiErr.StatusCode)
	}
	if len(apiErr.Body) != maxErrorBodyBytes {
		t.Errorf("len(apiErr.Body) = %d, want %d", len(apiErr.Body), maxErrorBodyBytes)
	}
	if strings.Contains(err.Error(), "secret-fly-token") {
		t.Errorf("error string leaked FLY_API_TOKEN: %v", err)
	}
}
