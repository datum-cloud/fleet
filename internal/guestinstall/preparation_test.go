package guestinstall

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.datum.net/fleet/internal/diskpreparation"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
)

type mockPreparation struct {
	observations map[string]DiskObservation
	writes       map[string]int64
	reads        map[string]int64
	inspects     int
	observes     int
	opens        int
	closed       int
	mode         string
	flushed      map[string]bool
	afterWrite   func()
}

func (m *mockPreparation) Inspect(_ context.Context, path string) (DiskObservation, error) {
	m.inspects++
	o, ok := m.observations[path]
	if !ok {
		return o, errors.New("missing")
	}
	return o, nil
}
func (m *mockPreparation) Open(_ context.Context, o DiskObservation) (PreparationDisk, error) {
	m.opens++
	return &mockPreparationDisk{m, o}, nil
}

type mockPreparationDisk struct {
	m *mockPreparation
	o DiskObservation
}

func (d *mockPreparationDisk) Observe(context.Context) (DiskObservation, error) {
	d.m.observes++
	return d.o, nil
}
func (d *mockPreparationDisk) Close() error {
	d.m.closed++
	if d.m.mode == "close" {
		return errors.New("close")
	}
	return nil
}
func (d *mockPreparationDisk) Flush(context.Context) error {
	if d.m.mode == "flush" {
		return errors.New("flush")
	}
	d.m.flushed[d.o.DeviceID] = true
	return nil
}
func (d *mockPreparationDisk) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > d.o.CapacityBytes {
		panic("out of bounds")
	}
	d.m.writes[d.o.DeviceID] += int64(len(p))
	if d.m.afterWrite != nil {
		d.m.afterWrite()
	}
	if d.m.mode == "short write" {
		return len(p) - 1, nil
	}
	return len(p), nil
}
func (d *mockPreparationDisk) ReadAt(p []byte, off int64) (int, error) {
	if !d.m.flushed[d.o.DeviceID] || off < 0 || off+int64(len(p)) > d.o.CapacityBytes {
		panic("unflushed or out of bounds")
	}
	if d.m.mode == "read error" {
		return 0, io.ErrUnexpectedEOF
	}
	clear(p)
	if d.m.mode == "corruption" {
		p[0] = 1
	}
	d.m.reads[d.o.DeviceID] += int64(len(p))
	return len(p), nil
}
func preparationFixture() (Installer, *diskpreparation.Plan, *mockPreparation) {
	p := &diskpreparation.Plan{Targets: []diskpreparation.Target{
		{LogicalTarget: "boot", Role: "Install", ByID: "/dev/disk/by-id/kingston-a", Serial: "a", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method},
		{LogicalTarget: "unused", Role: "EraseOnly", ByID: "/dev/disk/by-id/kingston-b", Serial: "b", Model: "Kingston", CapacityBytes: 4 << 30, Method: diskpreparation.Method},
	}}
	m := &mockPreparation{observations: map[string]DiskObservation{}, writes: map[string]int64{}, reads: map[string]int64{}, flushed: map[string]bool{}}
	for n, t := range p.Targets {
		m.observations[t.ByID] = DiskObservation{Path: []string{"/dev/sda", "/dev/sdb"}[n], DeviceID: t.Serial, Serial: t.Serial, Model: t.Model, CapacityBytes: t.CapacityBytes, WholeDevice: true, Inactive: true}
	}
	for _, id := range []string{"samsung-c", "samsung-d", "samsung-e", "samsung-f"} {
		m.observations["/dev/disk/by-id/"+id] = DiskObservation{Path: "/dev/" + id, DeviceID: id, Model: "Samsung", WholeDevice: true, Inactive: true, CapacityBytes: 4 << 30}
	}
	i := Installer{Preparation: m, AuthorizeExecution: func(context.Context) error { return nil }, ResolveDisk: func(path string) (string, error) { o, e := m.Inspect(context.Background(), path); return o.Path, e }}
	return i, p, m
}
func TestPreparationAllTargetsPreflightBeforeWrites(t *testing.T) {
	for _, mode := range []string{"missing", "busy", "alias", "Samsung substitution", "capacity", "partition"} {
		t.Run(mode, func(t *testing.T) {
			i, p, m := preparationFixture()
			key := p.Targets[1].ByID
			o := m.observations[key]
			switch mode {
			case "missing":
				delete(m.observations, key)
			case "busy":
				o.Inactive = false
			case "alias":
				o.DeviceID = "a"
			case "Samsung substitution":
				o.Model = "Samsung"
			case "capacity":
				o.CapacityBytes++
			case "partition":
				o.WholeDevice = false
			}
			if mode != "missing" {
				m.observations[key] = o
			}
			if _, e := i.preflightPreparation(context.Background(), p); e == nil {
				t.Fatal("accepted unsafe plan")
			}
			if m.opens != 0 || len(m.writes) != 0 {
				t.Fatal("effects before all target preflight")
			}
		})
	}
}
func TestPreparationCompletionAndFailures(t *testing.T) {
	for _, mode := range []string{"success", "short write", "read error", "corruption", "flush", "close", "substitution", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			i, p, m := preparationFixture()
			for n := range p.Targets {
				p.Targets[n].CapacityBytes = (1 << 20) + 512
				o := m.observations[p.Targets[n].ByID]
				o.CapacityBytes = p.Targets[n].CapacityBytes
				m.observations[p.Targets[n].ByID] = o
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			observations, e := i.preflightPreparation(ctx, p)
			if e != nil {
				t.Fatal(e)
			}
			m.mode = mode
			if mode == "substitution" {
				o := m.observations[p.Targets[1].ByID]
				o.Serial = "replacement"
				m.observations[p.Targets[1].ByID] = o
			}
			if mode == "cancel" {
				cancel()
			}
			evidence, e := i.prepareDisks(ctx, p, observations)
			if mode == "success" {
				if e != nil || len(evidence) != 2 {
					t.Fatalf("%v %v", evidence, e)
				}
				for _, id := range []string{"a", "b"} {
					if m.writes[id] != (1<<20)+512 || m.reads[id] != (1<<20)+512 {
						t.Fatal("not full range")
					}
				}
			} else {
				if e == nil || evidence != nil {
					t.Fatal("uncertainty became completion")
				}
				if m.writes["b"] != 0 {
					t.Fatal("wrote second drive after failure")
				}
			}
			for id := range m.writes {
				if id != "a" && id != "b" {
					t.Fatal("wrote outside allowlist")
				}
			}
		})
	}
}

func TestGuardedFormattingStopsOnLocalSafetyFailure(t *testing.T) {
	for stop := 1; stop <= 4; stop++ {
		guards, commands := 0, 0
		actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) { commands++; return nil, nil }}
		err := actions.PrepareDiskGuarded(context.Background(), DiskLayout{Disk: "/dev/sda", ESP: "/dev/sda2", Root: "/dev/sda3"}, func() error {
			guards++
			if guards == stop {
				return errors.New("disk identity changed")
			}
			return nil
		})
		if err == nil || commands != stop-1 {
			t.Fatalf("commands continued after local safety failure: %d %d %v", stop, commands, err)
		}
	}
}

func TestInstallationPreparationFailureStopsEffects(t *testing.T) {
	for _, mode := range []string{"initial refusal", "missing backend", "missing second", "busy second", "short write", "cancel after chunk", "substitute after chunk"} {
		t.Run(mode, func(t *testing.T) {
			installer, plan, devices := preparationFixture()
			document, _ := fixture(t)
			artifact := archive(t)
			digest, err := digestFile(artifact)
			if err != nil {
				t.Fatal(err)
			}
			document.Config.Disk = plan.Targets[0].ByID
			document.Config.ImageDigest = digest
			document.Config.DiskPreparation = plan
			document.Expected.Disk = document.Config.Disk
			document.Expected.ImageDigest = digest
			document.Expected.PreparationEvidenceDigest = v2.PreparationEvidenceDigest(plan.Completions())
			canonical, err := document.Config.Canonical()
			if err != nil {
				t.Fatal(err)
			}
			document.Expected.ConfigDigest = v2.Hash(canonical)
			if err := document.Config.Validate(document.Expected); err != nil {
				t.Fatal(err)
			}
			installer.SysNet = temporary(t)
			for _, link := range document.Config.Network.PhysicalLinks {
				if err := os.MkdirAll(filepath.Join(installer.SysNet, link.Name, "device"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			installer.Exec = func(_ context.Context, _ []byte, name string, arguments ...string) ([]byte, error) {
				switch name {
				case "ethtool":
					for _, link := range document.Config.Network.PhysicalLinks {
						if arguments[1] == link.Name {
							return []byte("Permanent address: " + link.PermanentMAC), nil
						}
					}
				case "lsblk":
					return []byte(`{"blockdevices":[{"path":"/dev/sda","type":"disk","mountpoints":[null]}]}`), nil
				case "blockdev":
					if arguments[0] == "--getsize64" {
						return []byte("4294967296"), nil
					}
				}
				t.Fatalf("preparation failure reached effect command %s", name)
				return nil, nil
			}
			installer.Actions = debianActions{exec: installer.Exec}
			installer.Enroll = func(context.Context, []byte) error {
				t.Fatal("failed preparation enrolled")
				return nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "initial refusal":
				installer.AuthorizeExecution = func(context.Context) error { return errors.New("not admitted") }
			case "missing backend":
				installer.Preparation = nil
			case "missing second":
				delete(devices.observations, plan.Targets[1].ByID)
			case "busy second":
				observation := devices.observations[plan.Targets[1].ByID]
				observation.Inactive = false
				devices.observations[plan.Targets[1].ByID] = observation
			case "short write":
				devices.mode = mode
			case "cancel after chunk":
				devices.afterWrite = cancel
			case "substitute after chunk":
				devices.afterWrite = func() {
					observation := devices.observations[plan.Targets[0].ByID]
					observation.DeviceID = "replacement"
					devices.observations[plan.Targets[0].ByID] = observation
				}
			}
			if err := installer.Install(ctx, document, artifact, filepath.Join(temporary(t), "target")); err == nil {
				t.Fatal("failed preparation completed installation")
			}
			wantWrites := int64(0)
			if mode == "short write" || mode == "cancel after chunk" {
				wantWrites = 1 << 20
			}
			if mode == "substitute after chunk" {
				wantWrites = plan.Targets[0].CapacityBytes
			}
			if devices.writes["a"] != wantWrites || devices.writes["b"] != 0 || devices.opens != devices.closed {
				t.Fatalf("unexpected write/cleanup state: %+v", devices)
			}
		})
	}
}

func TestInactiveDiskRequestsPartitionTree(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		installer := Installer{Exec: func(_ context.Context, _ []byte, name string, arguments ...string) ([]byte, error) {
			if name == "blockdev" {
				return []byte("4294967296"), nil
			}
			if name != "lsblk" || !slices.Contains(arguments, "--tree") {
				t.Fatalf("missing explicit tree request: %s %v", name, arguments)
			}
			mounts := "null"
			if mounted {
				mounts = `"/target"`
			}
			return []byte(`{"blockdevices":[{"path":"/dev/sda","type":"disk","mountpoints":[null],"children":[{"path":"/dev/sda3","type":"part","mountpoints":[` + mounts + `]}]}]}`), nil
		}}
		if err := installer.validateInactiveDisk(context.Background(), "/dev/sda"); (err != nil) != mounted {
			t.Fatalf("mounted=%t err=%v", mounted, err)
		}
	}
}

func TestPreparationChecksAreBoundedByStages(t *testing.T) {
	for _, chunks := range []int64{2, 32} {
		i, plan, devices := preparationFixture()
		i.AuthorizeExecution = func(context.Context) error { t.Fatal("disk guard requested remote authorization"); return nil }
		for n := range plan.Targets {
			plan.Targets[n].CapacityBytes = chunks << 20
			observation := devices.observations[plan.Targets[n].ByID]
			observation.CapacityBytes = plan.Targets[n].CapacityBytes
			devices.observations[plan.Targets[n].ByID] = observation
		}
		observations, err := i.preflightPreparation(context.Background(), plan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := i.prepareDisks(context.Background(), plan, observations); err != nil {
			t.Fatal(err)
		}
		if devices.inspects != 24 || devices.observes != 8 {
			t.Fatalf("chunk-dependent checks: inspections=%d observations=%d", devices.inspects, devices.observes)
		}
		actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) { return nil, nil }}
		layout, err := diskLayout(observations[0].Path)
		if err != nil {
			t.Fatal(err)
		}
		if err := actions.PrepareDiskGuarded(context.Background(), layout, func() error { return i.recheckPreparation(context.Background(), plan.Targets[0], observations[0]) }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFormattingRefusesChangedLocalDisk(t *testing.T) {
	for _, mode := range []string{"identity", "mapping", "busy"} {
		for stop := 1; stop <= 3; stop++ {
			i, plan, devices := preparationFixture()
			i.AuthorizeExecution = func(context.Context) error { t.Fatal("formatting reauthorized execution"); return nil }
			observations, err := i.preflightPreparation(context.Background(), plan)
			if err != nil {
				t.Fatal(err)
			}
			commands := 0
			actions := debianActions{exec: func(context.Context, []byte, string, ...string) ([]byte, error) {
				commands++
				if commands == stop {
					observation := devices.observations[plan.Targets[0].ByID]
					switch mode {
					case "identity":
						observation.DeviceID = "replacement"
					case "mapping":
						observation.Path = "/dev/replacement"
					case "busy":
						observation.Inactive = false
					}
					devices.observations[plan.Targets[0].ByID] = observation
				}
				return nil, nil
			}}
			layout, err := diskLayout(observations[0].Path)
			if err != nil {
				t.Fatal(err)
			}
			err = actions.PrepareDiskGuarded(context.Background(), layout, func() error {
				return i.recheckPreparation(context.Background(), plan.Targets[0], observations[0])
			})
			if err == nil || commands != stop {
				t.Fatalf("%s at %d: commands=%d err=%v", mode, stop, commands, err)
			}
		}
	}
}
