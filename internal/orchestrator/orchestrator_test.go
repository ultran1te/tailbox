package orchestrator

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ultran1te/tailbox/internal/fly"
	"github.com/ultran1te/tailbox/internal/tailscale"
)

// Compile-time assertions that concrete clients satisfy narrow orchestrator interfaces.
var (
	_ TailscaleAPI = (*tailscale.Client)(nil)
	_ FlyAPI       = (*fly.Client)(nil)
)

type fakeTailscale struct {
	mu           sync.Mutex
	authKeyCalls int
	lastTag      string
	lastExpiry   time.Duration
	authKeyErr   error
	devicesFn    func(ctx context.Context, call int) ([]tailscale.Device, error)
	listCalls    int
	deletedIDs   []string
	deleteErr    error
}

func (f *fakeTailscale) CreateAuthKey(_ context.Context, tag string, expiry time.Duration) (tailscale.AuthKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authKeyCalls++
	f.lastTag = tag
	f.lastExpiry = expiry
	if f.authKeyErr != nil {
		return tailscale.AuthKey{}, f.authKeyErr
	}
	return tailscale.AuthKey{ID: "k-1", Key: "tskey-auth-secret-1"}, nil
}

func (f *fakeTailscale) ListDevices(ctx context.Context) ([]tailscale.Device, error) {
	f.mu.Lock()
	f.listCalls++
	call := f.listCalls
	fn := f.devicesFn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(ctx, call)
}

func (f *fakeTailscale) DeleteDevice(ctx context.Context, deviceID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deletedIDs = append(f.deletedIDs, deviceID)
	return nil
}

type fakeFly struct {
	mu                 sync.Mutex
	createdReqs        []fly.CreateMachineRequest
	createErr          error
	machinesFn         func(ctx context.Context) ([]fly.Machine, error)
	machines           []fly.Machine
	listErr            error
	destroyedIDs       []string
	destroyCtxHadErr   bool
	destroyCtxDeadline bool
	destroyErr         error
}

func (f *fakeFly) CreateMachine(_ context.Context, req fly.CreateMachineRequest) (*fly.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdReqs = append(f.createdReqs, req)
	if f.createErr != nil {
		return nil, f.createErr
	}
	m := fly.Machine{
		ID:        "fly-mach-001",
		Name:      req.Name,
		State:     "started",
		Region:    req.Region,
		CreatedAt: time.Date(2026, 11, 14, 23, 0, 0, 0, time.UTC),
		Config: fly.MachineSummaryConfig{
			Image: req.Image,
			Metadata: map[string]string{
				fly.MetadataKeyManaged: "true",
				fly.MetadataKeyName:    req.Name,
			},
		},
	}
	return &m, nil
}

func (f *fakeFly) ListMachines(ctx context.Context) ([]fly.Machine, error) {
	f.mu.Lock()
	fn := f.machinesFn
	listErr := f.listErr
	snapshot := make([]fly.Machine, len(f.machines))
	copy(snapshot, f.machines)
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx)
	}
	if listErr != nil {
		return nil, listErr
	}
	return snapshot, nil
}

func (f *fakeFly) DestroyMachine(ctx context.Context, machineID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyCtxHadErr = ctx.Err() != nil
	_, f.destroyCtxDeadline = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.destroyErr != nil {
		return f.destroyErr
	}
	f.destroyedIDs = append(f.destroyedIDs, machineID)
	return nil
}

func TestValidateAndGenerateSandboxName(t *testing.T) {
	t.Parallel()

	valid := []string{
		"a",
		"0",
		"ab",
		"tbx-a1b2c3",
		"agent-build-99",
		strings.Repeat("a", 32),
		"a" + strings.Repeat("-", 30) + "z",
	}
	for _, name := range valid {
		if err := ValidateSandboxName(name); err != nil {
			t.Errorf("ValidateSandboxName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"-leading",
		"trailing-",
		"-",
		"UpperCase",
		"has_underscore",
		"has.dot",
		"has space",
		"../traversal",
		"slash/name",
		strings.Repeat("a", 33),
	}
	for _, name := range invalid {
		if err := ValidateSandboxName(name); err == nil {
			t.Errorf("ValidateSandboxName(%q) = nil, expected validation error", name)
		}
	}

	genPattern := regexp.MustCompile(`^tbx-[0-9a-f]{6}$`)
	for range 20 {
		gen, err := GenerateSandboxName()
		if err != nil {
			t.Fatalf("GenerateSandboxName: %v", err)
		}
		if !genPattern.MatchString(gen) {
			t.Fatalf("generated name %q does not match ^tbx-[0-9a-f]{6}$", gen)
		}
		if err := ValidateSandboxName(gen); err != nil {
			t.Fatalf("generated name %q failed validation: %v", gen, err)
		}
	}
}

func TestUpHappyPathAcrossThreePollTicks(t *testing.T) {
	t.Parallel()

	ts := &fakeTailscale{}
	fc := &fakeFly{}

	// Call 1 = preflight duplicate check.
	// Calls 2, 3 = poll ticks 1 & 2 (not ready / IPv6 only).
	// Call 4 = poll tick 3 (ready with 100.x Tailscale IPv4!).
	ts.devicesFn = func(_ context.Context, call int) ([]tailscale.Device, error) {
		if call == 1 || call == 2 {
			return []tailscale.Device{}, nil
		}
		fc.mu.Lock()
		name := fc.createdReqs[0].Name
		fc.mu.Unlock()
		if call == 3 {
			// Registered without 100.x IPv4 yet -> keep polling.
			return []tailscale.Device{
				{
					ID:        "dev-42",
					Hostname:  name,
					Name:      name + ".tailnet.ts.net.",
					Addresses: []string{"fd7a:115c:a1e0::42"},
					Tags:      []string{"tag:sandbox"},
				},
			}, nil
		}
		return []tailscale.Device{
			{
				ID:        "dev-42",
				NodeID:    "n42",
				Hostname:  name,
				Name:      name + ".tailnet.ts.net.",
				Addresses: []string{"fd7a:115c:a1e0::42", "100.100.42.42"},
				Tags:      []string{"tag:sandbox"},
			},
		}, nil
	}

	orch, err := New(
		ts,
		fc,
		WithPollInterval(5*time.Millisecond),
		WithReadyTimeout(2*time.Second),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sb, err := orch.Up(context.Background(), UpOptions{
		Image:    "ghcr.io/ultran1te/tailbox-sandbox:latest",
		Region:   "iad",
		TTL:      15 * time.Minute,
		CPUs:     1,
		MemoryMB: 256,
	})
	if err != nil {
		t.Fatalf("Up: %v", err)
	}

	if len(sb.Name) != 10 || !strings.HasPrefix(sb.Name, "tbx-") {
		t.Errorf("expected tbx-<6hex> name, got %q", sb.Name)
	}
	if ts.lastExpiry != 5*time.Minute {
		t.Errorf("auth key expiry = %s, want 5m", ts.lastExpiry)
	}
	if ts.lastTag != "tag:sandbox" {
		t.Errorf("auth key tag = %q, want tag:sandbox", ts.lastTag)
	}
	if sb.MachineID != "fly-mach-001" {
		t.Errorf("MachineID = %q, want fly-mach-001", sb.MachineID)
	}
	if sb.TailscaleIP != "100.100.42.42" {
		t.Errorf("TailscaleIP = %q, want 100.100.42.42", sb.TailscaleIP)
	}
	if sb.DNSName != sb.Name+".tailnet.ts.net" {
		t.Errorf("DNSName = %q, want %q", sb.DNSName, sb.Name+".tailnet.ts.net")
	}
	if sb.SSHCommand != "ssh root@"+sb.Name {
		t.Errorf("SSHCommand = %q, want %q", sb.SSHCommand, "ssh root@"+sb.Name)
	}
	if len(fc.destroyedIDs) != 0 {
		t.Errorf("unexpected rollback on healthy Up: %v", fc.destroyedIDs)
	}
}

func TestUpDuplicateNameRejection(t *testing.T) {
	t.Parallel()

	t.Run("existing managed fly machine", func(t *testing.T) {
		t.Parallel()
		ts := &fakeTailscale{}
		fc := &fakeFly{
			machines: []fly.Machine{
				{
					ID:    "m-existing",
					Name:  "tbx-dup",
					State: "started",
					Config: fly.MachineSummaryConfig{
						Metadata: map[string]string{
							fly.MetadataKeyManaged: "true",
							fly.MetadataKeyName:    "tbx-dup",
						},
					},
				},
			},
		}
		orch, err := New(ts, fc)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		_, err = orch.Up(context.Background(), UpOptions{
			Name:  "tbx-dup",
			Image: "ghcr.io/ultran1te/tailbox-sandbox:latest",
		})
		if !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("expected ErrAlreadyExists, got %v", err)
		}
		if ts.authKeyCalls != 0 || len(fc.createdReqs) != 0 {
			t.Errorf("must fail fast before minting key or creating machine (authKeyCalls=%d, created=%d)", ts.authKeyCalls, len(fc.createdReqs))
		}
	})

	t.Run("existing tagged tailscale device", func(t *testing.T) {
		t.Parallel()
		ts := &fakeTailscale{
			devicesFn: func(_ context.Context, _ int) ([]tailscale.Device, error) {
				return []tailscale.Device{
					{
						ID:       "dev-existing",
						Hostname: "tbx-dup2",
						Tags:     []string{"tag:sandbox"},
					},
				}, nil
			},
		}
		fc := &fakeFly{}
		orch, err := New(ts, fc)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		_, err = orch.Up(context.Background(), UpOptions{
			Name:  "tbx-dup2",
			Image: "ghcr.io/ultran1te/tailbox-sandbox:latest",
		})
		if !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("expected ErrAlreadyExists, got %v", err)
		}
		if ts.authKeyCalls != 0 || len(fc.createdReqs) != 0 {
			t.Errorf("must fail fast before minting key or creating machine")
		}
	})
}

func TestUpRollbackOnContextCancelAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("ctx canceled mid-poll calls DestroyMachine with non-canceled context", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		ts := &fakeTailscale{
			devicesFn: func(_ context.Context, call int) ([]tailscale.Device, error) {
				// Call 1 = preflight; Call 3 = second poll tick -> cancel parent ctx!
				if call == 3 {
					cancel()
				}
				return nil, nil
			},
		}
		fc := &fakeFly{}

		orch, err := New(ts, fc, WithPollInterval(5*time.Millisecond), WithReadyTimeout(2*time.Second))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		_, err = orch.Up(ctx, UpOptions{
			Name:  "tbx-cancel",
			Image: "ghcr.io/ultran1te/tailbox-sandbox:latest",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		fc.mu.Lock()
		defer fc.mu.Unlock()
		if fc.destroyCtxHadErr {
			t.Fatal("DestroyMachine received an already-canceled context; expected context.WithoutCancel")
		}
		if !fc.destroyCtxDeadline {
			t.Fatal("DestroyMachine cleanup context should carry a bounded deadline")
		}
		if len(fc.destroyedIDs) != 1 || fc.destroyedIDs[0] != "fly-mach-001" {
			t.Fatalf("expected DestroyMachine(fly-mach-001), got %v", fc.destroyedIDs)
		}
	})

	t.Run("readiness timeout joins rollback failure when DestroyMachine also fails", func(t *testing.T) {
		t.Parallel()

		rollbackBoom := errors.New("fly api unreachable during rollback")
		ts := &fakeTailscale{}
		fc := &fakeFly{destroyErr: rollbackBoom}

		orch, err := New(ts, fc, WithPollInterval(5*time.Millisecond), WithReadyTimeout(25*time.Millisecond))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		_, err = orch.Up(context.Background(), UpOptions{
			Name:  "tbx-timeout",
			Image: "ghcr.io/ultran1te/tailbox-sandbox:latest",
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected context.DeadlineExceeded in joined error, got %v", err)
		}
		if !errors.Is(err, rollbackBoom) {
			t.Errorf("expected rollback error joined via errors.Join, got %v", err)
		}
	})
}

func TestListCorrelationAndDownPartialDriftCleanup(t *testing.T) {
	t.Parallel()

	ts := &fakeTailscale{
		devicesFn: func(_ context.Context, _ int) ([]tailscale.Device, error) {
			return []tailscale.Device{
				{
					ID:        "dev-joined",
					Hostname:  "tbx-joined",
					Name:      "tbx-joined.tailnet.ts.net.",
					Addresses: []string{"100.64.0.10"},
					Tags:      []string{"tag:sandbox"},
				},
				{
					ID:        "dev-orphan",
					Hostname:  "tbx-orphan",
					Name:      "tbx-orphan.tailnet.ts.net.",
					Addresses: []string{"100.64.0.20"},
					Tags:      []string{"tag:sandbox"},
				},
				{
					ID:        "dev-laptop",
					Hostname:  "workstation",
					Name:      "workstation.tailnet.ts.net.",
					Addresses: []string{"100.64.0.99"},
					Tags:      nil, // Personal untagged node — must be ignored!
				},
			}, nil
		},
	}

	fc := &fakeFly{
		machines: []fly.Machine{
			{
				ID:     "m-pending",
				Name:   "tbx-pending",
				State:  "created",
				Region: "ord",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{
						fly.MetadataKeyManaged: "true",
						fly.MetadataKeyName:    "tbx-pending",
					},
				},
			},
			{
				ID:     "m-joined",
				Name:   "tbx-joined",
				State:  "started",
				Region: "iad",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{
						fly.MetadataKeyManaged: "true",
						fly.MetadataKeyName:    "tbx-joined",
					},
				},
			},
			{
				ID:     "m-other-app-worker",
				Name:   "postgres-1",
				State:  "started",
				Region: "iad",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{"role": "db"},
				},
			},
		},
	}

	orch, err := New(ts, fc)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()
	list, err := orch.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("len(list) = %d, want 3 (got %+v)", len(list), list)
	}

	// Sorted deterministically: tbx-joined, tbx-orphan, tbx-pending
	if list[0].Name != "tbx-joined" || list[0].State != "started" || list[0].TailscaleIP != "100.64.0.10" || list[0].DNSName != "tbx-joined.tailnet.ts.net" {
		t.Errorf("unexpected joined sandbox: %+v", list[0])
	}
	if list[1].Name != "tbx-orphan" || list[1].State != "orphan" || list[1].MachineID != "" || list[1].DeviceID != "dev-orphan" {
		t.Errorf("unexpected orphan sandbox: %+v", list[1])
	}
	if list[2].Name != "tbx-pending" || list[2].State != "pending" || list[2].MachineID != "m-pending" || list[2].DeviceID != "" {
		t.Errorf("unexpected pending sandbox: %+v", list[2])
	}

	// Down on non-existent or untagged personal device must return ErrNotFound without deleting workstation!
	if _, err := orch.Down(ctx, "workstation"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Down(workstation) = %v, want ErrNotFound", err)
	}
	if len(ts.deletedIDs) != 0 {
		t.Fatalf("Down(workstation) deleted untagged device: %v", ts.deletedIDs)
	}

	// Down on Tailscale-only orphan cleans up Tailscale device cleanly.
	orphanRes, err := orch.Down(ctx, "tbx-orphan")
	if err != nil {
		t.Fatalf("Down(tbx-orphan): %v", err)
	}
	if len(orphanRes.DestroyedMachineIDs) != 0 || len(orphanRes.DeletedDeviceIDs) != 1 || orphanRes.DeletedDeviceIDs[0] != "dev-orphan" {
		t.Errorf("unexpected orphan DownResult: %+v", orphanRes)
	}

	// Down on Fly-only pending machine cleans up Fly machine cleanly.
	pendingRes, err := orch.Down(ctx, "tbx-pending")
	if err != nil {
		t.Fatalf("Down(tbx-pending): %v", err)
	}
	if len(pendingRes.DestroyedMachineIDs) != 1 || pendingRes.DestroyedMachineIDs[0] != "m-pending" || len(pendingRes.DeletedDeviceIDs) != 0 {
		t.Errorf("unexpected pending DownResult: %+v", pendingRes)
	}

	// Down on fully joined sandbox cleans up both!
	joinedRes, err := orch.Down(ctx, "tbx-joined")
	if err != nil {
		t.Fatalf("Down(tbx-joined): %v", err)
	}
	if len(joinedRes.DestroyedMachineIDs) != 1 || joinedRes.DestroyedMachineIDs[0] != "m-joined" {
		t.Errorf("unexpected DestroyedMachineIDs: %+v", joinedRes)
	}
	if len(joinedRes.DeletedDeviceIDs) != 1 || joinedRes.DeletedDeviceIDs[0] != "dev-joined" {
		t.Errorf("unexpected DeletedDeviceIDs: %+v", joinedRes)
	}
}

func TestResolveDownManyAndDownAll(t *testing.T) {
	t.Parallel()

	ts := &fakeTailscale{
		devicesFn: func(_ context.Context, _ int) ([]tailscale.Device, error) {
			return []tailscale.Device{
				{
					ID:        "dev-alpha",
					Hostname:  "tbx-alpha",
					Name:      "tbx-alpha.tailnet.ts.net.",
					Addresses: []string{"100.88.1.1"},
					Tags:      []string{"tag:sandbox"},
				},
				{
					ID:        "dev-gamma",
					Hostname:  "tbx-gamma",
					Name:      "tbx-gamma.tailnet.ts.net.",
					Addresses: []string{"100.88.1.3"},
					Tags:      []string{"tag:sandbox"},
				},
				{
					ID:        "dev-laptop",
					Hostname:  "personal-laptop",
					Addresses: []string{"100.88.9.9"},
					Tags:      nil,
				},
			}, nil
		},
	}

	fc := &fakeFly{
		machines: []fly.Machine{
			{
				ID:     "m-alpha",
				Name:   "tbx-alpha",
				State:  "started",
				Region: "iad",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{
						fly.MetadataKeyManaged: "true",
						fly.MetadataKeyName:    "tbx-alpha",
					},
				},
			},
			{
				ID:     "m-beta",
				Name:   "tbx-beta",
				State:  "created",
				Region: "ord",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{
						fly.MetadataKeyManaged: "true",
						fly.MetadataKeyName:    "tbx-beta",
					},
				},
			},
			{
				ID:     "m-unmanaged",
				Name:   "redis",
				State:  "started",
				Region: "iad",
				Config: fly.MachineSummaryConfig{
					Metadata: map[string]string{"role": "cache"},
				},
			},
		},
	}

	orch, err := New(ts, fc)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()

	// Resolve active joined sandbox.
	sb, err := orch.Resolve(ctx, "tbx-alpha")
	if err != nil {
		t.Fatalf("Resolve(tbx-alpha): %v", err)
	}
	if sb.TailscaleIP != "100.88.1.1" {
		t.Errorf("TailscaleIP = %q, want 100.88.1.1", sb.TailscaleIP)
	}

	// Resolve pending sandbox without IPv4 must fail clearly.
	if _, err := orch.Resolve(ctx, "tbx-beta"); err == nil {
		t.Fatal("Resolve(tbx-beta) expected error for pending sandbox without Tailscale IP")
	}

	// Resolve missing sandbox returns ErrNotFound.
	if _, err := orch.Resolve(ctx, "tbx-missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Resolve(tbx-missing) = %v, want ErrNotFound", err)
	}

	// DownMany deduplicates names, reports progress, and still cleans valid targets when one is missing.
	var events []DownEvent
	manyRes, err := orch.DownMany(ctx, []string{"tbx-alpha", "tbx-missing", "tbx-alpha"}, func(ev DownEvent) {
		events = append(events, ev)
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("DownMany expected joined ErrNotFound for tbx-missing, got %v", err)
	}
	if len(manyRes) != 1 || manyRes[0].Name != "tbx-alpha" {
		t.Fatalf("unexpected DownMany results: %+v", manyRes)
	}
	if len(events) != 4 {
		t.Errorf("expected 4 events (start+done for 2 unique names), got %d", len(events))
	}

	// Reset tracking and test DownAll cleans up tbx-alpha, tbx-beta, and tbx-gamma while ignoring unmanaged/personal.
	fc.destroyedIDs = nil
	ts.deletedIDs = nil

	allRes, err := orch.DownAll(ctx, nil)
	if err != nil {
		t.Fatalf("DownAll: %v", err)
	}
	if len(allRes) != 3 {
		t.Fatalf("len(allRes) = %d, want 3 (got %+v)", len(allRes), allRes)
	}
	if len(fc.destroyedIDs) != 2 {
		t.Errorf("destroyedIDs = %v, want [m-alpha m-beta]", fc.destroyedIDs)
	}
	if len(ts.deletedIDs) != 2 {
		t.Errorf("deletedIDs = %v, want [dev-alpha dev-gamma]", ts.deletedIDs)
	}
}
