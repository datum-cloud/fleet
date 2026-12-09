package bmcdiscovery

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/redfish"
)

// Recorded reset types stay within the Device schema: distinct, nonempty
// values of at most 63 characters. More than 16 distinct values are unobserved,
// not a partial list, because a partial list would refuse an offered action.
func TestResetTypesStayWithinTheSchema(t *testing.T) {
	in := []string{"On", " On ", "", "  ", strings.Repeat("x", 80)}
	for i := range 14 {
		in = append(in, fmt.Sprintf("Vendor%d", i))
	}
	got, observed, reason, _ := resetTypes(in, true, nil)
	if len(got) != 16 || !slices.Equal(got[:2], []string{"On", strings.Repeat("x", 63)}) || got[15] != "Vendor13" || !observed || reason != "" {
		t.Fatalf("resetTypes = %v, %s", got, reason)
	}
	got, observed, reason, _ = resetTypes(append(in, "Vendor14"), true, nil)
	if got != nil || observed || reason != ReasonTooManyResetTypes {
		t.Fatalf("17 values = %v, %s", got, reason)
	}
}

// Only an advertised list read without error is observed, even when empty.
// A list of only blanks was advertised but is unusable, so it is unobserved.
func TestResetTypesObservedOnlyForAnAdvertisedList(t *testing.T) {
	if got, observed, reason, _ := resetTypes(nil, false, nil); got != nil || observed || reason != "" {
		t.Fatalf("no list = %v, %v, %s", got, observed, reason)
	}
	if got, observed, reason, _ := resetTypes(nil, true, nil); len(got) != 0 || !observed || reason != "" {
		t.Fatalf("empty list = %v, %v, %s", got, observed, reason)
	}
	if got, observed, reason, _ := resetTypes([]string{"", " "}, true, nil); got != nil || observed || reason != ReasonResetActionMalformed {
		t.Fatalf("blank list = %v, %v, %s", got, observed, reason)
	}
	for err, want := range map[error]string{
		redfish.ErrUnsupported:    ReasonResetActionMalformed,
		redfish.Status{Code: 404}: ReasonActionInfoNotFound,
		redfish.ErrMalformed:      ReasonActionInfoMalformed,
		redfish.Status{Code: 503}: ReasonActionInfoUnreadable,
		fmt.Errorf("timeout"):     ReasonActionInfoUnreadable,
	} {
		if got, observed, reason, _ := resetTypes([]string{"On"}, true, err); got != nil || observed || reason != want {
			t.Fatalf("%v = %v, %v, %s; want %s", err, got, observed, reason, want)
		}
	}
}
