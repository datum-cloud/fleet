package osinstall

import (
	"errors"
	"maps"
	"slices"

	"go.datum.net/fleet/internal/httpsboot"
)

// Codes the installer posts with a failed status. Each is [a-z-]{1,32}.
// Each code belongs to one side of the write: the first group is decided
// before the target disk is written, the second only once writing may have
// begun. MayHaveWritten tells them apart.
//
// The manager tells a customer that the install disk was not written from a
// code of the first group, and an installer can be newer or older than it. So
// a code never moves to after the first write under the same name: a failure
// there gets a new code, which an older manager reads as unknown.
const (
	CodeStatusUnreachable   = "status-unreachable"
	CodeTrustMismatch       = "trust-root-mismatch"
	CodeSystemUUID          = "system-uuid-unreadable"
	CodeWrongServer         = "system-uuid-mismatch"
	CodeNotUEFI             = "not-uefi"
	CodeEFIVars             = "efi-vars-unavailable"
	CodeDiskProbe           = "disk-probe-failed"
	CodeDiskAbsent          = "target-disk-absent"
	CodeDiskAmbiguous       = "target-disk-ambiguous"
	CodeDiskReadOnly        = "target-disk-read-only"
	CodeDiskSectorSize      = "target-disk-sector-size"
	CodeDiskInUse           = "target-disk-in-use"
	CodeDiskMember          = "target-disk-member"
	CodeSignatureAmbiguous  = "target-signature-ambiguous"
	CodeSignatureUnreadable = "target-signature-unreadable"
	CodeDiskTooSmall        = "target-disk-too-small"
	CodeDiskChanged         = "target-disk-changed"
	CodeMemory              = "insufficient-memory"
	CodeImageSize           = "image-size-unknown"
	CodeImageTooLarge       = "image-too-large"
	CodeLeaseLost           = "dhcp-lease-lost"
	CodeImageNoResolver     = "image-dns-no-resolver"
	CodeImageDNS            = "image-dns-failed"
	CodeImageConnect        = "image-connect-failed"
	CodeImageTLS            = "image-tls-failed"
	CodeImageRedirect       = "image-redirect-refused"
	CodeImageRequest        = "image-request-failed"
	CodeImageHTTPStatus     = "image-http-status"
	CodeImageChanged        = "image-source-changed"
	CodeImageStage          = "image-stage-failed"
	CodeImageDigest         = "image-digest-mismatch"
	CodeImageLayout         = "image-layout"
	CodeFSUUIDCollision     = "fs-uuid-collision"
	CodePartUUIDCollision   = "part-uuid-collision"

	CodeBootstrapDigest      = "bootstrap-digest-mismatch"
	CodeBootstrapUndecodable = "bootstrap-undecodable"

	CodeWipeInstallTarget  = "wipe-install-target"
	CodeWipeDiskAbsent     = "wipe-disk-absent"
	CodeWipeDiskAmbiguous  = "wipe-disk-ambiguous"
	CodeWipeBootMedia      = "wipe-boot-media"
	CodeWipeDiskInUse      = "wipe-disk-in-use"
	CodeWipeDiskChanged    = "wipe-disk-changed"
	CodeWipeDiskReadOnly   = "wipe-disk-read-only"
	CodeWipeDiskUnreadable = "wipe-disk-unreadable"

	CodeEraseUnplanned    = httpsboot.EraseCodeUnplanned
	CodeEraseDiskSize     = "erase-disk-size"
	CodeEraseUnauthorized = "erase-not-authorized"
	CodeEraseUnallocated  = "erase-capacity-unallocated"
	CodeEraseNamespaces   = "erase-namespaces-hidden"
	CodeEraseDriveUnread  = "erase-drive-unreadable"

	CodeSanitizeUnsupported  = "erase-sanitize-unsupported"
	CodeSanitizeUnverifiable = "erase-sanitize-unverifiable"

	CodeWipeFailed           = httpsboot.WipeCodeFailed
	CodeWipeRemaining        = httpsboot.WipeCodeSignaturesRemain
	CodeWipeRefusedAfterWipe = httpsboot.WipeCodeRefusedAfterWipe

	CodeEraseFailed   = "erase-failed"
	CodeEraseReadback = "erase-readback-mismatch"
	CodeEraseRevoked  = "erase-revoked"
	CodeEraseSilent   = "erase-endpoint-silent"
	CodeEraseLimit    = "erase-time-limit"
	// CodeSanitizeFailed is a sanitize that may have begun: the drive
	// refused or failed it, or its status cannot be read.
	CodeSanitizeFailed = "erase-sanitize-failed"

	CodeWrite              = "write-failed"
	CodeReadback           = "readback-mismatch"
	CodePartitionTable     = "partition-table-failed"
	CodeDiskChangedWritten = "target-changed-after-write"
	CodeSeed               = "seed-failed"
	CodeBootEntry          = "boot-entry-failed"
	CodeUnmount            = "unmount-failed"

	CodeBootstrapNoCloudInit = "bootstrap-no-cloud-init"
	CodeBootstrapReadback    = "bootstrap-readback-mismatch"

	// CodeWrittenUnreachable is never posted: the install was written and
	// disarmed, but the endpoint did not take written.
	CodeWrittenUnreachable = "written-unreachable"
	CodeWrittenConflict    = "written-conflict"
	// CodeInternal is an error that is not a Refusal. It counts as after
	// the write, since nothing proves otherwise.
	CodeInternal = "internal"
)

// CodeImageCut is the image body cut short with every resume used up,
// indexed by the quarter of the image the furthest attempt reached.
var CodeImageCut = [4]string{
	"image-body-cut-first-quarter",
	"image-body-cut-second-quarter",
	"image-body-cut-third-quarter",
	"image-body-cut-fourth-quarter",
}

// mayHaveWritten maps every code to whether the target disk may have been
// written when it is returned.
var mayHaveWritten = map[string]bool{
	CodeStatusUnreachable:   false,
	CodeTrustMismatch:       false,
	CodeSystemUUID:          false,
	CodeWrongServer:         false,
	CodeNotUEFI:             false,
	CodeEFIVars:             false,
	CodeDiskProbe:           false,
	CodeDiskAbsent:          false,
	CodeDiskAmbiguous:       false,
	CodeDiskReadOnly:        false,
	CodeDiskSectorSize:      false,
	CodeDiskInUse:           false,
	CodeDiskMember:          false,
	CodeSignatureAmbiguous:  false,
	CodeSignatureUnreadable: false,
	CodeDiskTooSmall:        false,
	CodeDiskChanged:         false,
	CodeMemory:              false,
	CodeImageSize:           false,
	CodeImageTooLarge:       false,
	CodeLeaseLost:           false,
	CodeImageNoResolver:     false,
	CodeImageDNS:            false,
	CodeImageConnect:        false,
	CodeImageTLS:            false,
	CodeImageRedirect:       false,
	CodeImageRequest:        false,
	CodeImageHTTPStatus:     false,
	CodeImageChanged:        false,
	CodeImageStage:          false,
	CodeImageCut[0]:         false,
	CodeImageCut[1]:         false,
	CodeImageCut[2]:         false,
	CodeImageCut[3]:         false,
	CodeImageDigest:         false,
	CodeImageLayout:         false,
	CodeFSUUIDCollision:     false,
	CodePartUUIDCollision:   false,

	CodeBootstrapDigest:      false,
	CodeBootstrapUndecodable: false,

	CodeWipeInstallTarget:  false,
	CodeWipeDiskAbsent:     false,
	CodeWipeDiskAmbiguous:  false,
	CodeWipeBootMedia:      false,
	CodeWipeDiskInUse:      false,
	CodeWipeDiskChanged:    false,
	CodeWipeDiskReadOnly:   false,
	CodeWipeDiskUnreadable: false,

	CodeEraseUnplanned:    false,
	CodeEraseDiskSize:     false,
	CodeEraseUnauthorized: false,
	CodeEraseUnallocated:  false,
	CodeEraseNamespaces:   false,
	CodeEraseDriveUnread:  false,

	CodeSanitizeUnsupported:  false,
	CodeSanitizeUnverifiable: false,

	CodeWipeFailed:           true,
	CodeWipeRemaining:        true,
	CodeWipeRefusedAfterWipe: true,

	CodeEraseFailed:   true,
	CodeEraseReadback: true,
	CodeEraseRevoked:  true,
	CodeEraseSilent:   true,
	CodeEraseLimit:    true,

	CodeSanitizeFailed: true,

	CodeWrite:              true,
	CodeReadback:           true,
	CodePartitionTable:     true,
	CodeDiskChangedWritten: true,
	CodeSeed:               true,
	CodeBootEntry:          true,
	CodeUnmount:            true,

	CodeBootstrapNoCloudInit: true,
	CodeBootstrapReadback:    true,

	CodeWrittenUnreachable: true,
	CodeWrittenConflict:    true,
	CodeInternal:           true,
}

// MayHaveWritten reports whether a refusal with code may come after the
// target disk was written. An unknown code may have.
func MayHaveWritten(code string) bool {
	wrote, known := mayHaveWritten[code]
	return wrote || !known
}

// KnownCode reports whether code is one the installer posts.
func KnownCode(code string) bool {
	_, known := mayHaveWritten[code]
	return known
}

// Codes returns every code the installer posts, sorted.
func Codes() []string {
	return slices.Sorted(maps.Keys(mayHaveWritten))
}

// Refusal is an install that stopped, with the code it posts.
type Refusal struct {
	Code     string
	Err      error
	Conflict httpsboot.DiskConflict
	// Unplanned is the device that stopped an erase with CodeEraseUnplanned.
	Unplanned httpsboot.UnplannedDisk
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

func refuse(code string, err error) error { return &Refusal{Code: code, Err: err} }

func RefusalConflict(err error) httpsboot.DiskConflict {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Conflict
	}
	return httpsboot.DiskConflict{}
}

// RefusalUnplanned is the device err names as stopping an erase, or nil.
func RefusalUnplanned(err error) *httpsboot.UnplannedDisk {
	var r *Refusal
	if errors.As(err, &r) && r.Code == CodeEraseUnplanned && r.Unplanned != (httpsboot.UnplannedDisk{}) {
		unplanned := r.Unplanned
		return &unplanned
	}
	return nil
}

// RefusalCode returns err's code, or CodeInternal when err is not a
// Refusal.
func RefusalCode(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	return CodeInternal
}
