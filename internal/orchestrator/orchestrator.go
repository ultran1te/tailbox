package orchestrator

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ultran1te/tailbox/internal/fly"
	"github.com/ultran1te/tailbox/internal/tailscale"
)

const (
	// DefaultTag is the default Tailscale ACL tag applied to ephemeral sandboxes.
	DefaultTag = "tag:sandbox"

	// DefaultTTL is the default sandbox self-destruct lifetime.
	DefaultTTL = 30 * time.Minute

	// DefaultPollInterval is the default interval between Tailscale device readiness checks.
	DefaultPollInterval = 1500 * time.Millisecond

	// DefaultReadyTimeout is the default maximum wait for a new VM to join the tailnet.
	DefaultReadyTimeout = 45 * time.Second

	// DefaultCleanupTimeout bounds detached rollback teardown after failed provisioning.
	DefaultCleanupTimeout = 10 * time.Second

	// DefaultAuthKeyExpiry is the TTL of single-use Tailscale auth keys minted during Up.
	DefaultAuthKeyExpiry = 5 * time.Minute
)

var (
	// ErrAlreadyExists is returned when Up is called for an active sandbox name.
	ErrAlreadyExists = errors.New("sandbox already exists")

	// ErrNotFound is returned when Down finds neither a managed Fly machine nor a tagged Tailscale device.
	ErrNotFound = errors.New("sandbox not found")

	sandboxNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
)

// ValidateSandboxName validates that name is 1-32 chars of lowercase ASCII letters,
// digits, and interior hyphens, safe as a DNS label, Tailscale hostname, and Fly machine name.
func ValidateSandboxName(name string) error {
	if !sandboxNameRe.MatchString(name) {
		return fmt.Errorf(
			"invalid sandbox name %q: must match ^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$ (1-32 lowercase alphanumeric chars or interior hyphens)",
			name,
		)
	}
	return nil
}

// GenerateSandboxName creates a cryptographically random sandbox name ("tbx-<6 hex chars>").
func GenerateSandboxName() (string, error) {
	var buf [3]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generating random sandbox name: %w", err)
	}
	return "tbx-" + hex.EncodeToString(buf[:]), nil
}

// TailscaleAPI defines the narrow Tailscale client interface required by Orchestrator.
type TailscaleAPI interface {
	CreateAuthKey(ctx context.Context, tag string, expiry time.Duration) (tailscale.AuthKey, error)
	ListDevices(ctx context.Context) ([]tailscale.Device, error)
	DeleteDevice(ctx context.Context, deviceID string) error
}

// FlyAPI defines the narrow Fly Machines client interface required by Orchestrator.
type FlyAPI interface {
	CreateMachine(ctx context.Context, req fly.CreateMachineRequest) (*fly.Machine, error)
	ListMachines(ctx context.Context) ([]fly.Machine, error)
	DestroyMachine(ctx context.Context, machineID string) error
}

// Sandbox represents the correlated Fly.io + Tailscale state of a managed sandbox.
type Sandbox struct {
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Region      string    `json:"region,omitempty"`
	MachineID   string    `json:"machine_id,omitempty"`
	DeviceID    string    `json:"device_id,omitempty"`
	TailscaleIP string    `json:"tailscale_ip,omitempty"`
	DNSName     string    `json:"dns_name,omitempty"`
	SSHCommand  string    `json:"ssh_command,omitempty"`
	Image       string    `json:"image,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitempty"`
	LastSeen    time.Time `json:"last_seen,omitempty"`
}

// DownResult summarizes the Fly machines and Tailscale devices cleaned up by Down.
type DownResult struct {
	Name                string   `json:"name"`
	DestroyedMachineIDs []string `json:"destroyed_machine_ids"`
	DeletedDeviceIDs    []string `json:"deleted_device_ids"`
}

// UpOptions configures provisioning of a new ephemeral sandbox.
type UpOptions struct {
	Name        string
	Image       string
	Region      string
	Tag         string
	TTL         time.Duration
	CPUs        int
	MemoryMB    int
	WaitTimeout time.Duration
	OnStatus    func(msg string)
}

// Option configures an Orchestrator.
type Option func(*Orchestrator) error

// WithPollInterval sets how frequently Up polls Tailscale for device registration.
func WithPollInterval(d time.Duration) Option {
	return func(o *Orchestrator) error {
		if d <= 0 {
			return errors.New("poll interval must be positive")
		}
		o.PollInterval = d
		return nil
	}
}

// WithReadyTimeout sets the default maximum wait for a sandbox to join Tailscale.
func WithReadyTimeout(d time.Duration) Option {
	return func(o *Orchestrator) error {
		if d <= 0 {
			return errors.New("ready timeout must be positive")
		}
		o.ReadyTimeout = d
		return nil
	}
}

// WithCleanupTimeout sets the timeout used for detached rollback teardown when Up fails.
func WithCleanupTimeout(d time.Duration) Option {
	return func(o *Orchestrator) error {
		if d <= 0 {
			return errors.New("cleanup timeout must be positive")
		}
		o.cleanupTimeout = d
		return nil
	}
}

// WithDefaultTag overrides the default Tailscale ACL tag ("tag:sandbox").
func WithDefaultTag(tag string) Option {
	return func(o *Orchestrator) error {
		tag = strings.TrimSpace(tag)
		if !strings.HasPrefix(tag, "tag:") || len(tag) <= len("tag:") {
			return fmt.Errorf("invalid default tag %q: must have form \"tag:<name>\"", tag)
		}
		o.defaultTag = tag
		return nil
	}
}

// Orchestrator coordinates zero-port Fly.io Firecracker microVMs and Tailscale tailnet state.
type Orchestrator struct {
	ts             TailscaleAPI
	fly            FlyAPI
	defaultTag     string
	PollInterval   time.Duration
	ReadyTimeout   time.Duration
	cleanupTimeout time.Duration
}

// New constructs an Orchestrator with narrow client interfaces and configurable polling.
func New(ts TailscaleAPI, flyClient FlyAPI, opts ...Option) (*Orchestrator, error) {
	if ts == nil {
		return nil, errors.New("tailscale api client is required")
	}
	if flyClient == nil {
		return nil, errors.New("fly api client is required")
	}

	o := &Orchestrator{
		ts:             ts,
		fly:            flyClient,
		defaultTag:     DefaultTag,
		PollInterval:   DefaultPollInterval,
		ReadyTimeout:   DefaultReadyTimeout,
		cleanupTimeout: DefaultCleanupTimeout,
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(o); err != nil {
			return nil, fmt.Errorf("configuring orchestrator: %w", err)
		}
	}

	return o, nil
}

// Up validates inputs, ensures no duplicate sandbox exists, mints a 5m single-use ephemeral
// Tailscale auth key, creates a zero-port Fly Machine, and polls until a 100.x Tailscale IPv4
// appears—rolling back the Fly Machine with a detached context if readiness fails or is canceled.
func (o *Orchestrator) Up(ctx context.Context, opts UpOptions) (*Sandbox, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		generated, err := GenerateSandboxName()
		if err != nil {
			return nil, err
		}
		name = generated
	}
	if err := ValidateSandboxName(name); err != nil {
		return nil, err
	}

	image := strings.TrimSpace(opts.Image)
	if image == "" {
		return nil, errors.New("sandbox image is required")
	}

	region := strings.TrimSpace(opts.Region)
	if region == "" {
		region = fly.DefaultRegion
	}

	tag := strings.TrimSpace(opts.Tag)
	if tag == "" {
		tag = o.defaultTag
	}
	if !strings.HasPrefix(tag, "tag:") || len(tag) <= len("tag:") {
		return nil, fmt.Errorf("invalid tailscale tag %q: must have form \"tag:<name>\"", tag)
	}

	ttl := opts.TTL
	if ttl == 0 {
		ttl = DefaultTTL
	}
	ttlSeconds := int(ttl / time.Second)
	if ttl < 0 || ttlSeconds <= 0 {
		return nil, fmt.Errorf("invalid sandbox ttl %s: must be at least 1s", ttl)
	}

	cpus := opts.CPUs
	if cpus == 0 {
		cpus = fly.DefaultCPUs
	}
	if cpus < 0 {
		return nil, fmt.Errorf("invalid cpus %d: must be positive", cpus)
	}

	memoryMB := opts.MemoryMB
	if memoryMB == 0 {
		memoryMB = fly.DefaultMemoryMB
	}
	if memoryMB < 0 {
		return nil, fmt.Errorf("invalid memory %d: must be positive", memoryMB)
	}

	waitTimeout := opts.WaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = o.ReadyTimeout
	}

	notify := func(msg string) {
		if opts.OnStatus != nil {
			opts.OnStatus(msg)
		}
	}

	notify(fmt.Sprintf("checking existing sandboxes for %q...", name))
	machines, devices, err := o.fetchStateConcurrently(ctx)
	if err != nil {
		return nil, fmt.Errorf("checking existing sandboxes: %w", err)
	}
	for _, m := range fly.FilterManaged(machines) {
		if (m.SandboxName() == name || m.Name == name) && !strings.EqualFold(m.State, "destroyed") {
			return nil, fmt.Errorf("checking existing sandboxes: %q (machine %s): %w", name, m.ID, ErrAlreadyExists)
		}
	}
	for _, d := range devices {
		if strings.EqualFold(d.Hostname, name) && hasTag(d.Tags, tag) {
			return nil, fmt.Errorf("checking existing sandboxes: %q (tailscale device %s): %w", name, d.ID, ErrAlreadyExists)
		}
	}

	notify(fmt.Sprintf("minting single-use ephemeral tailscale auth key (%s)...", tag))
	authKey, err := o.ts.CreateAuthKey(ctx, tag, DefaultAuthKeyExpiry)
	if err != nil {
		return nil, fmt.Errorf("minting tailscale auth key: %w", err)
	}

	notify(fmt.Sprintf("creating zero-port fly machine %q in %s...", name, region))
	machine, err := o.fly.CreateMachine(ctx, fly.CreateMachineRequest{
		Name:       name,
		Region:     region,
		Image:      image,
		AuthKey:    authKey.Key,
		TTLSeconds: ttlSeconds,
		CPUs:       cpus,
		MemoryMB:   memoryMB,
	})
	if err != nil {
		return nil, fmt.Errorf("creating sandbox machine %q: %w", name, err)
	}

	notify(fmt.Sprintf("waiting for %q to join tailnet (timeout %s)...", name, waitTimeout))
	waitCtx, cancelWait := context.WithTimeout(ctx, waitTimeout)
	defer cancelWait()

	dev, ipv4, err := o.pollUntilReady(waitCtx, name, tag)
	if err != nil {
		notify(fmt.Sprintf("provisioning failed; rolling back fly machine %s...", machine.ID))
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cleanupTimeout)
		defer cancel()

		if destroyErr := o.fly.DestroyMachine(cleanupCtx, machine.ID); destroyErr != nil {
			combined := errors.Join(
				fmt.Errorf("waiting for sandbox %q to join tailnet: %w", name, err),
				fmt.Errorf("rolling back fly machine %q: %w", machine.ID, destroyErr),
			)
			return nil, combined
		}
		return nil, fmt.Errorf("waiting for sandbox %q to join tailnet (rolled back machine %s): %w", name, machine.ID, err)
	}

	sb := buildSandbox(name, machine, &dev, ipv4)
	return &sb, nil
}

func (o *Orchestrator) pollUntilReady(ctx context.Context, name, tag string) (tailscale.Device, string, error) {
	interval := o.PollInterval
	if interval <= 0 {
		interval = DefaultPollInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return tailscale.Device{}, "", ctx.Err()
		case <-ticker.C:
			devices, err := o.ts.ListDevices(ctx)
			if err != nil {
				return tailscale.Device{}, "", fmt.Errorf("polling tailscale devices: %w", err)
			}
			for _, d := range devices {
				if strings.EqualFold(d.Hostname, name) && hasTag(d.Tags, tag) {
					if ipv4 := extractTailscaleIPv4(d.Addresses); ipv4 != "" {
						return d, ipv4, nil
					}
				}
			}
		}
	}
}

// List fetches Fly machines and Tailscale devices concurrently, correlates managed sandboxes
// (including pending and orphan drift states), and returns results sorted by sandbox name.
func (o *Orchestrator) List(ctx context.Context) ([]Sandbox, error) {
	machines, devices, err := o.fetchStateConcurrently(ctx)
	if err != nil {
		return nil, err
	}

	managed := fly.FilterManaged(machines)
	seenNames := make(map[string]bool, len(managed))
	matchedDeviceIDs := make(map[string]bool)
	sandboxes := make([]Sandbox, 0, len(managed))

	for i := range managed {
		m := &managed[i]
		sbName := m.SandboxName()
		seenNames[sbName] = true

		var matched *tailscale.Device
		var ipv4 string
		for j := range devices {
			d := &devices[j]
			if strings.EqualFold(d.Hostname, sbName) && hasTag(d.Tags, o.defaultTag) {
				matched = d
				ipv4 = extractTailscaleIPv4(d.Addresses)
				matchedDeviceIDs[d.ID] = true
				break
			}
		}
		sandboxes = append(sandboxes, buildSandbox(sbName, m, matched, ipv4))
	}

	for i := range devices {
		d := &devices[i]
		if matchedDeviceIDs[d.ID] || !hasTag(d.Tags, o.defaultTag) {
			continue
		}
		sbName := strings.ToLower(strings.TrimSpace(d.Hostname))
		if sbName == "" || seenNames[sbName] {
			continue
		}
		seenNames[sbName] = true
		ipv4 := extractTailscaleIPv4(d.Addresses)
		sandboxes = append(sandboxes, buildSandbox(sbName, nil, d, ipv4))
	}

	slices.SortFunc(sandboxes, func(a, b Sandbox) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return sandboxes, nil
}

// Down validates name, looks up matching managed Fly machine(s) and tagged Tailscale device(s),
// returns ErrNotFound if neither exists, or tears down all matching resources.
func (o *Orchestrator) Down(ctx context.Context, name string) (*DownResult, error) {
	name = strings.TrimSpace(name)
	if err := ValidateSandboxName(name); err != nil {
		return nil, err
	}

	machines, devices, err := o.fetchStateConcurrently(ctx)
	if err != nil {
		return nil, fmt.Errorf("looking up sandbox %q: %w", name, err)
	}

	var targetMachines []fly.Machine
	for _, m := range fly.FilterManaged(machines) {
		if m.SandboxName() == name || m.Name == name {
			targetMachines = append(targetMachines, m)
		}
	}

	var targetDevices []tailscale.Device
	for _, d := range devices {
		if strings.EqualFold(d.Hostname, name) && hasTag(d.Tags, o.defaultTag) && d.ID != "" {
			targetDevices = append(targetDevices, d)
		}
	}

	if len(targetMachines) == 0 && len(targetDevices) == 0 {
		return nil, fmt.Errorf("sandbox %q not found: %w", name, ErrNotFound)
	}

	res := &DownResult{
		Name:                name,
		DestroyedMachineIDs: make([]string, 0, len(targetMachines)),
		DeletedDeviceIDs:    make([]string, 0, len(targetDevices)),
	}

	var errs []error
	for _, m := range targetMachines {
		if err := o.fly.DestroyMachine(ctx, m.ID); err != nil {
			errs = append(errs, fmt.Errorf("destroying fly machine %q: %w", m.ID, err))
			continue
		}
		res.DestroyedMachineIDs = append(res.DestroyedMachineIDs, m.ID)
	}

	for _, d := range targetDevices {
		if err := o.ts.DeleteDevice(ctx, d.ID); err != nil {
			errs = append(errs, fmt.Errorf("deleting tailscale device %q: %w", d.ID, err))
			continue
		}
		res.DeletedDeviceIDs = append(res.DeletedDeviceIDs, d.ID)
	}

	if len(errs) > 0 {
		return res, errors.Join(errs...)
	}
	return res, nil
}

func (o *Orchestrator) fetchStateConcurrently(ctx context.Context) ([]fly.Machine, []tailscale.Device, error) {
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		machines []fly.Machine
		devices  []tailscale.Device
		flyErr   error
		tsErr    error
		wg       sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		machines, flyErr = o.fly.ListMachines(fetchCtx)
		if flyErr != nil {
			cancel()
		}
	}()

	go func() {
		defer wg.Done()
		devices, tsErr = o.ts.ListDevices(fetchCtx)
		if tsErr != nil {
			cancel()
		}
	}()

	wg.Wait()

	// If the caller context itself was not canceled, prefer reporting the primary upstream failure
	// rather than the sibling goroutine's secondary context.Canceled error.
	if flyErr != nil && tsErr != nil {
		if ctx.Err() == nil {
			if errors.Is(flyErr, context.Canceled) && !errors.Is(tsErr, context.Canceled) {
				return nil, nil, fmt.Errorf("listing tailscale devices: %w", tsErr)
			}
			if errors.Is(tsErr, context.Canceled) && !errors.Is(flyErr, context.Canceled) {
				return nil, nil, fmt.Errorf("listing fly machines: %w", flyErr)
			}
		}
		return nil, nil, errors.Join(
			fmt.Errorf("listing fly machines: %w", flyErr),
			fmt.Errorf("listing tailscale devices: %w", tsErr),
		)
	}
	if flyErr != nil {
		return nil, nil, fmt.Errorf("listing fly machines: %w", flyErr)
	}
	if tsErr != nil {
		return nil, nil, fmt.Errorf("listing tailscale devices: %w", tsErr)
	}
	return machines, devices, nil
}

func buildSandbox(name string, m *fly.Machine, d *tailscale.Device, ipv4 string) Sandbox {
	sb := Sandbox{
		Name:       name,
		SSHCommand: "ssh root@" + name,
	}

	switch {
	case m != nil && d != nil && ipv4 != "":
		sb.State = m.State
		if sb.State == "" {
			sb.State = "ready"
		}
	case m != nil && (d == nil || ipv4 == ""):
		sb.State = "pending"
	default:
		sb.State = "orphan"
	}

	if m != nil {
		sb.MachineID = m.ID
		sb.Region = m.Region
		sb.Image = m.Config.Image
		sb.CreatedAt = m.CreatedAt
	}

	if d != nil {
		sb.DeviceID = d.ID
		sb.TailscaleIP = ipv4
		sb.DNSName = strings.TrimSuffix(strings.TrimSpace(d.Name), ".")
		sb.LastSeen = d.LastSeen
	}

	return sb
}

func extractTailscaleIPv4(addresses []string) string {
	for _, raw := range addresses {
		trimmed := strings.TrimSpace(raw)
		if !strings.HasPrefix(trimmed, "100.") {
			continue
		}
		if addr, err := netip.ParseAddr(trimmed); err == nil && addr.Is4() {
			return addr.String()
		}
	}
	return ""
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), want) {
			return true
		}
	}
	return false
}
