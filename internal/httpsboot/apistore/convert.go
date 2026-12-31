package apistore

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

// enum pairs the strings the endpoint's HTTP API uses for one set of values
// with the kind's names for them.
type enum[T ~string] struct {
	what   string
	toKind map[string]T
	toWire map[T]string
}

func newEnum[T ~string](what string, pairs map[string]T) enum[T] {
	e := enum[T]{what: what, toKind: pairs, toWire: map[T]string{}}
	for wire, kind := range pairs {
		e.toWire[kind] = wire
	}
	return e
}

func (e enum[T]) kind(wire string) (T, error) {
	value, ok := e.toKind[wire]
	if !ok {
		return "", fmt.Errorf("apistore: %q is not a %s", wire, e.what)
	}
	return value, nil
}

func (e enum[T]) wire(kind T) (string, error) {
	value, ok := e.toWire[kind]
	if !ok {
		return "", fmt.Errorf("apistore: %q is not a %s", kind, e.what)
	}
	return value, nil
}

// kindString and wireString are kind and wire over plain strings.
func (e enum[T]) kindString(wire string) (string, error) {
	value, err := e.kind(wire)
	return string(value), err
}

func (e enum[T]) wireString(kind string) (string, error) { return e.wire(T(kind)) }

var (
	purposes = newEnum("window kind", map[string]bootv1.Purpose{
		httpsboot.WindowKindInstall: bootv1.PurposeInstall,
		httpsboot.WindowKindBurnIn:  bootv1.PurposeBurnIn,
		httpsboot.WindowKindWipe:    bootv1.PurposeWipe,
		httpsboot.WindowKindErase:   bootv1.PurposeErase,
	})
	installerStates = newEnum("installer state", map[string]bootv1.InstallerState{
		httpsboot.InstallerStarted: bootv1.InstallerStarted,
		httpsboot.InstallerWritten: bootv1.InstallerWritten,
		httpsboot.InstallerFailed:  bootv1.InstallerFailed,
	})
	burnInStates = newEnum("burn-in state", map[string]bootv1.BurnInState{
		httpsboot.InstallerStarted: bootv1.BurnInStarted,
		httpsboot.BurnInRunning:    bootv1.BurnInRunning,
		httpsboot.InstallerFailed:  bootv1.BurnInFailed,
	})
	eraseStates = newEnum("erase state", map[string]bootv1.EraseState{
		httpsboot.EraseReady:      bootv1.EraseReady,
		httpsboot.EraseRunning:    bootv1.EraseRunning,
		httpsboot.EraseDone:       bootv1.EraseDone,
		httpsboot.InstallerFailed: bootv1.EraseFailed,
	})
	bootEntryOutcomes = newEnum("boot entry outcome", map[string]bootv1.BootEntriesOutcome{
		httpsboot.BootEntriesClean:      bootv1.BootEntriesClean,
		httpsboot.BootEntriesIncomplete: bootv1.BootEntriesIncomplete,
		httpsboot.BootEntriesUnknown:    bootv1.BootEntriesUnknown,
	})
	diskTransports = newEnum("disk transport", map[string]bootv1.DiskTransport{
		httpsboot.TransportNVMe: bootv1.DiskTransportNVMe,
		httpsboot.TransportSATA: bootv1.DiskTransportSATA,
		httpsboot.TransportUSB:  bootv1.DiskTransportUSB,
	})
	burnInResults = newEnum("burn-in result", map[string]bootv1.BurnInResult{
		httpsboot.BurnInPassed: bootv1.BurnInResultPassed,
		httpsboot.BurnInFailed: bootv1.BurnInResultFailed,
	})
	reportPhases = newEnum("report phase", map[string]bootv1.ReportPhase{
		httpsboot.ReportPhasePending:  bootv1.ReportPhaseAwaitingDiskBoot,
		httpsboot.ReportPhaseDiskBoot: bootv1.ReportPhaseDiskBootObserved,
	})
)

const digestPrefix = "sha256:"

// unfinishedRevision starts the revision of a window whose open has not
// finished. Such a snapshot is never written back: the first status of a
// window is the one that ends its open.
const unfinishedRevision = "unfinished:"

// kindTime is at as the kind holds it: to the whole second, cut down.
func kindTime(at time.Time) metav1.Time { return metav1.NewTime(at.UTC().Truncate(time.Second)) }

// kindExpiry is an expiry as the kind holds it: to the whole second, rounded
// up, so a stored window never ends before the one that was asked for, and
// never at or before the second it opened in.
func kindExpiry(at time.Time) metav1.Time {
	whole := at.UTC().Truncate(time.Second)
	if whole.Before(at) {
		whole = whole.Add(time.Second)
	}
	return metav1.NewTime(whole)
}

func kindTimePointer(at *time.Time) *metav1.Time {
	if at == nil {
		return nil
	}
	converted := kindTime(*at)
	return &converted
}

func wireTimePointer(at *metav1.Time) *time.Time {
	if at == nil {
		return nil
	}
	converted := at.Time.UTC()
	return &converted
}

// toObject is the BootWindow that holds window, in namespace. The object's
// resourceVersion is the window's revision. Its times hold whole seconds: the
// expiries rounded up and every other time cut down.
func toObject(namespace string, window httpsboot.Window) (*bootv1.BootWindow, error) {
	deviceNamespace, deviceName, ok := strings.Cut(window.Device, "/")
	if !ok || deviceNamespace == "" || deviceName == "" {
		return nil, errors.New("apistore: the window's device is not <namespace>/<name>")
	}
	purpose, err := purposes.kind(window.Kind)
	if err != nil {
		return nil, err
	}
	status, err := toStatus(window)
	if err != nil {
		return nil, err
	}
	if !window.BootAddress.Is4() {
		return nil, errors.New("apistore: the window's boot address is not an IPv4 address")
	}
	address := window.BootAddress.String()
	return &bootv1.BootWindow{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: window.Key, ResourceVersion: window.Revision},
		Spec: bootv1.BootWindowSpec{
			Purpose:           purpose,
			DeviceRef:         bootv1.DeviceReference{APIGroup: bootv1.DeviceAPIGroup, Kind: bootv1.DeviceKind, Namespace: deviceNamespace, Name: deviceName},
			Operation:         window.Operation,
			Fence:             window.Fence,
			Site:              window.Site,
			MACs:              slices.Clone(window.MACs),
			LoaderDigest:      window.LoaderDigest,
			ImageDigest:       window.ImageDigest,
			OSImage:           window.OSImage,
			BootRootSHA256:    window.RootSHA256,
			BootAddress:       address,
			OpenedAt:          kindTime(window.Opened),
			FetchExpires:      kindExpiry(window.FetchExpires),
			ReportExpires:     kindExpiry(window.ReportExpires),
			RequireDiskBoot:   window.ReportPhase != "",
			RequestDigest:     digestPrefix + hex.EncodeToString(window.Request[:]),
			BootSecretSHA256:  window.BootSHA256,
			CapabilitySHA256:  window.CapabilitySHA256,
			ReportTokenSHA256: window.TokenSHA256,
		},
		Status: status,
	}, nil
}

// toStatus is the status that holds what changed in window since its open.
// A part nothing was recorded in is left out, never written as zero values:
// the installer before its first status, and the burn-in before anything
// reached it. The rejected counter stops at the kind's limit and the
// duplicate counter at the largest value its field holds, so a counter never
// fails the write that carries it.
func toStatus(window httpsboot.Window) (bootv1.BootWindowStatus, error) {
	status := bootv1.BootWindowStatus{
		Served:      bootv1.Served(window.Served),
		ConfigTaken: window.ConfigTaken,
		Duplicates:  int32(min(max(window.Duplicates, 0), math.MaxInt32)),
		Rejected:    int32(min(max(window.Rejected, 0), bootv1.MaxRejectedReports)),
		Closed:      window.Closed,
	}
	if window.Source.IsValid() {
		status.Source = window.Source.String()
	}
	if window.Closed {
		status.ClosedAt = kindTimePointer(&window.ClosedAt)
	}
	if window.ReportPhase != "" {
		phase, err := reportPhases.kind(window.ReportPhase)
		if err != nil {
			return bootv1.BootWindowStatus{}, err
		}
		status.ReportPhase = phase
	}
	if !window.Installer.IsZero() {
		state, err := installerStates.kind(window.Installer.State)
		if err != nil {
			return bootv1.BootWindowStatus{}, err
		}
		status.Installer = &bootv1.InstallerStatus{State: state, Code: window.Installer.Code, Bootstrap: window.Installer.Bootstrap, LastStatusAt: kindTimePointer(window.InstallerLastStatusAt)}
		if conflict := window.Installer.Conflict; conflict != (httpsboot.DiskConflict{}) {
			status.Installer.Conflict = &bootv1.DiskConflict{Target: conflict.Target, Device: conflict.Device, Serial: conflict.Serial, UUID: conflict.UUID, Type: conflict.Type, Reason: conflict.Reason}
		}
		for _, disk := range window.Installer.Wiped {
			status.Installer.Wiped = append(status.Installer.Wiped, bootv1.WipedDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Device: disk.Device, Found: slices.Clone(disk.Found), Removed: slices.Clone(disk.Removed), BootEntry: disk.BootEntry,
				FoundDropped: disk.FoundDropped, RemovedDropped: disk.RemovedDropped})
		}
		for _, member := range window.Installer.Overwritten {
			status.Installer.Overwritten = append(status.Installer.Overwritten, bootv1.OverwrittenMember{Device: member.Device, Type: member.Type, UUID: member.UUID, Volume: member.Volume, PartnerAbsent: member.PartnerAbsent})
		}
	}
	if report := window.Report; report != nil {
		status.Report = &bootv1.AcceptedReport{SystemUUID: report.SystemUUID, RootDiskSerial: report.RootDiskSerial, ImageDigest: report.ImageDigest,
			BootMode: report.BootMode, BootID: report.BootID, ReceivedAt: kindTime(report.ReceivedAt), From: report.From}
	}
	if burnIn := window.BurnIn; burnIn != nil && !reflect.DeepEqual(*burnIn, httpsboot.BurnInStatus{}) {
		converted := &bootv1.BurnInStatus{Code: burnIn.Code, RunStartedAt: kindTimePointer(burnIn.RunStartedAt), LastStatusAt: kindTimePointer(burnIn.LastStatusAt),
			ReportReceivedAt: kindTimePointer(burnIn.ReportReceivedAt), From: burnIn.From}
		if burnIn.State != "" {
			state, err := burnInStates.kind(burnIn.State)
			if err != nil {
				return bootv1.BootWindowStatus{}, err
			}
			converted.State = state
		}
		if verdict := burnIn.Report; verdict != nil {
			result, err := burnInResults.kind(verdict.Result)
			if err != nil {
				return bootv1.BootWindowStatus{}, err
			}
			converted.Report = &bootv1.BurnInVerdict{Result: result, Code: verdict.Code, SystemUUID: verdict.SystemUUID,
				CPUs: int32(min(max(verdict.CPUs, 0), math.MaxInt32)), TestedBytes: verdict.TestedBytes, Passes: verdict.Passes}
		}
		status.BurnIn = converted
	}
	if erase := window.Erase; erase != nil && erase.State != "" {
		state, err := eraseStates.kind(erase.State)
		if err != nil {
			return bootv1.BootWindowStatus{}, err
		}
		status.Erase = &bootv1.EraseStatus{Run: erase.Run, State: state, Code: erase.Code, AuthorizedAt: kindTimePointer(erase.AuthorizedAt), LastStatusAt: kindTimePointer(erase.LastStatusAt)}
		for _, disk := range erase.Disks {
			status.Erase.Disks = append(status.Erase.Disks, bootv1.ErasedDisk(disk))
		}
	}
	if entries := window.BootEntries; entries != nil {
		outcome, err := bootEntryOutcomes.kind(entries.Outcome)
		if err != nil {
			return bootv1.BootWindowStatus{}, err
		}
		status.BootEntries = &bootv1.BootEntries{Outcome: outcome, DeletedMore: entries.DeletedMore, LeftMore: entries.LeftMore, BootNext: entries.BootNext}
		for _, entry := range entries.Deleted {
			status.BootEntries.Deleted = append(status.BootEntries.Deleted, bootv1.BootEntry(entry))
		}
		for _, entry := range entries.Left {
			status.BootEntries.Left = append(status.BootEntries.Left, bootv1.BootEntry(entry))
		}
	}
	if disk := window.UnplannedDisk; disk != nil {
		status.UnplannedDisk = &bootv1.UnplannedDisk{Device: disk.Device, SizeBytes: disk.SizeBytes, Serial: disk.Serial, Model: disk.Model, Vendor: disk.Vendor}
		if disk.Transport != "" {
			transport, err := diskTransports.kind(disk.Transport)
			if err != nil {
				return bootv1.BootWindowStatus{}, err
			}
			status.UnplannedDisk.Transport = transport
		}
	}
	return status, nil
}

// fromObject is the window a BootWindow holds. The revision of a window
// whose open has not finished says so. A window that requires a disk
// boot and records no phase is awaiting it, never free to report, and a
// burn-in window always has a burn-in status, empty until something reached
// it.
func fromObject(object *bootv1.BootWindow) (httpsboot.Window, error) {
	spec, status := object.Spec, object.Status
	kind, err := purposes.wire(spec.Purpose)
	if err != nil {
		return httpsboot.Window{}, err
	}
	revision := object.ResourceVersion
	if !object.Status.SecretWritten {
		revision = unfinishedRevision + revision
	}
	window := httpsboot.Window{
		Revision:         revision,
		Key:              object.Name,
		Device:           spec.DeviceRef.Namespace + "/" + spec.DeviceRef.Name,
		Operation:        spec.Operation,
		Fence:            spec.Fence,
		Site:             spec.Site,
		Kind:             kind,
		MACs:             slices.Clone(spec.MACs),
		LoaderDigest:     spec.LoaderDigest,
		ImageDigest:      spec.ImageDigest,
		OSImage:          spec.OSImage,
		RootSHA256:       spec.BootRootSHA256,
		Opened:           spec.OpenedAt.Time.UTC(),
		FetchExpires:     spec.FetchExpires.Time.UTC(),
		ReportExpires:    spec.ReportExpires.Time.UTC(),
		BootSHA256:       spec.BootSecretSHA256,
		CapabilitySHA256: spec.CapabilitySHA256,
		TokenSHA256:      spec.ReportTokenSHA256,
		ConfigTaken:      status.ConfigTaken,
		Closed:           status.Closed,
		Served:           httpsboot.Served(status.Served),
		Duplicates:       int(status.Duplicates),
		Rejected:         int(status.Rejected),
	}
	digest, ok := strings.CutPrefix(spec.RequestDigest, digestPrefix)
	if n, err := hex.Decode(window.Request[:], []byte(digest)); !ok || err != nil || n != len(window.Request) {
		return httpsboot.Window{}, errors.New("apistore: the window's request digest is not sha256:<hex>")
	}
	if window.BootAddress, err = netip.ParseAddr(spec.BootAddress); err != nil || !window.BootAddress.Is4() {
		return httpsboot.Window{}, errors.New("apistore: the window's boot address is not an IPv4 address")
	}
	if status.Source != "" {
		if window.Source, err = netip.ParseAddr(status.Source); err != nil {
			return httpsboot.Window{}, errors.New("apistore: the window's source is not an address")
		}
	}
	if status.ClosedAt != nil {
		window.ClosedAt = status.ClosedAt.Time.UTC()
	}
	switch {
	case status.ReportPhase != "":
		if window.ReportPhase, err = reportPhases.wire(status.ReportPhase); err != nil {
			return httpsboot.Window{}, err
		}
	case spec.RequireDiskBoot:
		window.ReportPhase = httpsboot.ReportPhasePending
	}
	if installer := status.Installer; installer != nil {
		state, err := installerStates.wire(installer.State)
		if err != nil {
			return httpsboot.Window{}, err
		}
		window.Installer = httpsboot.InstallerStatus{State: state, Code: installer.Code, Bootstrap: installer.Bootstrap}
		window.InstallerLastStatusAt = wireTimePointer(installer.LastStatusAt)
		if conflict := installer.Conflict; conflict != nil {
			window.Installer.Conflict = httpsboot.DiskConflict{Target: conflict.Target, Device: conflict.Device, Serial: conflict.Serial, UUID: conflict.UUID, Type: conflict.Type, Reason: conflict.Reason}
		}
		for _, disk := range installer.Wiped {
			window.Installer.Wiped = append(window.Installer.Wiped, httpsboot.WipedDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Device: disk.Device, Found: slices.Clone(disk.Found), Removed: slices.Clone(disk.Removed), BootEntry: disk.BootEntry,
				FoundDropped: disk.FoundDropped, RemovedDropped: disk.RemovedDropped})
		}
		for _, member := range installer.Overwritten {
			window.Installer.Overwritten = append(window.Installer.Overwritten, httpsboot.OverwrittenMember{Device: member.Device, Type: member.Type, UUID: member.UUID, Volume: member.Volume, PartnerAbsent: member.PartnerAbsent})
		}
	}
	if report := status.Report; report != nil {
		window.Report = &httpsboot.ReceivedReport{SystemUUID: report.SystemUUID, RootDiskSerial: report.RootDiskSerial, ImageDigest: report.ImageDigest,
			BootMode: report.BootMode, BootID: report.BootID, ReceivedAt: report.ReceivedAt.Time.UTC(), From: report.From}
	}
	if spec.Purpose == bootv1.PurposeBurnIn {
		window.BurnIn = &httpsboot.BurnInStatus{}
	}
	if burnIn := status.BurnIn; burnIn != nil {
		converted := &httpsboot.BurnInStatus{Code: burnIn.Code, RunStartedAt: wireTimePointer(burnIn.RunStartedAt), LastStatusAt: wireTimePointer(burnIn.LastStatusAt),
			ReportReceivedAt: wireTimePointer(burnIn.ReportReceivedAt), From: burnIn.From}
		if burnIn.State != "" {
			if converted.State, err = burnInStates.wire(burnIn.State); err != nil {
				return httpsboot.Window{}, err
			}
		}
		if verdict := burnIn.Report; verdict != nil {
			result, err := burnInResults.wire(verdict.Result)
			if err != nil {
				return httpsboot.Window{}, err
			}
			converted.Report = &httpsboot.BurnInVerdict{Result: result, Code: verdict.Code, SystemUUID: verdict.SystemUUID, CPUs: int(verdict.CPUs), TestedBytes: verdict.TestedBytes, Passes: verdict.Passes}
		}
		window.BurnIn = converted
	}
	if spec.Purpose == bootv1.PurposeErase {
		window.Erase = &httpsboot.EraseStatus{}
	}
	if erase := status.Erase; erase != nil {
		state, err := eraseStates.wire(erase.State)
		if err != nil {
			return httpsboot.Window{}, err
		}
		window.Erase = &httpsboot.EraseStatus{Run: erase.Run, State: state, Code: erase.Code, AuthorizedAt: wireTimePointer(erase.AuthorizedAt), LastStatusAt: wireTimePointer(erase.LastStatusAt)}
		for _, disk := range erase.Disks {
			window.Erase.Disks = append(window.Erase.Disks, httpsboot.ErasedDisk(disk))
		}
	}
	if entries := status.BootEntries; entries != nil {
		outcome, err := bootEntryOutcomes.wire(entries.Outcome)
		if err != nil {
			return httpsboot.Window{}, err
		}
		window.BootEntries = &httpsboot.BootEntries{Outcome: outcome, DeletedMore: entries.DeletedMore, LeftMore: entries.LeftMore, BootNext: entries.BootNext}
		for _, entry := range entries.Deleted {
			window.BootEntries.Deleted = append(window.BootEntries.Deleted, httpsboot.BootEntry(entry))
		}
		for _, entry := range entries.Left {
			window.BootEntries.Left = append(window.BootEntries.Left, httpsboot.BootEntry(entry))
		}
	}
	if disk := status.UnplannedDisk; disk != nil {
		window.UnplannedDisk = &httpsboot.UnplannedDisk{Device: disk.Device, SizeBytes: disk.SizeBytes, Serial: disk.Serial, Model: disk.Model, Vendor: disk.Vendor}
		if disk.Transport != "" {
			transport, err := diskTransports.wire(disk.Transport)
			if err != nil {
				return httpsboot.Window{}, err
			}
			window.UnplannedDisk.Transport = transport
		}
	}
	return window, nil
}
