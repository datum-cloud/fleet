package httpsboot

import (
	"os"
	"testing"
)

// TestBuildCarriesTheLinkedDigests is run by
// hack/boot-https/test-published-digests.sh with the link flags the site
// image's Dockerfile passes, so a renamed variable fails a test instead of
// publishing a site that expects nothing.
func TestBuildCarriesTheLinkedDigests(t *testing.T) {
	want := BuildDigests{Loader: os.Getenv("FLEET_TEST_LOADER_DIGEST"), Installer: os.Getenv("FLEET_TEST_INSTALLER_DIGEST"), BurnIn: os.Getenv("FLEET_TEST_BURNIN_DIGEST")}
	if got := Build(); got != want {
		t.Fatalf("the binary carries %+v, and was linked with %+v", got, want)
	}
}
