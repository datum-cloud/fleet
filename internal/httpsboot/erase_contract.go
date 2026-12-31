package httpsboot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	WindowKindErase    = "erase"
	EraseConfigVersion = "fleet.datumapis.com/erase-config/v1"

	MaxEraseDisks       = 16
	MaxEraseConfigBytes = 8 << 10
	MaxErasePostBytes   = 8 << 10

	// MaxEraseWindow bounds an erase window's report expiry. It leaves room
	// for the longest release wipe custody admits.
	MaxEraseWindow = 8 * 24 * time.Hour

	EvidenceAuthorizeEraseSuffix = "/authorize-erase"
)

// Timing of a running erase.
const (
	// EraseHeartbeat is how often the installer posts its progress.
	EraseHeartbeat = time.Minute
	// EraseLease is how long after its last accepted post the installer may
	// keep writing. It then pauses until the endpoint accepts one again.
	EraseLease = 5 * time.Minute
	// EraseSilence is how long the installer may go without an accepted post
	// before it gives up, and how long the site waits for one.
	EraseSilence = 30 * time.Minute
	// EraseMargin is how long before the window's end the installer stops.
	EraseMargin = 10 * time.Minute
)

// Erase states, in the order the installer posts them. EraseDone and
// InstallerFailed are final.
const (
	EraseReady   = "ready"
	EraseRunning = "erasing"
	EraseDone    = "erased"
)

// EraseConfig is the config.json of an erase window: the disks a release
// wipe planned, each by serial and size, and how long the erase may take from
// the moment the installer asks for the config. The endpoint lowers
// LimitSeconds to the time left each time it serves the config.
type EraseConfig struct {
	Version      string        `json:"version"`
	Operation    string        `json:"operation"`
	SystemUUID   string        `json:"systemUUID"`
	Disks        []EraseDisk   `json:"disks"`
	LimitSeconds int64         `json:"limitSeconds"`
	Status       *StatusConfig `json:"status,omitempty"`
	TrustPEM     string        `json:"trustPEM"`
}

// EraseDisk is one planned disk, and how to erase it and check the erase.
type EraseDisk struct {
	Serial    string `json:"serial"`
	SizeBytes int64  `json:"sizeBytes"`
	// Method is EraseOverwrite when empty: the installer writes a random
	// pattern over every byte and reads it back. EraseBlockErase has the
	// drive sanitize itself with a block erase, which also reaches the
	// flash the host cannot address.
	Method string `json:"method,omitempty"`
	// Verify is EraseVerifyFull when empty: the installer reads every byte
	// back, as the pattern it wrote or as the value the drive says an
	// erased block holds. EraseVerifyCanary applies to a block erase only:
	// before the sanitize the installer writes random markers to Samples
	// ranges of CanaryRangeBytes, the first and last range of the disk
	// among them, and after it reads exactly those ranges back as the
	// erased value. An installer from before Verify existed decodes its
	// config strictly, so it refuses a Canary disk rather than run it
	// another way.
	Verify string `json:"verify,omitempty"`
	// Samples is how many ranges a Canary check samples. It is zero for a
	// Full check.
	Samples int32 `json:"samples,omitempty"`
}

// Erase methods an EraseDisk names.
const (
	EraseOverwrite  = ""
	EraseBlockErase = "BlockErase"
)

// Erase checks an EraseDisk names.
const (
	EraseVerifyFull   = ""
	EraseVerifyCanary = "Canary"
)

// Bounds of a Canary check. The sample bounds are those a CleaningPolicy
// allows. CanaryRangeBytes is the size of each sampled range: the disk is
// cut into ranges of that size from its first byte, the last one shorter
// when the size is not a multiple of it, and the check samples whole
// ranges. One MiB is a multiple of every logical block size a drive
// reports, small enough that the largest check, 1024 ranges, writes and
// reads 1 GiB per disk, and large enough that a marker spans many erase
// units of the flash translation layer.
const (
	MinCanarySamples = 16
	MaxCanarySamples = 1024
	CanaryRangeBytes = 1 << 20
)

// CanaryRanges is how many ranges of CanaryRangeBytes a disk of size bytes
// is cut into.
func CanaryRanges(size int64) int64 {
	if size <= 0 {
		return 0
	}
	return (size + CanaryRangeBytes - 1) / CanaryRangeBytes
}

// CanaryRange returns the offset and length of range index of a disk of
// size bytes.
func CanaryRange(size, index int64) (int64, int64) {
	offset := index * CanaryRangeBytes
	return offset, min(int64(CanaryRangeBytes), size-offset)
}

// CanarySampleBytes is how many bytes a Canary check of samples ranges reads
// back on a disk of size bytes: every sampled range is whole and the last
// range of the disk is always sampled, so it is samples-1 full ranges and
// the last range. It is zero for a disk that has fewer ranges than samples,
// which no check can sample.
func CanarySampleBytes(size int64, samples int32) int64 {
	ranges := CanaryRanges(size)
	if samples < 2 || ranges < int64(samples) {
		return 0
	}
	_, last := CanaryRange(size, ranges-1)
	return int64(samples-1)*CanaryRangeBytes + last
}

// ErasedDisk is how far the erase of one planned disk has come. Method,
// Verify and Samples are how the installer erases and checks it, as its
// config named. For a block erase, WrittenBytes is how much of the disk the
// drive's sanitize covered. VerifiedBytes is how much was read back: of the
// whole disk for a Full check, and of the sampled ranges for a Canary one.
type ErasedDisk struct {
	Serial        string `json:"serial"`
	SizeBytes     int64  `json:"sizeBytes"`
	Method        string `json:"method,omitempty"`
	Verify        string `json:"verify,omitempty"`
	Samples       int32  `json:"samples,omitempty"`
	WrittenBytes  int64  `json:"writtenBytes"`
	VerifiedBytes int64  `json:"verifiedBytes"`
}

// VerifyBytes is how many bytes the disk's check reads back: all of them
// for a Full check, and the sampled ranges for a Canary one.
func (d ErasedDisk) VerifyBytes() int64 {
	if d.Verify == EraseVerifyCanary {
		return CanarySampleBytes(d.SizeBytes, d.Samples)
	}
	return d.SizeBytes
}

// Complete reports whether every byte of the disk was erased and the disk's
// check read back all it reads: every byte for a Full check, every sampled
// range for a Canary one.
func (d ErasedDisk) Complete() bool {
	return d.SizeBytes > 0 && d.WrittenBytes == d.SizeBytes && d.VerifyBytes() > 0 && d.VerifiedBytes == d.VerifyBytes()
}

// ErasePost is the body the installer posts to an erase window's status URL.
// Run is random for one start of the installer. The first post fixes it.
type ErasePost struct {
	Run   string       `json:"run"`
	State string       `json:"state"`
	Code  string       `json:"code,omitempty"`
	Disks []ErasedDisk `json:"disks,omitempty"`
	// BootEntries is what the installer did with the boot entries Fleet's
	// installs left, on a finished erase only. An endpoint from before it
	// answers 400, and the installer then posts the same erase without it.
	BootEntries *BootEntries `json:"bootEntries,omitempty"`
	// UnplannedDisk is the device that stopped the erase, on a failed erase
	// with code EraseCodeUnplanned only. An endpoint from before it answers
	// 400, and the installer then posts the same failure without it.
	UnplannedDisk *UnplannedDisk `json:"unplannedDisk,omitempty"`
}

// EraseStatus is the erase part of a window's status. Its times are the
// endpoint's clock.
type EraseStatus struct {
	Run          string       `json:"run,omitempty"`
	State        string       `json:"state,omitempty"`
	Code         string       `json:"code,omitempty"`
	Disks        []ErasedDisk `json:"disks,omitempty"`
	AuthorizedAt *time.Time   `json:"authorizedAt,omitempty"`
	LastStatusAt *time.Time   `json:"lastStatusAt,omitempty"`
}

// EraseAuthorization lets one start of the installer, in one open of one
// window, write to the disks it reported ready.
type EraseAuthorization struct {
	Operation        string `json:"operation"`
	Fence            int64  `json:"fence"`
	BootSecretSHA256 string `json:"bootSecretSHA256"`
	Run              string `json:"run"`
}

func (d EraseDisk) validate() error {
	switch {
	case !diskSerial.MatchString(d.Serial):
		return errors.New("httpsboot: an erased disk serial is not [A-Za-z0-9._-]{1,56}")
	case d.SizeBytes <= 0:
		return errors.New("httpsboot: an erased disk has no size")
	case d.Method != EraseOverwrite && d.Method != EraseBlockErase:
		return fmt.Errorf("httpsboot: erase method %q is not %s or empty", d.Method, EraseBlockErase)
	}
	switch d.Verify {
	case EraseVerifyFull:
		if d.Samples != 0 {
			return errors.New("httpsboot: samples apply only to a Canary check")
		}
	case EraseVerifyCanary:
		switch {
		case d.Method != EraseBlockErase:
			return errors.New("httpsboot: a Canary check applies only to a block erase")
		case d.Samples < MinCanarySamples || d.Samples > MaxCanarySamples:
			return fmt.Errorf("httpsboot: a Canary check takes %d to %d samples", MinCanarySamples, MaxCanarySamples)
		case CanaryRanges(d.SizeBytes) < int64(d.Samples):
			return fmt.Errorf("httpsboot: a disk of %d bytes has fewer than %d ranges of %d bytes to sample", d.SizeBytes, d.Samples, CanaryRangeBytes)
		}
	default:
		return fmt.Errorf("httpsboot: erase check %q is not %s or empty", d.Verify, EraseVerifyCanary)
	}
	return nil
}

// ValidateEraseDisks refuses a plan that does not name each disk once by a
// usable serial with its size.
func ValidateEraseDisks(disks []EraseDisk) error {
	if len(disks) == 0 || len(disks) > MaxEraseDisks {
		return fmt.Errorf("httpsboot: an erase names 1 to %d disks", MaxEraseDisks)
	}
	seen := map[string]bool{}
	for _, disk := range disks {
		if err := disk.validate(); err != nil {
			return err
		}
		if seen[disk.Serial] {
			return errors.New("httpsboot: an erase names each disk once")
		}
		seen[disk.Serial] = true
	}
	return nil
}

func (c EraseConfig) validate(served bool) error {
	switch {
	case c.Version != EraseConfigVersion:
		return errors.New("httpsboot: the erase config version is not " + EraseConfigVersion)
	case !ValidWindowKey(c.Operation):
		return errors.New("httpsboot: the erase config operation is not a window key")
	case !systemUUID.MatchString(c.SystemUUID):
		return errors.New("httpsboot: the erase config system UUID is not a lowercase UUID")
	case c.LimitSeconds <= 0 || c.LimitSeconds > int64(MaxEraseWindow/time.Second):
		return errors.New("httpsboot: the erase config time limit is not positive or is over the longest erase window")
	}
	if err := ValidateEraseDisks(c.Disks); err != nil {
		return err
	}
	if served {
		if c.Status == nil {
			return errors.New("httpsboot: the served erase config has no status URL")
		}
		if _, file, err := parseEndpointURL(c.Status.URL); err != nil || file != WindowStatusFile {
			return errors.New("httpsboot: the erase config status URL is not a window status URL")
		}
	} else if c.Status != nil {
		return errors.New("httpsboot: the worker's erase config carries no status URL; the endpoint sets it")
	}
	if err := validRoot(c.TrustPEM); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > MaxEraseConfigBytes {
		return fmt.Errorf("httpsboot: the erase config is over %d bytes", MaxEraseConfigBytes)
	}
	return nil
}

func (c EraseConfig) Validate() error { return c.validate(true) }

func (c EraseConfig) ValidateRendered() error {
	if err := c.validate(false); err != nil {
		return err
	}
	widest := c.WithStatus(netip.AddrFrom4([4]byte{255, 255, 255, 255}), strings.Repeat("0", 64))
	if data, _ := json.Marshal(widest); len(data) > MaxEraseConfigBytes {
		return fmt.Errorf("httpsboot: the served erase config would be over %d bytes", MaxEraseConfigBytes)
	}
	return nil
}

func (c EraseConfig) WithStatus(addr netip.Addr, capability string) EraseConfig {
	c.Status = &StatusConfig{URL: StatusURL(addr, capability)}
	return c
}

func eraseConfigAt(stored []byte, expires, now time.Time) ([]byte, error) {
	config, err := DecodeEraseConfig(bytes.NewReader(stored))
	if err != nil {
		return nil, err
	}
	config.LimitSeconds = min(config.LimitSeconds, int64(expires.Add(-EraseMargin).Sub(now)/time.Second))
	if err := config.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(config)
}

func DecodeEraseConfig(r io.Reader) (EraseConfig, error) {
	var config EraseConfig
	if err := decodeStrict(r, MaxEraseConfigBytes, &config); err != nil {
		return EraseConfig{}, err
	}
	return config, config.Validate()
}

func (r OpenRequest) validateErase(key string) error {
	switch {
	case r.Erase == nil:
		return errors.New("httpsboot: an erase window carries an erase config")
	case r.RequireDiskBoot:
		return errors.New("httpsboot: erase windows do not boot the installed disk")
	case r.Config != (InstallConfig{}) || r.BurnIn != nil || r.Wipe != nil || r.ImageDigest != "":
		return errors.New("httpsboot: an erase window carries no other config and no image digest")
	case len(r.MACs) != 1:
		return errors.New("httpsboot: an erase window serves exactly one MAC")
	case !validDigest(r.InstallerDigest):
		return errors.New("httpsboot: the window installer digest is not sha256:<hex>")
	case r.Erase.Operation != key:
		return errors.New("httpsboot: the window config names another operation")
	}
	return r.Erase.ValidateRendered()
}

// Validate checks an erase post's form.
func (p ErasePost) Validate() error {
	if !hex16.MatchString(p.Run) {
		return errors.New("httpsboot: an erase post names its run as 16 lowercase hex characters")
	}
	switch p.State {
	case EraseReady, EraseRunning, EraseDone:
		if p.Code != "" {
			return errors.New("httpsboot: only a failed erase names a code")
		}
		if len(p.Disks) == 0 {
			return errors.New("httpsboot: an erase post lists its disks")
		}
	case InstallerFailed:
		if !statusCode.MatchString(p.Code) {
			return errors.New("httpsboot: a failed erase names a [a-z-]{1,32} code")
		}
	default:
		return errors.New("httpsboot: an erase post is ready, erasing, erased or failed")
	}
	if p.BootEntries != nil {
		if p.State != EraseDone {
			return errors.New("httpsboot: only a finished erase says what it did with boot entries")
		}
		if err := p.BootEntries.Validate(); err != nil {
			return err
		}
	}
	if p.UnplannedDisk != nil {
		if p.State != InstallerFailed || p.Code != EraseCodeUnplanned {
			return errors.New("httpsboot: only an erase that failed with " + EraseCodeUnplanned + " names an unplanned disk")
		}
		if err := p.UnplannedDisk.Validate(); err != nil {
			return err
		}
	}
	planned := make([]EraseDisk, 0, len(p.Disks))
	for _, disk := range p.Disks {
		planned = append(planned, EraseDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Method: disk.Method, Verify: disk.Verify, Samples: disk.Samples})
		switch {
		case disk.WrittenBytes < 0 || disk.WrittenBytes > disk.SizeBytes || disk.VerifiedBytes < 0 || disk.VerifiedBytes > disk.WrittenBytes:
			return errors.New("httpsboot: an erased disk verified more than it wrote, or wrote more than its size")
		case disk.VerifiedBytes > disk.VerifyBytes():
			return errors.New("httpsboot: an erased disk verified more than its check reads")
		case disk.VerifiedBytes > 0 && disk.WrittenBytes != disk.SizeBytes:
			return errors.New("httpsboot: an erased disk is read back only once all of it is written")
		case p.State == EraseReady && disk.WrittenBytes != 0:
			return errors.New("httpsboot: a ready erase has written nothing")
		case p.State == EraseDone && !disk.Complete():
			return errors.New("httpsboot: a finished erase erased every byte of every disk and read back all its check reads")
		}
	}
	if len(planned) == 0 {
		return nil
	}
	return ValidateEraseDisks(planned)
}

// DecodeErasePost strictly decodes and validates an erase post.
func DecodeErasePost(r io.Reader) (ErasePost, error) {
	var post ErasePost
	if err := decodeStrict(r, MaxErasePostBytes, &post); err != nil {
		return ErasePost{}, err
	}
	return post, post.Validate()
}

// NewEraseRun returns a random name for one start of the installer.
func NewEraseRun() (string, error) {
	secret, err := NewSecret()
	if err != nil {
		return "", err
	}
	return secret[:16], nil
}

func sameEraseDisks(a, b []ErasedDisk) bool {
	return slices.EqualFunc(a, b, func(a, b ErasedDisk) bool {
		return a.Serial == b.Serial && a.SizeBytes == b.SizeBytes && a.Method == b.Method && a.Verify == b.Verify && a.Samples == b.Samples
	})
}

func eraseAdvances(from, to []ErasedDisk) bool {
	for index := range from {
		if to[index].WrittenBytes < from[index].WrittenBytes || to[index].VerifiedBytes < from[index].VerifiedBytes {
			return false
		}
	}
	return true
}

// Clone returns a copy that shares nothing with s.
func (s EraseStatus) Clone() EraseStatus {
	s.Disks, s.AuthorizedAt, s.LastStatusAt = slices.Clone(s.Disks), cloneTime(s.AuthorizedAt), cloneTime(s.LastStatusAt)
	return s
}

func decideEraseStatus(found *Window, body []byte, readErr error, now time.Time) (statusAnswer, bool) {
	post, decodeErr := DecodeErasePost(bytes.NewReader(body))
	if readErr != nil || decodeErr != nil {
		return statusAnswer{code: http.StatusBadRequest, message: "the status does not validate"}, false
	}
	erase := found.Erase
	final := erase.State == EraseDone || erase.State == InstallerFailed
	// The boot entries and the unplanned disk may be missing on either side
	// of a repeat: the installer posts the erase without them to an endpoint
	// process that does not know them, and an older one drops them from the
	// window.
	same := post.State == erase.State && post.Code == erase.Code && slices.Equal(post.Disks, erase.Disks) &&
		(post.BootEntries == nil || found.BootEntries == nil || post.BootEntries.Equal(*found.BootEntries)) &&
		(post.UnplannedDisk == nil || found.UnplannedDisk == nil || *post.UnplannedDisk == *found.UnplannedDisk)
	conflict := func(message string) (statusAnswer, bool) {
		return statusAnswer{code: http.StatusConflict, message: message}, false
	}
	switch {
	case erase.Run != "" && post.Run != erase.Run:
		return conflict("another start of the installer holds the window")
	case final && same:
		return statusAnswer{code: http.StatusNoContent}, false
	case final:
		return conflict("the erase's state is final")
	case erase.State != "" && len(post.Disks) > 0 && (!sameEraseDisks(erase.Disks, post.Disks) || !eraseAdvances(erase.Disks, post.Disks)):
		return conflict("the erase names other disks, methods or checks than it was ready for, or lost progress")
	case post.State == EraseReady && erase.State == EraseRunning:
		return conflict("the erase is already running")
	case post.State == EraseReady && erase.State == EraseReady && erase.AuthorizedAt == nil:
		return statusAnswer{code: http.StatusAccepted}, false
	case post.State == EraseReady && erase.State == EraseReady:
		return statusAnswer{code: http.StatusNoContent}, false
	case post.State != EraseReady && post.State != InstallerFailed && erase.AuthorizedAt == nil:
		return conflict("the erase is not authorized")
	}
	changed := post.State != erase.State
	if len(post.Disks) == 0 {
		post.Disks = erase.Disks
	}
	erase.Run, erase.State, erase.Code, erase.Disks, erase.LastStatusAt = post.Run, post.State, post.Code, post.Disks, stamp(now)
	found.BootEntries, found.UnplannedDisk = post.BootEntries, post.UnplannedDisk
	answer := statusAnswer{code: http.StatusNoContent}
	if post.State == EraseReady {
		answer.code = http.StatusAccepted
	}
	if changed {
		answer.event = map[string]string{"event": "erase-status", "window": found.Key, "state": post.State}
		if post.Code != "" {
			answer.event["code"] = post.Code
		}
		post.UnplannedDisk.event(answer.event)
	}
	return answer, true
}

func (i *installs) authorizeErase(w http.ResponseWriter, r *http.Request, arrived time.Time, key string) {
	var grant EraseAuthorization
	if err := decodeStrict(r.Body, 2048, &grant); err != nil {
		http.Error(w, "invalid erase authorization", http.StatusBadRequest)
		return
	}
	now := i.server.now()
	owner := DiskBootConfirmation{Operation: grant.Operation, Fence: grant.Fence, BootSecretSHA256: grant.BootSecretSHA256}
	var authorized bool
	found, err := i.settle(r.Context(), arrived, key, func(found *Window) bool {
		erase := found.Erase
		authorized = found.ReportOpen(now) && erase != nil && owns(owner, *found) && grant.Run != "" && grant.Run == erase.Run &&
			(erase.State == EraseReady || (erase.State == EraseRunning && erase.AuthorizedAt != nil))
		if !authorized || erase.AuthorizedAt != nil {
			return false
		}
		erase.AuthorizedAt = stamp(now)
		return true
	}, func() bool { return !authorized })
	switch {
	case err != nil && !errors.Is(err, ErrStoreNotFound):
		storeFailed(w)
	case err != nil || !authorized:
		http.Error(w, "the authorization does not match a live window whose installer is ready", http.StatusConflict)
	default:
		i.options.Event(map[string]string{"event": "erase-authorized", "window": key, "device": found.Device})
		w.WriteHeader(http.StatusNoContent)
	}
}
