package guestinstall

import "testing"

func TestDeliveryRejectsBIOSProfile(t *testing.T) {
	doc, bootstrap := fixture(t)
	doc.Config.Firmware = "bios"
	doc.Expected.Firmware = "bios"
	if _, err := doc.Validate(bootstrap); err == nil {
		t.Fatalf("unsupported guest profile accepted: %v", err)
	}
}
