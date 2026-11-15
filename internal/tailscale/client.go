package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultBaseURL is the base URL for the Tailscale v2 REST API.
	DefaultBaseURL = "https://api.tailscale.com"

	// DefaultTailnet resolves to the authenticated OAuth client's default tailnet.
	DefaultTailnet = "-"

	// DefaultTimeout is the default HTTP client timeout for Tailscale API calls.
	DefaultTimeout = 15 * time.Second

	// DefaultAuthKeyExpiry is the default TTL for newly minted one-time auth keys.
	DefaultAuthKeyExpiry = 300 * time.Second

	tokenRefreshMargin  = 60 * time.Second
	maxErrorBodyBytes   = 4096
	redactedPlaceholder = "[REDACTED]"
)

// APIError represents a non-2xx HTTP response from the Tailscale API.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

// Error implements the error interface without exposing credentials.
func (e *APIError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("tailscale api %s %s (status %d): %s", e.Method, e.Path, e.StatusCode, e.Body)
	}
	return fmt.Sprintf("tailscale api %s %s (status %d)", e.Method, e.Path, e.StatusCode)
}

// AuthKey holds a minted Tailscale ephemeral pre-authorized device key.
// Formatting methods redact the secret key material automatically.
type AuthKey struct {
	ID  string
	Key string
}

// Redacted returns a constant placeholder suitable for logs and diagnostics.
func (k AuthKey) Redacted() string {
	return redactedPlaceholder
}

// String implements fmt.Stringer with secret material redacted.
func (k AuthKey) String() string {
	return fmt.Sprintf("AuthKey{ID:%q, Key:%q}", k.ID, k.Redacted())
}

// GoString implements fmt.GoStringer so %#v never leaks key material.
func (k AuthKey) GoString() string {
	return fmt.Sprintf("tailscale.AuthKey{ID:%q, Key:%q}", k.ID, k.Redacted())
}

// MarshalJSON prevents accidental serialization of the raw auth key secret.
func (k AuthKey) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}{
		ID:  k.ID,
		Key: k.Redacted(),
	})
}

// Device represents a node registered in a Tailscale tailnet.
type Device struct {
	ID        string    `json:"id"`
	NodeID    string    `json:"nodeId"`
	Hostname  string    `json:"hostname"`
	Name      string    `json:"name"`
	Addresses []string  `json:"addresses"`
	Tags      []string  `json:"tags"`
	LastSeen  time.Time `json:"lastSeen"`
}

// Option configures a Client.
type Option func(*Client) error

// WithBaseURL overrides the Tailscale API base URL (e.g. for httptest servers).
func WithBaseURL(baseURL string) Option {
	return func(c *Client) error {
		trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		if trimmed == "" {
			return errors.New("base url must not be empty")
		}
		u, err := url.Parse(trimmed)
		if err != nil {
			return fmt.Errorf("parsing base url: %w", err)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid base url %q: must include http or https scheme and host", baseURL)
		}
		c.baseURL = trimmed
		return nil
	}
}

// WithTailnet overrides the target tailnet organization name (default "-").
func WithTailnet(tailnet string) Option {
	return func(c *Client) error {
		trimmed := strings.TrimSpace(tailnet)
		if trimmed == "" {
			return errors.New("tailnet must not be empty")
		}
		c.tailnet = trimmed
		return nil
	}
}

// WithHTTPClient injects a custom *http.Client.
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) error {
		if httpClient == nil {
			return errors.New("http client must not be nil")
		}
		c.httpClient = httpClient
		return nil
	}
}

// WithClock injects a deterministic clock function for token expiry testing.
func WithClock(now func() time.Time) Option {
	return func(c *Client) error {
		if now == nil {
			return errors.New("clock function must not be nil")
		}
		c.now = now
		return nil
	}
}

// Client is a concurrency-safe Tailscale v2 REST API client using OAuth client credentials.
type Client struct {
	baseURL      string
	tailnet      string
	clientID     string
	clientSecret string
	httpClient   *http.Client
	now          func() time.Time

	mu          sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

// NewClient constructs a configured Tailscale API client.
func NewClient(clientID, clientSecret string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, errors.New("tailscale oauth client id is required")
	}
	if strings.TrimSpace(clientSecret) == "" {
		return nil, errors.New("tailscale oauth client secret is required")
	}

	c := &Client{
		baseURL:      DefaultBaseURL,
		tailnet:      DefaultTailnet,
		clientID:     clientID,
		clientSecret: clientSecret,
		httpClient:   &http.Client{Timeout: DefaultTimeout},
		now:          time.Now,
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(c); err != nil {
			return nil, fmt.Errorf("configuring tailscale client: %w", err)
		}
	}

	return c, nil
}

// String implements fmt.Stringer without exposing OAuth secrets or cached tokens.
func (c *Client) String() string {
	if c == nil {
		return "<nil>"
	}
	return fmt.Sprintf("tailscale.Client{BaseURL:%q, Tailnet:%q, ClientID:%q}", c.baseURL, c.tailnet, c.clientID)
}

// GoString implements fmt.GoStringer without exposing OAuth secrets or cached tokens.
func (c *Client) GoString() string {
	return c.String()
}

type oauthTokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

func (c *Client) token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if c.accessToken != "" && now.Add(tokenRefreshMargin).Before(c.tokenExpiry) {
		return c.accessToken, nil
	}

	form := url.Values{}
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.clientSecret)
	form.Set("grant_type", "client_credentials")

	path := "/api/v2/oauth/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("building tailscale oauth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting tailscale oauth token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("requesting tailscale oauth token: %w", readAPIError(http.MethodPost, path, resp.StatusCode, resp.Body))
	}

	var tok oauthTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return "", fmt.Errorf("decoding tailscale oauth token: %w", err)
	}
	if tok.AccessToken == "" {
		return "", errors.New("tailscale oauth response missing access_token")
	}
	if tok.ExpiresIn <= 0 {
		return "", fmt.Errorf("tailscale oauth response invalid expires_in %d", tok.ExpiresIn)
	}

	c.accessToken = tok.AccessToken
	c.tokenExpiry = c.now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	return c.accessToken, nil
}

type createAuthKeyRequest struct {
	Capabilities  authKeyCapabilities `json:"capabilities"`
	ExpirySeconds int64               `json:"expirySeconds"`
	Description   string              `json:"description"`
}

type authKeyCapabilities struct {
	Devices authKeyDeviceCapabilities `json:"devices"`
}

type authKeyDeviceCapabilities struct {
	Create authKeyDeviceCreate `json:"create"`
}

type authKeyDeviceCreate struct {
	Reusable      bool     `json:"reusable"`
	Ephemeral     bool     `json:"ephemeral"`
	Preauthorized bool     `json:"preauthorized"`
	Tags          []string `json:"tags"`
}

type createAuthKeyResponse struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

// CreateAuthKey mints a single-use, ephemeral, pre-authorized Tailscale auth key scoped to tag.
func (c *Client) CreateAuthKey(ctx context.Context, tag string, expiry time.Duration) (AuthKey, error) {
	tag = strings.TrimSpace(tag)
	if !strings.HasPrefix(tag, "tag:") || len(tag) <= len("tag:") {
		return AuthKey{}, fmt.Errorf("invalid tailscale tag %q: must have form \"tag:<name>\"", tag)
	}

	if expiry == 0 {
		expiry = DefaultAuthKeyExpiry
	}
	expirySeconds := int64(expiry / time.Second)
	if expiry < 0 || expirySeconds <= 0 {
		return AuthKey{}, fmt.Errorf("invalid auth key expiry %s: must be at least 1s", expiry)
	}

	payload := createAuthKeyRequest{
		Capabilities: authKeyCapabilities{
			Devices: authKeyDeviceCapabilities{
				Create: authKeyDeviceCreate{
					Reusable:      false,
					Ephemeral:     true,
					Preauthorized: true,
					Tags:          []string{tag},
				},
			},
		},
		ExpirySeconds: expirySeconds,
		Description:   "tailbox ephemeral sandbox",
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return AuthKey{}, fmt.Errorf("encoding tailscale auth key request: %w", err)
	}

	path := fmt.Sprintf("/api/v2/tailnet/%s/keys", url.PathEscape(c.tailnet))
	var parsed createAuthKeyResponse
	if err := c.doJSON(ctx, http.MethodPost, path, bodyBytes, &parsed); err != nil {
		return AuthKey{}, fmt.Errorf("creating tailscale auth key: %w", err)
	}
	if parsed.ID == "" || parsed.Key == "" {
		return AuthKey{}, errors.New("creating tailscale auth key: response missing id or key")
	}

	return AuthKey{
		ID:  parsed.ID,
		Key: parsed.Key,
	}, nil
}

type listDevicesResponse struct {
	Devices []Device `json:"devices"`
}

// ListDevices lists all devices in the configured tailnet.
func (c *Client) ListDevices(ctx context.Context) ([]Device, error) {
	path := fmt.Sprintf("/api/v2/tailnet/%s/devices", url.PathEscape(c.tailnet))
	var parsed listDevicesResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &parsed); err != nil {
		return nil, fmt.Errorf("listing tailscale devices: %w", err)
	}
	if parsed.Devices == nil {
		return []Device{}, nil
	}
	return parsed.Devices, nil
}

// DeleteDevice removes a device from the tailnet by ID. HTTP 404 is treated as nil
// so teardown remains idempotent if an ephemeral node has already been reaped.
func (c *Client) DeleteDevice(ctx context.Context, deviceID string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return errors.New("tailscale device id is required")
	}

	path := fmt.Sprintf("/api/v2/device/%s", url.PathEscape(deviceID))
	if err := c.doJSON(ctx, http.MethodDelete, path, nil, nil); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("deleting tailscale device %q: %w", deviceID, err)
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error {
	accessToken, err := c.token(ctx)
	if err != nil {
		return err
	}

	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("building request %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("executing request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return readAPIError(method, path, resp.StatusCode, resp.Body)
	}

	if dst == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return fmt.Errorf("decoding response %s %s: %w", method, path, err)
	}
	return nil
}

func readAPIError(method, path string, statusCode int, r io.Reader) *APIError {
	limited := io.LimitReader(r, maxErrorBodyBytes)
	raw, _ := io.ReadAll(limited)
	return &APIError{
		Method:     method,
		Path:       path,
		StatusCode: statusCode,
		Body:       strings.TrimSpace(string(raw)),
	}
}
