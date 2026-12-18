package httpsboot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"k8s.io/utils/ptr"
)

const (
	WindowKindWipe    = "wipe"
	WipeConfigVersion = "fleet.datumapis.com/wipe-config/v1"

	MaxWipeDisks            = 8
	MaxWipeSignatures       = 32
	MaxWipeStatusSignatures = 128
	MaxWipeConfigBytes      = 8 << 10
	MaxWipeStatusBytes      = 8 << 10
	MaxWipeSignatureChars   = 32
)

type WipeConfig struct {
	Version       string        `json:"version"`
	Operation     string        `json:"operation"`
	SystemUUID    string        `json:"systemUUID"`
	InstallTarget string        `json:"installTarget"`
	Disks         []string      `json:"disks"`
	Status        *StatusConfig `json:"status,omitempty"`
	TrustPEM      string        `json:"trustPEM"`
}

type WipedDisk struct {
	Serial    string   `json:"serial"`
	SizeBytes int64    `json:"sizeBytes"`
	Device    string   `json:"device"`
	Found     []string `json:"found,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	BootEntry string   `json:"bootEntry,omitempty"`
	// FoundDropped and RemovedDropped count the kinds the status signature
	// limit left out of Found and Removed. Nil means nobody recorded it, so
	// the list may be trimmed.
	FoundDropped   *int32 `json:"foundDropped,omitempty"`
	RemovedDropped *int32 `json:"removedDropped,omitempty"`
}

var (
	deviceNumber  = regexp.MustCompile(`^[0-9]{1,4}:[0-9]{1,7}$`)
	bootEntry     = regexp.MustCompile(`^[0-9A-F]{4}$`)
	signatureKind = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)
)

func (c WipeConfig) validate(served bool) error {
	switch {
	case c.Version != WipeConfigVersion:
		return errors.New("httpsboot: the wipe config version is not " + WipeConfigVersion)
	case !ValidWindowKey(c.Operation):
		return errors.New("httpsboot: the wipe config operation is not a window key")
	case !systemUUID.MatchString(c.SystemUUID):
		return errors.New("httpsboot: the wipe config system UUID is not a lowercase UUID")
	case !diskSerial.MatchString(c.InstallTarget):
		return errors.New("httpsboot: the wipe config install target serial is not [A-Za-z0-9._-]{1,56}")
	case len(c.Disks) == 0 || len(c.Disks) > MaxWipeDisks:
		return fmt.Errorf("httpsboot: a wipe names 1 to %d disks", MaxWipeDisks)
	}
	if err := WipeDisks(c.InstallTarget, c.Disks); err != nil {
		return err
	}
	if served {
		if c.Status == nil {
			return errors.New("httpsboot: the served wipe config has no status URL")
		}
		if _, file, err := parseEndpointURL(c.Status.URL); err != nil || file != WindowStatusFile {
			return errors.New("httpsboot: the wipe config status URL is not a window status URL")
		}
	} else if c.Status != nil {
		return errors.New("httpsboot: the worker's wipe config carries no status URL; the endpoint sets it")
	}
	if err := validRoot(c.TrustPEM); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil || len(data) > MaxWipeConfigBytes {
		return fmt.Errorf("httpsboot: the wipe config is over %d bytes", MaxWipeConfigBytes)
	}
	return nil
}

func WipeSignatureLimit(disks int) int {
	if disks < 1 {
		return MaxWipeSignatures
	}
	return min(MaxWipeSignatures, MaxWipeStatusSignatures/(2*disks))
}

func WipeDisks(installTarget string, disks []string) error {
	seen := map[string]bool{}
	for _, serial := range disks {
		switch {
		case !diskSerial.MatchString(serial):
			return errors.New("httpsboot: a wiped disk serial is not [A-Za-z0-9._-]{1,56}")
		case serial == installTarget:
			return errors.New("httpsboot: a wipe never names the install target")
		case seen[serial]:
			return errors.New("httpsboot: a wipe names each disk once")
		}
		seen[serial] = true
	}
	return nil
}

func (c WipeConfig) Validate() error { return c.validate(true) }

func (c WipeConfig) ValidateRendered() error {
	if err := c.validate(false); err != nil {
		return err
	}
	widest := c.WithStatus(netip.AddrFrom4([4]byte{255, 255, 255, 255}), strings.Repeat("0", 64))
	if data, _ := json.Marshal(widest); len(data) > MaxWipeConfigBytes {
		return fmt.Errorf("httpsboot: the served wipe config would be over %d bytes", MaxWipeConfigBytes)
	}
	return nil
}

func (c WipeConfig) WithStatus(addr netip.Addr, capability string) WipeConfig {
	c.Status = &StatusConfig{URL: StatusURL(addr, capability)}
	return c
}

func DecodeWipeConfig(r io.Reader) (WipeConfig, error) {
	var config WipeConfig
	if err := decodeStrict(r, MaxWipeConfigBytes, &config); err != nil {
		return WipeConfig{}, err
	}
	return config, config.Validate()
}

func ConfigVersion(data []byte) (string, error) {
	var peek struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &peek); err != nil {
		return "", errors.New("httpsboot: the config is not a JSON object")
	}
	return peek.Version, nil
}

func (d WipedDisk) Validate() error {
	switch {
	case !diskSerial.MatchString(d.Serial):
		return errors.New("httpsboot: a wiped disk serial is not [A-Za-z0-9._-]{1,56}")
	case d.SizeBytes <= 0:
		return errors.New("httpsboot: a wiped disk has no size")
	case !deviceNumber.MatchString(d.Device):
		return errors.New("httpsboot: a wiped disk's device number is not major:minor")
	case d.BootEntry != "" && !bootEntry.MatchString(d.BootEntry):
		return errors.New("httpsboot: a wiped disk's boot entry is not four uppercase hex digits")
	case len(d.Found) > MaxWipeSignatures || len(d.Removed) > MaxWipeSignatures:
		return fmt.Errorf("httpsboot: a wiped disk lists at most %d signatures found and removed", MaxWipeSignatures)
	case ptr.Deref(d.FoundDropped, 0) < 0 || ptr.Deref(d.RemovedDropped, 0) < 0:
		return errors.New("httpsboot: a wiped disk's count of dropped signatures is negative")
	}
	for _, kind := range slices.Concat(d.Found, d.Removed) {
		if !signatureKind.MatchString(kind) {
			return errors.New("httpsboot: a wiped disk's signature is not [A-Za-z0-9_.-]{1,32}")
		}
	}
	return nil
}

const (
	WipeCodeFailed           = "wipe-failed"
	WipeCodeSignaturesRemain = "wipe-signatures-remain"
	WipeCodeRefusedAfterWipe = "wipe-refused-after-wipe"
)

func WipeMayHaveChanged(code string) bool {
	return code == WipeCodeFailed || code == WipeCodeSignaturesRemain || code == WipeCodeRefusedAfterWipe
}

func validWiped(wiped []WipedDisk) error {
	if len(wiped) > MaxWipeDisks {
		return fmt.Errorf("httpsboot: a status lists at most %d wiped disks", MaxWipeDisks)
	}
	seen, booted := map[string]bool{}, false
	for _, disk := range wiped {
		if err := disk.Validate(); err != nil {
			return err
		}
		if disk.BootEntry != "" && booted {
			return errors.New("httpsboot: at most one wiped disk holds the first boot entry")
		}
		booted = booted || disk.BootEntry != ""
		if seen[disk.Serial] {
			return errors.New("httpsboot: a status lists each wiped disk once")
		}
		seen[disk.Serial] = true
	}
	return nil
}

func (r OpenRequest) validateWipe(key string) error {
	switch {
	case r.Wipe == nil:
		return errors.New("httpsboot: a wipe window carries a wipe config")
	case r.RequireDiskBoot:
		return errors.New("httpsboot: wipe windows do not boot the installed disk")
	case r.Config != (InstallConfig{}) || r.BurnIn != nil || r.Erase != nil || r.ImageDigest != "":
		return errors.New("httpsboot: a wipe window carries no install, erase or burn-in config and no image digest")
	case !validDigest(r.InstallerDigest):
		return errors.New("httpsboot: the window installer digest is not sha256:<hex>")
	case r.Wipe.Operation != key:
		return errors.New("httpsboot: the window config names another operation")
	}
	return r.Wipe.ValidateRendered()
}
