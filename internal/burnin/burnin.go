// Package burnin is fleet-burnin, the workload the network-booted burn-in
// runs on a server. It fetches its config, proves it runs on the admitted
// server with every CPU available to it, loads every CPU while writing and
// verifying memory for the configured time, posts one verdict and powers
// the server off. The config is not single use: the endpoint serves it
// again to the same capability from the same address until the image posts
// its first status, so a fetch whose answer was lost is sent again.
//
// It stores nothing and opens no block device: it reads four files and
// lists one directory under /proc and /sys, and everything else it touches
// is anonymous memory and the boot endpoint. It refuses to run when the
// kernel lists any block device at all. A run that cannot finish honestly
// posts no verdict, so its outcome stays unknown rather than failed or
// passed.
package burnin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// Codes the workload posts. The first group refuses a run with a failed
// status before the workload starts; CodeMemoryMismatch is the one code of a
// failed verdict.
const (
	CodeTrustMismatch   = httpsboot.BurnInCodeTrustMismatch
	CodeSysfsUnreadable = httpsboot.BurnInCodeSysfsUnreadable
	CodeDiskVisible     = httpsboot.BurnInCodeDiskVisible
	CodeSystemUUID      = httpsboot.BurnInCodeSystemUUID
	CodeWrongServer     = httpsboot.BurnInCodeWrongServer
	CodeCPUAffinity     = httpsboot.BurnInCodeCPUAffinity
	CodeMeminfo         = httpsboot.BurnInCodeMeminfo
	CodeUnmappable      = httpsboot.BurnInCodeUnmappable
	CodeCPUPinFailed    = httpsboot.BurnInCodeCPUPinFailed
	CodeNoMemory        = httpsboot.BurnInCodeNoMemory

	CodeMemoryMismatch = httpsboot.BurnInCodeMemoryMismatch
)

const (
	statusAttempts = 5
	retryPause     = 3 * time.Second
	requestTimeout = 15 * time.Second
)

var (
	// ErrWindowGone means the endpoint answered 404 or 409: the window
	// closed, expired or was lost in a restart, or it already holds a final
	// state. The server is powered off at once.
	ErrWindowGone = errors.New("the endpoint no longer takes this run")
	// ErrSelfDeadline means the run outlived its duration by
	// httpsboot.BurnInSelfDeadlineMargin.
	ErrSelfDeadline = errors.New("the run passed its self-deadline")
	// ErrWorkerDied means a CPU's worker ended without a result. No verdict
	// is posted.
	ErrWorkerDied = errors.New("a worker ended without a result")
)

// Machine is every effect on the server other than reads of /proc and /sys
// and requests to the endpoint.
type Machine interface {
	// Affinity lists the CPUs this process may run on.
	Affinity() ([]int, error)
	// Allocate maps size bytes of anonymous memory outside the Go heap.
	Allocate(size int64) (memory []byte, release func(), err error)
	// Pin binds the calling thread to cpu alone.
	Pin(cpu int) error
	// PowerOff powers the server off at once.
	PowerOff() error
}

// Runner runs one burn-in.
type Runner struct {
	// Sys reads /sys and /proc, rooted at the host's /.
	Sys     fs.FS
	Machine Machine
	// BootRoot is the boot root baked into the image, the only trust for
	// the endpoint.
	BootRoot []byte
	// Dial, when set, dials every connection.
	Dial DialFunc
	Log  io.Writer
	// Now reads a monotonic clock and Sleep waits on it; nil uses the
	// system's.
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error

	// tamper, in tests, runs on a worker's memory after each write.
	tamper func(cpu int, pass int64, memory []byte)
	off    sync.Once
	offErr error
}

func (r *Runner) logf(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, "fleet-burnin: "+format+"\n", args...)
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *Runner) powerOff() error {
	r.off.Do(func() { r.offErr = r.Machine.PowerOff() })
	return r.offErr
}

// refusal is a run refused before the workload started, with the code its
// failed status carries.
type refusal struct {
	code string
	err  error
}

func (e *refusal) Error() string { return e.code + ": " + e.err.Error() }
func (e *refusal) Unwrap() error { return e.err }

func refuse(code string, err error) error { return &refusal{code: code, err: err} }

// Run runs the burn-in the kernel command line names and powers the server
// off, whatever the outcome. It returns only when the power-off did not take
// the process with it: with the run's error, or nil for a posted verdict.
func (r *Runner) Run(ctx context.Context, cmdline string) error {
	err := r.run(ctx, cmdline)
	if err != nil {
		r.logf("stopped: %v", err)
	}
	r.logf("powering off")
	return errors.Join(err, r.powerOff())
}

func (r *Runner) run(ctx context.Context, cmdline string) error {
	configURL, _, err := httpsboot.ParseCmdline(cmdline)
	if err != nil {
		return err
	}
	client, err := endpointClient(r.BootRoot, r.Dial)
	if err != nil {
		return fmt.Errorf("the baked boot root: %w", err)
	}
	endpoint := &endpoint{runner: r, client: client}
	config, err := endpoint.fetchConfig(ctx, configURL)
	if err != nil {
		return err
	}
	endpoint.config = config
	r.logf("operation %s: started, %d seconds", config.Operation, config.DurationSeconds)
	if err := endpoint.postStatus(ctx, httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}, statusAttempts); err != nil {
		return err
	}
	uuid, cpus, regions, release, err := r.prepare(config)
	defer release()
	if err != nil {
		return endpoint.refused(ctx, err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	workers := r.start(runCtx, cpus, regions, config.Duration())
	if err := workers.pinned(); err != nil {
		return endpoint.refused(ctx, refuse(CodeCPUPinFailed, err))
	}
	if err := endpoint.postStatus(ctx, httpsboot.InstallerStatus{State: httpsboot.BurnInRunning}, statusAttempts); err != nil {
		return err
	}
	began := r.now()
	workers.release(began)
	r.logf("running on %d CPUs, %d bytes each", len(cpus), len(regions[0]))

	stopped := make(chan error, 1)
	heartbeats, stopHeartbeats := context.WithCancel(runCtx)
	var beating sync.WaitGroup
	beating.Add(1)
	go func() {
		defer beating.Done()
		if err := endpoint.heartbeat(heartbeats, began); err != nil {
			stopped <- err
			r.logf("stopped: %v; powering off", err)
			r.powerOff()
			cancel()
		}
	}()
	results := workers.wait()
	stopHeartbeats()
	beating.Wait()
	select {
	case err := <-stopped:
		return err
	default:
	}

	report := httpsboot.BurnInReport{Token: config.Report.Token, Result: httpsboot.BurnInPassed, SystemUUID: uuid, CPUs: len(cpus), TestedBytes: int64(len(cpus)) * int64(len(regions[0]))}
	for n, result := range results {
		switch {
		case !result.finished:
			return fmt.Errorf("%w: CPU %d", ErrWorkerDied, cpus[n])
		case !result.intact:
			r.logf("CPU %d read back other bytes than it wrote", cpus[n])
			report.Result, report.Code = httpsboot.BurnInFailed, CodeMemoryMismatch
		}
		if n == 0 || result.passes < report.Passes {
			report.Passes = result.passes
		}
	}
	r.logf("operation %s: %s after %d passes", config.Operation, report.Result, report.Passes)
	return endpoint.postReport(ctx, report)
}

// prepare runs the checks that refuse a run and maps each CPU's memory. The
// release it returns is never nil.
func (r *Runner) prepare(config httpsboot.BurnInConfig) (uuid string, cpus []int, regions [][]byte, release func(), err error) {
	var releases []func()
	release = func() {
		for _, each := range releases {
			each()
		}
	}
	if err := sameRoot(r.BootRoot, config.TrustPEM); err != nil {
		return "", nil, nil, release, refuse(CodeTrustMismatch, err)
	}
	if err := noBlockDevice(r.Sys); err != nil {
		code := CodeSysfsUnreadable
		if errors.Is(err, errBlockDevice) {
			code = CodeDiskVisible
		}
		return "", nil, nil, release, refuse(code, err)
	}
	r.logf("the kernel lists no block device")
	if uuid, err = systemUUID(r.Sys); err != nil {
		return "", nil, nil, release, refuse(CodeSystemUUID, err)
	}
	if uuid != config.SystemUUID {
		return "", nil, nil, release, refuse(CodeWrongServer, fmt.Errorf("this server is %s, not %s", uuid, config.SystemUUID))
	}
	if cpus, err = onlineCPUs(r.Sys); err != nil {
		return "", nil, nil, release, refuse(CodeCPUAffinity, err)
	}
	allowed, err := r.Machine.Affinity()
	if err != nil {
		return "", nil, nil, release, refuse(CodeCPUAffinity, err)
	}
	for _, cpu := range cpus {
		if !slices.Contains(allowed, cpu) {
			return "", nil, nil, release, refuse(CodeCPUAffinity, fmt.Errorf("online CPU %d is outside the affinity set", cpu))
		}
	}
	available, err := memAvailable(r.Sys)
	if err != nil {
		return "", nil, nil, release, refuse(CodeMeminfo, err)
	}
	blocks := available / (2 * httpsboot.BurnInBlockBytes * int64(len(cpus)))
	if blocks < 1 {
		return "", nil, nil, release, refuse(CodeNoMemory, fmt.Errorf("%d available bytes leave no block for each of %d CPUs", available, len(cpus)))
	}
	for range cpus {
		memory, free, err := r.Machine.Allocate(blocks * httpsboot.BurnInBlockBytes)
		if err != nil {
			return "", nil, nil, release, refuse(CodeUnmappable, err)
		}
		releases = append(releases, free)
		regions = append(regions, memory)
	}
	return uuid, cpus, regions, release, nil
}

type result struct {
	passes   int64
	intact   bool
	finished bool
}

type workers struct {
	ready   chan error
	began   chan time.Time
	results []chan result
}

// start runs one worker per CPU, each on its own OS thread. A worker pins
// its thread, reports whether that worked, and waits for release before it
// touches its memory.
func (r *Runner) start(ctx context.Context, cpus []int, regions [][]byte, duration time.Duration) *workers {
	w := &workers{ready: make(chan error, len(cpus)), began: make(chan time.Time)}
	for n, cpu := range cpus {
		done := make(chan result, 1)
		w.results = append(w.results, done)
		go func() {
			runtime.LockOSThread()
			var outcome result
			defer func() {
				if recover() != nil {
					outcome = result{}
				}
				done <- outcome
			}()
			err := r.Machine.Pin(cpu)
			w.ready <- err
			if err != nil {
				return
			}
			var began time.Time
			select {
			case <-ctx.Done():
				return
			case began = <-w.began:
			}
			var tamper func(int64, []byte)
			if r.tamper != nil {
				tamper = func(pass int64, memory []byte) { r.tamper(cpu, pass, memory) }
			}
			outcome = exercise(regions[n], func() bool { return r.now().Sub(began) >= duration }, func() bool { return ctx.Err() != nil }, tamper)
		}()
	}
	return w
}

// pinned waits until every worker has pinned its thread.
func (w *workers) pinned() error {
	var failed error
	for range w.results {
		if err := <-w.ready; err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}

func (w *workers) release(began time.Time) {
	for range w.results {
		w.began <- began
	}
}

func (w *workers) wait() []result {
	results := make([]result, len(w.results))
	for n, done := range w.results {
		results[n] = <-done
	}
	return results
}

// sameRoot refuses unless the config's trust root is the boot root baked
// into the image.
func sameRoot(baked []byte, configured string) error {
	want, err := httpsboot.Root(baked)
	if err != nil {
		return err
	}
	got, err := httpsboot.Root([]byte(configured))
	if err != nil {
		return err
	}
	if !bytes.Equal(want.Raw, got.Raw) {
		return errors.New("the config's trustPEM is not the boot root baked into the image")
	}
	return nil
}

func readTrimmed(sys fs.FS, name string) (string, error) {
	data, err := fs.ReadFile(sys, name)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

var errBlockDevice = errors.New("the kernel lists block devices")

// noBlockDevice fails with errBlockDevice when /sys/block has any entry.
// Every entry counts, loop, ram, zram, dm, md and nbd devices included: the
// image ships none of their drivers, so one that appears means the image is
// not what was built. A kernel with loop or brd built in lists loop0 or
// ram0 at boot and is refused on every run.
//
// It fails with another error when it cannot tell: sysfs is not mounted,
// which it knows by /sys/class being absent, or the listing does not read.
// Only with sysfs mounted does a missing /sys/block mean a kernel without a
// block layer.
func noBlockDevice(sys fs.FS) error {
	if class, err := fs.Stat(sys, "sys/class"); err != nil || !class.IsDir() {
		return errors.New("sysfs is not mounted: /sys/class is not a directory")
	}
	entries, err := fs.ReadDir(sys, "sys/block")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) == 0:
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return fmt.Errorf("%w: %s", errBlockDevice, strings.Join(names, " "))
}

// systemUUID reads DMI's product UUID in lowercase.
func systemUUID(sys fs.FS) (string, error) {
	value, err := readTrimmed(sys, "sys/class/dmi/id/product_uuid")
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("product_uuid is empty")
	}
	return strings.ToLower(value), nil
}

// memAvailable reads MemAvailable from /proc/meminfo in bytes.
func memAvailable(sys fs.FS) (int64, error) {
	data, err := fs.ReadFile(sys, "proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemAvailable:" && fields[2] == "kB" {
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return kb * 1024, nil
		}
	}
	return 0, errors.New("no MemAvailable in /proc/meminfo")
}

// onlineCPUs reads the kernel's list of online CPUs, such as "0-3,8-11".
func onlineCPUs(sys fs.FS) ([]int, error) {
	value, err := readTrimmed(sys, "sys/devices/system/cpu/online")
	if err != nil {
		return nil, err
	}
	var cpus []int
	for _, part := range strings.Split(value, ",") {
		low, high, ranged := strings.Cut(part, "-")
		first, err := strconv.Atoi(low)
		last := first
		if err == nil && ranged {
			last, err = strconv.Atoi(high)
		}
		if err != nil || first < 0 || last < first || last >= httpsboot.MaxBurnInCPUs {
			return nil, fmt.Errorf("the online CPU list %q does not parse", value)
		}
		for cpu := first; cpu <= last; cpu++ {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}
