package registration

import (
	"strings"
	"testing"
)

func TestParseCompletionBinding(t *testing.T) {
	const raw = `{"authority":"example","projects":"a,b","projectUID":"p","namespace":"default","deviceName":"device","deviceUID":"d","claimName":"claim","serial":"serial","systemUUID":"aaaa1000-0000-4000-8000-000000000001"}`
	parse := func(input string) (CompletionBinding, error) {
		return ParseCompletionBinding(input, "example", []string{"a", "b"})
	}
	if binding, err := parse(""); err != nil || binding != (CompletionBinding{}) {
		t.Fatal("omitting the argument must disable completion")
	}
	if binding, err := parse(raw); err != nil || binding.Serial != "serial" {
		t.Fatalf("valid binding: %v", err)
	}
	for _, change := range [][2]string{{`"serial":"serial",`, ``}, {`"serial":"serial"`, `"serial":"serial","serial":"other"`}, {`"serial":`, `"Serial":`}, {`"example"`, `"other"`}, {`"a,b"`, `"b,a"`}, {`"default"`, `"other"`}, {`aaaa1000`, `AAAA1000`}, {`}`, `,"extra":"x"}`}, {`}`, `} {}`}} {
		if _, err := parse(strings.Replace(raw, change[0], change[1], 1)); err == nil {
			t.Errorf("accepted replacement %q -> %q", change[0], change[1])
		}
	}
}
