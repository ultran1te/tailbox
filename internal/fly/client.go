package fly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the base URL for the Fly.io Machines v1 API.
	DefaultBaseURL = "https://api.machines.dev/v1"

	// DefaultTimeout is the default HTTP timeout for Fly Machines API requests.
	DefaultTimeout = 15 * time.Second

	// DefaultRegion is the default Fly region when none is specified.
	DefaultRegion = "iad"

	// DefaultCPUKind is the default Firecracker vCPU class.
	DefaultCPUKind = "shared"

	// DefaultCPUs is the default vCPU count per sandbox machine.
	DefaultCPUs = 1

	// DefaultMemoryMB is the default RAM allocation in megabytes per sandbox machine.
	DefaultMemoryMB = 256

	// MetadataKeyManaged marks a Fly Machine as managed by tailbox.
	MetadataKeyManaged = "tailbox_managed"

	// MetadataKeyName records the logical tailbox sandbox name on a Fly Machine.
	MetadataKeyName = "tailbox_name"

	maxErrorBodyBytes   = 4096
	redactedPlaceholder = "[REDACTED]"
)

// APIError represents a non-2xx HTTP response from the Fly.io Machines API.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

// Error implements the error interface without exposing API tokens.
func (e *APIError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("fly machines api %s %s (status %d): %s", e.Method, e.Path, e.StatusCode, e.Body)
	}
	return fmt.Sprintf("fly machines api %s %s (status %d)", e.Method, e.Path, e.StatusCode)
}

// CreateMachineRequest specifies the parameters for launching a zero-port sandbox microVM.
type CreateMachineRequest struct {
	Name       string
	Region     string
	Image      string
	AuthKey    string
	TTLSeconds int
	CPUKind    string
	CPUs       int
	MemoryMB   int
}

// String implements fmt.Stringer with AuthKey redacted.
func (r CreateMachineRequest) String() string {
	return fmt.Sprintf(
		"CreateMachineRequest{Name:%q, Region:%q, Image:%q, AuthKey:%q, TTLSeconds:%d, CPUKind:%q, CPUs:%d, MemoryMB:%d}",
		r.Name, r.Region, r.Image, redactedPlaceholder, r.TTLSeconds, r.CPUKind, r.CPUs, r.MemoryMB,
	)
}

// GoString implements fmt.GoStringer so %#v never leaks AuthKey.
func (r CreateMachineRequest) GoString() string {
	return "fly." + r.String()
}

// MachineGuest describes the vCPU and memory sizing of a Fly Machine.
type MachineGuest struct {
	CPUKind  string `json:"cpu_kind"`
	CPUs     int    `json:"cpus"`
	MemoryMB int    `json:"memory_mb"`
}

// MachineSummaryConfig captures non-sensitive configuration metadata returned by Fly.
// Environment variables are intentionally excluded so secret env vars (like TS_AUTHKEY)
// are never retained in memory or re-serialized after creation.
type MachineSummaryConfig struct {
	Image       string            `json:"image,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Guest       MachineGuest      `json:"guest,omitempty"`
	AutoDestroy bool              `json:"auto_destroy,omitempty"`
}

// Machine represents a Fly.io Firecracker microVM instance.
type Machine struct {
	ID        string               `json:"id"`
	Name      string               `json:"name"`
	State     string               `json:"state"`
	Region    string               `json:"region"`
	CreatedAt time.Time            `json:"created_at"`
	Config    MachineSummaryConfig `json:"config"`
}

// IsManaged reports whether the machine carries tailbox management metadata.
func (m Machine) IsManaged() bool {
	return m.Config.Metadata != nil && m.Config.Metadata[MetadataKeyManaged] == "true"
}

// SandboxName returns the tailbox sandbox name from metadata, falling back to Name.
func (m Machine) SandboxName() string {
	if m.Config.Metadata != nil {
		if name := m.Config.Metadata[MetadataKeyName]; name != "" {
			return name
		}
	}
	return m.Name
}

// FilterManaged returns only the machines marked with tailbox_managed == "true".
func FilterManaged(machines []Machine) []Machine {
	managed := make([]Machine, 0, len(machines))
	for _, m := range machines {
		if m.IsManaged() {
			managed = append(managed, m)
		}
	}
	return managed
}

// Option configures a Fly Machines Client.
type Option func(*Client) error

// WithBaseURL overrides the Fly Machines API base URL (e.g. for httptest servers).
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

// Client is a Fly.io Machines v1 REST API client.
type Client struct {
	baseURL    string
	apiToken   string
	appName    string
	httpClient *http.Client
}

// NewClient constructs a configured Fly Machines API client.
func NewClient(apiToken, appName string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(apiToken) == "" {
		return nil, errors.New("fly api token is required")
	}
	appName = strings.TrimSpace(appName)
	if appName == "" {
		return nil, errors.New("fly app name is required")
	}

	c := &Client{
		baseURL:    DefaultBaseURL,
		apiToken:   apiToken,
		appName:    appName,
		httpClient: &http.Client{Timeout: DefaultTimeout},
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(c); err != nil {
			return nil, fmt.Errorf("configuring fly client: %w", err)
		}
	}

	return c, nil
}

// String implements fmt.Stringer without exposing FLY_API_TOKEN.
func (c *Client) String() string {
	if c == nil {
		return "<nil>"
	}
	return fmt.Sprintf("fly.Client{BaseURL:%q, AppName:%q}", c.baseURL, c.appName)
}

// GoString implements fmt.GoStringer without exposing FLY_API_TOKEN.
func (c *Client) GoString() string {
	return c.String()
}

type createMachinePayload struct {
	Name   string               `json:"name"`
	Region string               `json:"region"`
	Config createMachineSpecCfg `json:"config"`
}

// createMachineSpecCfg intentionally omits any "services" field so Fly allocates
// zero public IPv4/IPv6 ports on the Firecracker microVM.
type createMachineSpecCfg struct {
	Image       string            `json:"image"`
	Env         map[string]string `json:"env"`
	Metadata    map[string]string `json:"metadata"`
	Guest       MachineGuest      `json:"guest"`
	AutoDestroy bool              `json:"auto_destroy"`
	Restart     machineRestart    `json:"restart"`
}

type machineRestart struct {
	Policy string `json:"policy"`
}

// CreateMachine provisions a disposable, zero-public-port Fly Machine.
func (c *Client) CreateMachine(ctx context.Context, req CreateMachineRequest) (*Machine, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("machine name is required")
	}
	image := strings.TrimSpace(req.Image)
	if image == "" {
		return nil, errors.New("machine image is required")
	}
	if strings.TrimSpace(req.AuthKey) == "" {
		return nil, errors.New("tailscale auth key is required")
	}
	if req.TTLSeconds <= 0 {
		return nil, fmt.Errorf("invalid sandbox ttl %d: must be positive seconds", req.TTLSeconds)
	}

	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = DefaultRegion
	}
	cpuKind := strings.TrimSpace(req.CPUKind)
	if cpuKind == "" {
		cpuKind = DefaultCPUKind
	}
	cpus := req.CPUs
	if cpus == 0 {
		cpus = DefaultCPUs
	}
	if cpus < 0 {
		return nil, fmt.Errorf("invalid cpus %d: must be positive", cpus)
	}
	memoryMB := req.MemoryMB
	if memoryMB == 0 {
		memoryMB = DefaultMemoryMB
	}
	if memoryMB < 0 {
		return nil, fmt.Errorf("invalid memory_mb %d: must be positive", memoryMB)
	}

	payload := createMachinePayload{
		Name:   name,
		Region: region,
		Config: createMachineSpecCfg{
			Image: image,
			Env: map[string]string{
				"TS_AUTHKEY":          req.AuthKey,
				"SANDBOX_NAME":        name,
				"SANDBOX_TTL_SECONDS": strconv.Itoa(req.TTLSeconds),
			},
			Metadata: map[string]string{
				MetadataKeyManaged: "true",
				MetadataKeyName:    name,
			},
			Guest: MachineGuest{
				CPUKind:  cpuKind,
				CPUs:     cpus,
				MemoryMB: memoryMB,
			},
			AutoDestroy: true,
			Restart: machineRestart{
				Policy: "no",
			},
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encoding fly create machine request: %w", err)
	}

	path := fmt.Sprintf("/apps/%s/machines", url.PathEscape(c.appName))
	var created Machine
	if err := c.doJSON(ctx, http.MethodPost, path, bodyBytes, &created); err != nil {
		return nil, fmt.Errorf("creating fly machine: %w", err)
	}
	if created.ID == "" {
		return nil, errors.New("creating fly machine: response missing machine id")
	}
	return &created, nil
}

// ListMachines returns all machines in the configured Fly application.
func (c *Client) ListMachines(ctx context.Context) ([]Machine, error) {
	path := fmt.Sprintf("/apps/%s/machines", url.PathEscape(c.appName))
	var machines []Machine
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &machines); err != nil {
		return nil, fmt.Errorf("listing fly machines: %w", err)
	}
	if machines == nil {
		return []Machine{}, nil
	}
	return machines, nil
}

// ListManagedMachines returns only machines created and tagged by tailbox.
func (c *Client) ListManagedMachines(ctx context.Context) ([]Machine, error) {
	machines, err := c.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	return FilterManaged(machines), nil
}

// DestroyMachine force-destroys a Fly Machine by ID. HTTP 404 is treated as nil
// so teardown is idempotent when auto_destroy has already reaped the VM.
func (c *Client) DestroyMachine(ctx context.Context, machineID string) error {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		return errors.New("fly machine id is required")
	}

	path := fmt.Sprintf("/apps/%s/machines/%s?force=true", url.PathEscape(c.appName), url.PathEscape(machineID))
	if err := c.doJSON(ctx, http.MethodDelete, path, nil, nil); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("destroying fly machine %q: %w", machineID, err)
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody []byte, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("building request %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiToken)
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
