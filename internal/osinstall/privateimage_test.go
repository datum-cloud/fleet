package osinstall

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
)

func privateFixture(t *testing.T, url string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.windowImage = f.image
	f.config.Image.URL = url
	return f
}

func windowImageURL() string {
	return httpsboot.WindowImageURL(netip.MustParseAddr(endpointIP), capability)
}

func TestAPrivateImageIsFetchedFromTheWindowWithTheBootRoot(t *testing.T) {
	f := privateFixture(t, windowImageURL())
	installer := f.installer()
	installer.Image = newClient(newPKI(t, nil, nil).pool, f.dial, 0)
	if err := installer.Install(t.Context(), f.cmdline()); err != nil {
		t.Fatalf("install: %v\n%s", err, f.log.String())
	}
	want := []httpsboot.InstallerStatus{{State: httpsboot.InstallerStarted}, {State: httpsboot.InstallerWritten}}
	if fmt.Sprint(f.statuses) != fmt.Sprint(want) || f.windowGets != 1 || f.imageGets != 0 {
		t.Fatalf("statuses %v, %d window image fetches, %d mirror fetches", f.statuses, f.windowGets, f.imageGets)
	}
	if !bytes.Equal(f.host.target.data[:len(f.image)], f.image) {
		t.Fatal("the target does not hold the image")
	}
}

func TestAPrivateImageWithAnotherDigestWritesNothing(t *testing.T) {
	f := privateFixture(t, windowImageURL())
	f.windowImage = changedImage(f.image)
	err := f.run()
	f.assertFailed(err, CodeImageDigest)
	f.assertNoWrite()
	if f.windowGets == 0 {
		t.Fatal("the window image was never fetched")
	}
}

func TestAnImageURLOfAnotherWindowIsRefused(t *testing.T) {
	for name, url := range map[string]string{
		"another capability": httpsboot.WindowImageURL(netip.MustParseAddr(endpointIP), strings.Repeat("d", 64)),
		"another endpoint":   httpsboot.WindowImageURL(netip.MustParseAddr("192.0.2.11"), capability),
	} {
		t.Run(name, func(t *testing.T) {
			f := privateFixture(t, url)
			err := f.run()
			if !errors.Is(err, ErrNoStatus) || len(f.statuses) != 0 || f.windowGets != 0 {
				t.Fatalf("install returned %v with statuses %v", err, f.statuses)
			}
			f.assertNoWrite()
		})
	}
}
