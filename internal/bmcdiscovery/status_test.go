package bmcdiscovery

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/redfish"
)

// Recorded reset types stay within the Device schema: distinct, nonempty
// values of at most 63 characters. More than 16 distinct values are unknown,
// not a partial list, because a partial list would refuse an offered action.
func TestResetTypesStayWithinTheSchema(t *testing.T) {
	in := []string{"On", " On ", "", "  ", strings.Repeat("x", 80)}
	for i := range 14 {
		in = append(in, fmt.Sprintf("Vendor%d", i))
	}
	got, reason, _ := resetTypes(in, nil)
	if len(got) != 16 || !slices.Equal(got[:2], []string{"On", strings.Repeat("x", 63)}) || got[15] != "Vendor13" || reason != "" {
		t.Fatalf("resetTypes = %v, %s", got, reason)
	}
	got, reason, _ = resetTypes(append(in, "Vendor14"), nil)
	if got != nil || reason != ReasonTooManyResetTypes {
		t.Fatalf("17 values = %v, %s", got, reason)
	}
}

// Unknown stays nil and offers-none stays empty. A list of only blanks was
// advertised but is unusable, so it is unknown rather than offers-none.
func TestResetTypesKeepUnknownApartFromNone(t *testing.T) {
	if got, reason, _ := resetTypes(nil, nil); got != nil || reason != "" {
		t.Fatalf("no list = %#v, %s", got, reason)
	}
	if got, reason, _ := resetTypes([]string{}, nil); got == nil || len(got) != 0 || reason != "" {
		t.Fatalf("empty list = %#v, %s", got, reason)
	}
	if got, reason, _ := resetTypes([]string{"", " "}, nil); got != nil || reason != ReasonResetActionMalformed {
		t.Fatalf("blank list = %#v, %s", got, reason)
	}
	for err, want := range map[error]string{
		redfish.ErrUnsupported:    ReasonResetActionMalformed,
		redfish.Status{Code: 404}: ReasonActionInfoNotFound,
		redfish.ErrMalformed:      ReasonActionInfoMalformed,
		redfish.Status{Code: 503}: ReasonActionInfoUnreadable,
		fmt.Errorf("timeout"):     ReasonActionInfoUnreadable,
	} {
		if got, reason, _ := resetTypes([]string{"On"}, err); got != nil || reason != want {
			t.Fatalf("%v = %#v, %s; want %s", err, got, reason, want)
		}
	}
}
