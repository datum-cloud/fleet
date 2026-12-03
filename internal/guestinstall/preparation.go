package guestinstall

import (
	"bytes"
	"context"
	"errors"
	"io"

	"go.datum.net/fleet/internal/diskpreparation"
)

// DiskObservation is a current whole-device observation. DeviceID must identify
// the kernel device (not a path alias). Inactive includes mounts, swap, holders,
// RAID and device-mapper users, including all descendants.
type DiskObservation struct {
	Path, DeviceID, Serial, WWN, Model string
	CapacityBytes                      int64
	WholeDevice, Inactive              bool
}

// PreparationDisk binds I/O and observations to one opened device, never a path
// re-opened for each write. Flush must flush the device cache and invalidate the
// read cache so subsequent reads verify media rather than cached write buffers.
type PreparationDisk interface {
	io.ReaderAt
	io.WriterAt
	Observe(context.Context) (DiskObservation, error)
	Flush(context.Context) error
	Close() error
}

// PreparationDevices is an explicit, qualified backend dependency. No default
// host implementation is supplied. Open must bind to the observed kernel device
// without following a substituted path. Missing backend fails before effects.
type PreparationDevices interface {
	Inspect(context.Context, string) (DiskObservation, error)
	Open(context.Context, DiskObservation) (PreparationDisk, error)
}

func matchesTarget(t diskpreparation.Target, o DiskObservation) bool {
	return o.Path != "" && o.DeviceID != "" && o.WholeDevice && o.Inactive && o.CapacityBytes == t.CapacityBytes && o.Model == t.Model && (t.Serial == "" || t.Serial == o.Serial) && (t.WWN == "" || t.WWN == o.WWN)
}
func (i Installer) preflightPreparation(ctx context.Context, p *diskpreparation.Plan) ([]DiskObservation, error) {
	if p == nil {
		return nil, nil
	}
	if i.Preparation == nil {
		return nil, errors.New("qualified disk preparation backend required")
	}
	out := make([]DiskObservation, len(p.Targets))
	seen := map[string]bool{}
	for n, t := range p.Targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		o, err := i.Preparation.Inspect(ctx, t.ByID)
		if err != nil {
			return nil, err
		}
		path, err := i.ResolveDisk(t.ByID)
		if err != nil || path != o.Path || !matchesTarget(t, o) || seen[o.DeviceID] || seen[o.Path] {
			return nil, errors.New("disk preparation identity, activity or alias mismatch")
		}
		seen[o.DeviceID] = true
		seen[o.Path] = true
		out[n] = o
	}
	return out, nil
}
func (i Installer) recheckPreparation(ctx context.Context, t diskpreparation.Target, want DiskObservation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := i.ResolveDisk(t.ByID)
	if err != nil || path != want.Path {
		return errors.New("disk preparation mapping changed")
	}
	current, err := i.Preparation.Inspect(ctx, t.ByID)
	if err != nil {
		return err
	}
	if current != want || !matchesTarget(t, current) {
		return errors.New("disk preparation observation changed")
	}
	return nil
}
func (i Installer) prepareOne(ctx context.Context, t diskpreparation.Target, want DiskObservation) (err error) {
	if err = i.recheckPreparation(ctx, t, want); err != nil {
		return err
	}
	disk, err := i.Preparation.Open(ctx, want)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, disk.Close()) }()
	check := func() error {
		if err := i.recheckPreparation(ctx, t, want); err != nil {
			return err
		}
		current, err := disk.Observe(ctx)
		if err != nil {
			return err
		}
		if current != want {
			return errors.New("opened disk changed")
		}
		return nil
	}
	if err = check(); err != nil {
		return err
	}
	zero := make([]byte, 1<<20)
	for offset := int64(0); offset < t.CapacityBytes; {
		if err = ctx.Err(); err != nil {
			return err
		}
		length := min(int64(len(zero)), t.CapacityBytes-offset)
		n, e := disk.WriteAt(zero[:length], offset)
		if e != nil {
			return e
		}
		if int64(n) != length {
			return io.ErrShortWrite
		}
		offset += length
	}
	if err = check(); err != nil {
		return err
	}
	if err = disk.Flush(ctx); err != nil {
		return err
	}
	if err = check(); err != nil {
		return err
	}
	read := make([]byte, len(zero))
	for offset := int64(0); offset < t.CapacityBytes; {
		if err = ctx.Err(); err != nil {
			return err
		}
		length := min(int64(len(read)), t.CapacityBytes-offset)
		n, e := disk.ReadAt(read[:length], offset)
		if e != nil {
			return e
		}
		if int64(n) != length {
			return io.ErrUnexpectedEOF
		}
		if !bytes.Equal(read[:length], zero[:length]) {
			return errors.New("full disk readback mismatch")
		}
		offset += length
	}
	return check()
}
func (i Installer) prepareDisks(ctx context.Context, p *diskpreparation.Plan, observations []DiskObservation) ([]diskpreparation.Completion, error) {
	if p == nil {
		return nil, nil
	}
	if len(observations) != len(p.Targets) {
		return nil, errors.New("missing disk preflight")
	}
	for n, t := range p.Targets {
		if err := i.prepareOne(ctx, t, observations[n]); err != nil {
			return nil, err
		}
	}
	return p.Completions(), nil
}
