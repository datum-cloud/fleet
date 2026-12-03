package guestbootstrap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegularFileCannotMasqueradeAsOpticalMedium(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sr1")
	raw, e := Encode(fixture(t))
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if _, _, e = (blockMedium{f}).metadata(); e == nil {
		t.Fatal("regular file accepted as optical device")
	}
}
