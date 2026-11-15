package tailscale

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
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthTokenLifecycleAndCaching(t *testing.T) {
	t.Parallel()

	var oauthCalls atomic.Int32
	var listCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth/token":
			if r.Method != http.MethodPost {
				t.Errorf("expected POST for oauth, got %s", r.Method)
			}
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
				t.Errorf("unexpected Content-Type %q", ct)
			}
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			if got := r.PostForm.Get("client_id"); got != "cid-test" {
				t.Errorf("client_id = %q, want cid-test", got)
			}
			if got := r.PostForm.Get("client_secret"); got != "super-secret-oauth-value" {
				t.Errorf("client_secret = %q, want super-secret-oauth-value", got)
			}
			if got := r.PostForm.Get("grant_type"); got != "client_credentials" {
				t.Errorf("grant_type = %q, want client_credentials", got)
			}

			n := oauthCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": fmt.Sprintf("tskey-api-tok-%d", n),
				"token_type":   "Bearer",
				"expires_in":   3600,
			})

		case "/api/v2/tailnet/-/devices":
			listCalls.Add(1)
			auth := r.Header.Get("Authorization")
			if auth != "Bearer tskey-api-tok-1" && auth != "Bearer tskey-api-tok-2" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"devices":[]}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var clockMu sync.Mutex
	currentTime := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		currentTime = currentTime.Add(d)
		clockMu.Unlock()
	}

	client, err := NewClient(
		"cid-test",
		"super-secret-oauth-value",
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithClock(clock),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	// Concurrent initial calls should share a single OAuth token fetch.
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := client.ListDevices(ctx); err != nil {
				t.Errorf("ListDevices: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := oauthCalls.Load(); got != 1 {
		t.Fatalf("oauthCalls = %d, want 1 after cached concurrent calls", got)
	}
	if got := listCalls.Load(); got != 5 {
		t.Fatalf("listCalls = %d, want 5", got)
	}

	// Advance 58 minutes (still >60s remaining on 3600s token): must still use cached token.
	advance(58 * time.Minute)
	if _, err := client.ListDevices(ctx); err != nil {
		t.Fatalf("ListDevices before refresh window: %v", err)
	}
	if got := oauthCalls.Load(); got != 1 {
		t.Fatalf("oauthCalls = %d, want 1 before 60s expiry window", got)
	}

	// Advance into the 60-second pre-expiry window (59m05s elapsed -> 55s left): must refresh.
	advance(65 * time.Second)
	if _, err := client.ListDevices(ctx); err != nil {
		t.Fatalf("ListDevices inside refresh window: %v", err)
	}
	if got := oauthCalls.Load(); got != 2 {
		t.Fatalf("oauthCalls = %d, want 2 after entering 60s refresh window", got)
	}
}

func TestCreateAuthKeyPayloadAndRedaction(t *testing.T) {
	t.Parallel()

	const rawSecretKey = "tskey-auth-k123456CNTRL-verysecretvalue999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/api/v2/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-secret-abc","token_type":"Bearer","expires_in":3600}`))

		case "/api/v2/tailnet/example.com%2Forg/keys":
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer tok-secret-abc" {
				t.Errorf("Authorization = %q, want Bearer tok-secret-abc", got)
			}

			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}

			var payload map[string]any
			if err := json.Unmarshal(bodyBytes, &payload); err != nil {
				t.Fatalf("json.Unmarshal request: %v", err)
			}

			if got, ok := payload["expirySeconds"].(float64); !ok || int64(got) != 300 {
				t.Errorf("expirySeconds = %v, want 300", payload["expirySeconds"])
			}
			if got := payload["description"]; got != "tailbox ephemeral sandbox" {
				t.Errorf("description = %v, want \"tailbox ephemeral sandbox\"", got)
			}

			caps, _ := payload["capabilities"].(map[string]any)
			devices, _ := caps["devices"].(map[string]any)
			create, _ := devices["create"].(map[string]any)

			if got, ok := create["reusable"].(bool); !ok || got != false {
				t.Errorf("reusable = %v, want false", create["reusable"])
			}
			if got, ok := create["ephemeral"].(bool); !ok || got != true {
				t.Errorf("ephemeral = %v, want true", create["ephemeral"])
			}
			if got, ok := create["preauthorized"].(bool); !ok || got != true {
				t.Errorf("preauthorized = %v, want true", create["preauthorized"])
			}
			tags, _ := create["tags"].([]any)
			if len(tags) != 1 || tags[0] != "tag:tailbox" {
				t.Errorf("tags = %v, want [\"tag:tailbox\"]", create["tags"])
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":  "k123456CNTRL",
				"key": rawSecretKey,
			})

		default:
			t.Errorf("unexpected request URI %q", r.RequestURI)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(
		"cid-1",
		"oauth-client-secret-xyz",
		WithBaseURL(srv.URL),
		WithTailnet("example.com/org"),
		WithHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ak, err := client.CreateAuthKey(context.Background(), "tag:tailbox", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreateAuthKey: %v", err)
	}
	if ak.ID != "k123456CNTRL" {
		t.Errorf("ID = %q, want k123456CNTRL", ak.ID)
	}
	if ak.Key != rawSecretKey {
		t.Errorf("Key = %q, want raw key for internal injection", ak.Key)
	}

	// Verify secret redaction across stringers, %#v, JSON marshaling, and client formatting.
	formatted := []string{
		ak.String(),
		fmt.Sprintf("%v", ak),
		fmt.Sprintf("%+v", ak),
		fmt.Sprintf("%#v", ak),
		client.String(),
		fmt.Sprintf("%#v", client),
	}
	marshaled, err := json.Marshal(ak)
	if err != nil {
		t.Fatalf("json.Marshal(AuthKey): %v", err)
	}
	formatted = append(formatted, string(marshaled))

	for _, s := range formatted {
		for _, secret := range []string{rawSecretKey, "oauth-client-secret-xyz", "tok-secret-abc"} {
			if strings.Contains(s, secret) {
				t.Errorf("formatted output %q leaked secret %q", s, secret)
			}
		}
	}
}

func TestListDevicesAndDeleteDeviceIdempotency(t *testing.T) {
	t.Parallel()

	var deleted sync.Map

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"Bearer","expires_in":3600}`))

		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/tailnet/-/devices":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"devices": [
					{
						"id": "987654321",
						"nodeId": "nABCDEF",
						"hostname": "tbx-alpha",
						"name": "tbx-alpha.tailnet.ts.net",
						"addresses": ["100.64.0.10", "fd7a:115c:a1e0::10"],
						"tags": ["tag:tailbox"],
						"lastSeen": "2026-11-14T23:00:00Z"
					}
				]
			}`))

		case r.Method == http.MethodDelete && strings.HasPrefix(r.RequestURI, "/api/v2/device/"):
			id := strings.TrimPrefix(r.RequestURI, "/api/v2/device/")
			if id == "id%2Fwith%2Fslash" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if _, already := deleted.LoadOrStore(id, true); already {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"device not found"}`))
				return
			}
			w.WriteHeader(http.StatusOK)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient("cid", "csec", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	devices, err := client.ListDevices(ctx)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("len(devices) = %d, want 1", len(devices))
	}
	got := devices[0]
	if got.ID != "987654321" || got.NodeID != "nABCDEF" || got.Hostname != "tbx-alpha" {
		t.Errorf("unexpected device: %+v", got)
	}
	if len(got.Addresses) != 2 || got.Addresses[0] != "100.64.0.10" {
		t.Errorf("unexpected addresses: %v", got.Addresses)
	}
	if len(got.Tags) != 1 || got.Tags[0] != "tag:tailbox" {
		t.Errorf("unexpected tags: %v", got.Tags)
	}
	if got.LastSeen.IsZero() {
		t.Error("expected parsed non-zero LastSeen")
	}

	// First delete succeeds with 200 OK.
	if err := client.DeleteDevice(ctx, "987654321"); err != nil {
		t.Fatalf("first DeleteDevice: %v", err)
	}
	// Second delete receives 404 Not Found and must still succeed idempotently.
	if err := client.DeleteDevice(ctx, "987654321"); err != nil {
		t.Fatalf("second DeleteDevice (404): got %v, want nil", err)
	}
	// Verify path escaping on device IDs containing reserved characters.
	if err := client.DeleteDevice(ctx, "id/with/slash"); err != nil {
		t.Fatalf("DeleteDevice escaped ID: %v", err)
	}
}

func TestBoundedErrorResponseAndAPIError(t *testing.T) {
	t.Parallel()

	hugeBody := strings.Repeat("X", 64*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/oauth/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-err","token_type":"Bearer","expires_in":3600}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(hugeBody))
	}))
	defer srv.Close()

	client, err := NewClient("cid", "csec-sensitive", WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	_, err = client.ListDevices(context.Background())
	if err == nil {
		t.Fatal("expected error on 502 Bad Gateway, got nil")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError via errors.As, got %T (%v)", err, err)
	}
	if apiErr.StatusCode != http.StatusBadGateway {
		t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, http.StatusBadGateway)
	}
	if len(apiErr.Body) > maxErrorBodyBytes {
		t.Errorf("len(apiErr.Body) = %d, exceeds limit %d", len(apiErr.Body), maxErrorBodyBytes)
	}
	if len(apiErr.Body) != maxErrorBodyBytes {
		t.Errorf("len(apiErr.Body) = %d, want %d", len(apiErr.Body), maxErrorBodyBytes)
	}
	if strings.Contains(err.Error(), "csec-sensitive") || strings.Contains(err.Error(), "tok-err") {
		t.Errorf("error string leaked secret: %v", err)
	}
}
