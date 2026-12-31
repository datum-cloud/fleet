package httpsboot

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// EraseCodeUnplanned is the code of an erase the installer refused because
// the server holds a disk its plan does not name. Only a failed erase post
// with it names an UnplannedDisk.
const EraseCodeUnplanned = "erase-disk-unplanned"

// Transports an UnplannedDisk names. Empty says the installer could not tell.
const (
	TransportNVMe = "nvme"
	TransportSATA = "sata"
	TransportUSB  = "usb"
)

// MaxUnplannedText bounds the serial, model and vendor of an UnplannedDisk.
const MaxUnplannedText = 64

var (
	unplannedDevice = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,31}$`)
	unplannedText   = regexp.MustCompile(`^[A-Za-z0-9._:+/()# -]{1,64}$`)
)

// UnplannedDisk is the device that stopped an erase because its plan does not
// name it. Device is its kernel name: a block device such as sda or nvme2n1,
// or an NVMe controller such as nvme3 that shows no namespace. SizeBytes is
// zero when the installer read no size, as for a controller. Serial, Model and
// Vendor are what sysfs shows, and are empty when it shows nothing usable.
type UnplannedDisk struct {
	Device    string `json:"device"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Serial    string `json:"serial,omitempty"`
	Model     string `json:"model,omitempty"`
	Vendor    string `json:"vendor,omitempty"`
	Transport string `json:"transport,omitempty"`
}

// Clone returns a copy that shares nothing with d.
func (d *UnplannedDisk) Clone() *UnplannedDisk {
	if d == nil {
		return nil
	}
	copied := *d
	return &copied
}

// Validate checks the record's form.
func (d UnplannedDisk) Validate() error {
	switch {
	case !unplannedDevice.MatchString(d.Device):
		return errors.New("httpsboot: an unplanned disk names its device by kernel name")
	case d.SizeBytes < 0:
		return errors.New("httpsboot: an unplanned disk's size is not negative")
	case d.Serial != "" && !unplannedText.MatchString(d.Serial):
		return errors.New("httpsboot: an unplanned disk's serial is 1 to 64 plain characters")
	case d.Model != "" && !unplannedText.MatchString(d.Model):
		return errors.New("httpsboot: an unplanned disk's model is 1 to 64 plain characters")
	case d.Vendor != "" && !unplannedText.MatchString(d.Vendor):
		return errors.New("httpsboot: an unplanned disk's vendor is 1 to 64 plain characters")
	case d.Transport != "" && d.Transport != TransportNVMe && d.Transport != TransportSATA && d.Transport != TransportUSB:
		return errors.New("httpsboot: an unplanned disk's transport is nvme, sata, usb or empty")
	}
	return nil
}

// UnplannedText is value as an UnplannedDisk may carry it: its runs of white
// space made one space and cut to MaxUnplannedText. It is empty when what is
// left holds a character the record does not take.
func UnplannedText(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > MaxUnplannedText {
		value = strings.TrimSpace(value[:MaxUnplannedText])
	}
	if !unplannedText.MatchString(value) {
		return ""
	}
	return value
}

// Describe names the device for a person: its kernel name, then whatever else
// the record holds.
func (d UnplannedDisk) Describe() string {
	parts := []string{d.Device}
	if d.Transport != "" {
		parts = append(parts, d.Transport)
	}
	if d.SizeBytes > 0 {
		parts = append(parts, strconv.FormatInt(d.SizeBytes, 10)+" bytes")
	}
	if d.Serial != "" {
		parts = append(parts, `serial "`+d.Serial+`"`)
	}
	if model := strings.TrimSpace(d.Vendor + " " + d.Model); model != "" {
		parts = append(parts, `model "`+model+`"`)
	}
	return strings.Join(parts, ", ")
}

// event adds the record to an erase-status event. Its keys start with disk,
// because device names the Fleet Device in the endpoint's events.
func (d *UnplannedDisk) event(fields map[string]string) {
	if d == nil {
		return
	}
	fields["disk"] = d.Device
	for name, value := range map[string]string{"diskSerial": d.Serial, "diskModel": d.Model, "diskVendor": d.Vendor, "diskTransport": d.Transport} {
		if value != "" {
			fields[name] = value
		}
	}
	if d.SizeBytes > 0 {
		fields["diskSizeBytes"] = strconv.FormatInt(d.SizeBytes, 10)
	}
}
