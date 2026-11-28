package bmcdiscovery

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Recorded reset types stay within the Device schema: at most 16 distinct,
// nonempty values of at most 63 characters each.
func TestResetTypesStayWithinTheSchema(t *testing.T) {
	in := []string{"On", " On ", "", "  ", strings.Repeat("x", 80)}
	for i := range 20 {
		in = append(in, fmt.Sprintf("Vendor%d", i))
	}
	got := resetTypes(in)
	if len(got) != 16 || !slices.Equal(got[:2], []string{"On", strings.Repeat("x", 63)}) || got[15] != "Vendor13" {
		t.Fatalf("resetTypes = %v", got)
	}
}
