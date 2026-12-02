package acceptancevm

import (
	"context"
	"errors"
	"time"
)

type Observation struct {
	OperationKey                string
	DiskSerial                  string
	RootfsSHA256                string
	BootstrapAccepted           bool
	InstallerReportedCompletion bool
	EnrollmentRecorded          bool
	GuestPoweroff               bool
	GuestReset                  bool
	ProcessExit                 bool
	ProofNonce                  string
	RuntimeProofVerified        bool
	InstalledDiskBootVerified   bool
	ManagementAccessVerified    bool
}

type Process interface {
	Observe(context.Context) (Observation, error)
	Stop(context.Context) error
}

type Backend interface {
	Start(context.Context, Plan, Phase) (Process, error)
}

type Evidence struct {
	Schema                      string `json:"schema"`
	BootstrapAccepted           bool   `json:"bootstrapAccepted"`
	InstallerReportedCompletion bool   `json:"installerReportedCompletion"`
	EnrollmentRecorded          bool   `json:"enrollmentRecorded"`
	InstallerPoweroff           bool   `json:"installerPoweroff"`
	DiskBootStarted             bool   `json:"diskBootStarted"`
	DiskBootVerified            bool   `json:"diskBootVerified"`
	RuntimeProofVerified        bool   `json:"runtimeProofVerified"`
	ManagementAccessVerified    bool   `json:"managementAccessVerified"`
	NetworkQualified            bool   `json:"networkQualified"`
	CleanupComplete             bool   `json:"cleanupComplete"`
	Outcome                     string `json:"outcome"`
}

func observePhase(ctx context.Context, backend Backend, plan Plan, phase Phase) (Observation, bool, error, error) {
	process, err := backend.Start(ctx, plan, phase)
	if process == nil {
		return Observation{}, false, errors.Join(adapterError(err, "backend start failed"), errors.New("backend returned no owned process")), errors.New("cleanup ownership unknown")
	}
	var observation Observation
	observeErr := err
	if err == nil {
		observation, observeErr = process.Observe(ctx)
	}
	if ctx.Err() != nil {
		observeErr = errors.Join(observeErr, ctx.Err())
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cleanupErr := process.Stop(cleanupCtx)
	return observation, true, adapterError(observeErr, "phase start or observation failed"), adapterError(cleanupErr, "phase cleanup failed")
}

func adapterError(err error, message string) error {
	if err == nil {
		return nil
	}
	result := errors.New(message)
	if errors.Is(err, context.Canceled) {
		result = errors.Join(result, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		result = errors.Join(result, context.DeadlineExceeded)
	}
	return result
}

func Run(ctx context.Context, config Config, backend Backend) (Evidence, error) {
	evidence := Evidence{Schema: "fleet-acceptance-evidence/v3", Outcome: "unknown"}
	plan, err := BuildPlan(config)
	if err != nil {
		return evidence, err
	}
	if backend == nil {
		return evidence, errors.New("VM backend is not wired; no effects performed")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(config.TimeoutSeconds)*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return evidence, err
	}
	install, _, err, cleanupErr := observePhase(ctx, backend, plan, plan.Phases[0])
	evidence.CleanupComplete = cleanupErr == nil
	if err != nil || cleanupErr != nil {
		return evidence, errors.Join(err, cleanupErr)
	}
	if install.OperationKey != config.OperationKey || install.DiskSerial != config.DiskSerial || install.RootfsSHA256 != config.Artifacts["rootfs"].SHA256 {
		return evidence, errors.New("installation receipt identity mismatch")
	}
	evidence.BootstrapAccepted = install.BootstrapAccepted
	evidence.InstallerReportedCompletion = install.InstallerReportedCompletion
	evidence.EnrollmentRecorded = install.EnrollmentRecorded
	evidence.InstallerPoweroff = install.GuestPoweroff && !install.GuestReset
	if !evidence.BootstrapAccepted || !evidence.InstallerReportedCompletion || !evidence.EnrollmentRecorded || !evidence.InstallerPoweroff {
		return evidence, errors.New("installer-reported flushed/unmounted completion, recorded enrollment, and guest poweroff required before disk boot")
	}
	if err := ctx.Err(); err != nil {
		return evidence, err
	}
	runtime, started, err, cleanupErr := observePhase(ctx, backend, plan, plan.Phases[1])
	evidence.DiskBootStarted = started
	evidence.CleanupComplete = cleanupErr == nil
	if err != nil || cleanupErr != nil {
		return evidence, errors.Join(err, cleanupErr)
	}
	if runtime.OperationKey != config.OperationKey || runtime.DiskSerial != config.DiskSerial || runtime.RootfsSHA256 != config.Artifacts["rootfs"].SHA256 || runtime.ProofNonce != config.ProofNonce {
		return evidence, errors.New("runtime proof identity or nonce mismatch")
	}
	evidence.RuntimeProofVerified = runtime.RuntimeProofVerified
	evidence.ManagementAccessVerified = runtime.ManagementAccessVerified
	evidence.DiskBootVerified = runtime.RuntimeProofVerified && runtime.InstalledDiskBootVerified
	if !evidence.DiskBootVerified {
		return evidence, errors.New("verified runtime proof from installed disk required")
	}
	if !evidence.ManagementAccessVerified {
		return evidence, errors.New("separate pinned management-key challenge required")
	}
	evidence.Outcome = "disk-boot-and-runtime-proof-verified; network-unqualified"
	return evidence, nil
}
