package osinstall

import "errors"

// Codes the installer posts with a failed status. Each is [a-z-]{1,32}.
// Each code belongs to one side of the write: the first group is decided
// before the target disk is written, the second only once writing may have
// begun. MayHaveWritten tells them apart.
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
	CodeImageDownload       = "image-download-failed"
	CodeImageDigest         = "image-digest-mismatch"
	CodeImageLayout         = "image-layout"
	CodeFSUUIDCollision     = "fs-uuid-collision"
	CodePartUUIDCollision   = "part-uuid-collision"

	CodeWrite              = "write-failed"
	CodeReadback           = "readback-mismatch"
	CodePartitionTable     = "partition-table-failed"
	CodeDiskChangedWritten = "target-changed-after-write"
	CodeSeed               = "seed-failed"
	CodeBootEntry          = "boot-entry-failed"
	CodeUnmount            = "unmount-failed"
	// CodeWrittenUnreachable is never posted: the install was written and
	// disarmed, but the endpoint did not take written.
	CodeWrittenUnreachable = "written-unreachable"
	CodeWrittenConflict    = "written-conflict"
	// CodeInternal is an error that is not a Refusal. It counts as after
	// the write, since nothing proves otherwise.
	CodeInternal = "internal"
)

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
	CodeImageDownload:       false,
	CodeImageDigest:         false,
	CodeImageLayout:         false,
	CodeFSUUIDCollision:     false,
	CodePartUUIDCollision:   false,

	CodeWrite:              true,
	CodeReadback:           true,
	CodePartitionTable:     true,
	CodeDiskChangedWritten: true,
	CodeSeed:               true,
	CodeBootEntry:          true,
	CodeUnmount:            true,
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

// Refusal is an install that stopped, with the code it posts.
type Refusal struct {
	Code string
	Err  error
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

func refuse(code string, err error) error { return &Refusal{Code: code, Err: err} }

// RefusalCode returns err's code, or CodeInternal when err is not a
// Refusal.
func RefusalCode(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	return CodeInternal
}
