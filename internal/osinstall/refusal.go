package osinstall

import "errors"

// Codes the installer posts with a failed status. Each is [a-z-]{1,32}.
// Every code above CodeWrite is decided before the target disk is opened
// for writing.
const (
	CodeStatusUnreachable = "status-unreachable"
	CodeSystemUUID        = "system-uuid-unreadable"
	CodeWrongServer       = "system-uuid-mismatch"
	CodeNotUEFI           = "not-uefi"
	CodeEFIVars           = "efi-vars-unavailable"
	CodeDiskProbe         = "disk-probe-failed"
	CodeDiskAbsent        = "target-disk-absent"
	CodeDiskAmbiguous     = "target-disk-ambiguous"
	CodeDiskReadOnly      = "target-disk-read-only"
	CodeDiskSectorSize    = "target-disk-sector-size"
	CodeDiskInUse         = "target-disk-in-use"
	CodeDiskTooSmall      = "target-disk-too-small"
	CodeDiskChanged       = "target-disk-changed"
	CodeMemory            = "insufficient-memory"
	CodeImageSize         = "image-size-unknown"
	CodeImageTooLarge     = "image-too-large"
	CodeImageDownload     = "image-download-failed"
	CodeImageDigest       = "image-digest-mismatch"
	CodeImageLayout       = "image-layout"
	CodeFSUUIDCollision   = "fs-uuid-collision"
	CodePartUUIDCollision = "part-uuid-collision"

	CodeWrite          = "write-failed"
	CodeReadback       = "readback-mismatch"
	CodePartitionTable = "partition-table-failed"
	CodeSeed           = "seed-failed"
	CodeBootEntry      = "boot-entry-failed"
	CodeUnmount        = "unmount-failed"
)

// Refusal is an install that stopped, with the code it posts.
type Refusal struct {
	Code string
	Err  error
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

func refuse(code string, err error) error { return &Refusal{Code: code, Err: err} }

// RefusalCode returns err's code, or "internal" when err is not a Refusal.
func RefusalCode(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	return "internal"
}
