package httpsboot

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestEvidenceClientNamesABootstrapMismatch: the endpoint's 400 for bootstrap
// data that does not match its digest is ErrBootstrapMismatch, and still
// ErrWindowInvalid; any other 400 is not ErrBootstrapMismatch. No error
// quotes the bootstrap data.
func TestEvidenceClientNamesABootstrapMismatch(t *testing.T) {
	ca := newAuthority(t)
	f := newInstallFixture(t, func(o *InstallOptions) { o.RootPEM = ca.pem })
	f.root = string(ca.pem)
	_, evidence := tlsBootService(t, f.server, ca.leaf(t, "127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	client := evidenceClient(t, f, evidence.URL, ca.pem, tokenFile(t))
	ctx := context.Background()

	request := f.bootstrapRequest(512)
	request.Config.Bootstrap.Data = bytes.Replace(request.Config.Bootstrap.Data, []byte("x"), []byte("y"), 1)
	_, err := client.OpenWindow(ctx, WindowKey(request.Operation), request)
	if !errors.Is(err, ErrBootstrapMismatch) || !errors.Is(err, ErrWindowInvalid) {
		t.Fatalf("a mismatched bootstrap open: %v", err)
	}
	if strings.Contains(err.Error(), userDataMarker) {
		t.Fatalf("the error quotes the bootstrap data: %v", err)
	}

	otherRoot := f.bootstrapRequest(512)
	otherRoot.Config.TrustPEM = contractRoot(t)
	if _, err := client.OpenWindow(ctx, WindowKey(otherRoot.Operation), otherRoot); !errors.Is(err, ErrWindowInvalid) || errors.Is(err, ErrBootstrapMismatch) {
		t.Fatalf("another 400: %v", err)
	}

	if _, err := client.OpenWindow(ctx, WindowKey(request.Operation), f.bootstrapRequest(512)); err != nil {
		t.Fatalf("a matching bootstrap open: %v", err)
	}
}

func TestWindowErrorNeedsTheBootstrapBodyExactly(t *testing.T) {
	for body, want := range map[string]bool{
		BootstrapMismatchMessage + "\n":          true,
		BootstrapMismatchMessage:                 true,
		"the window request does not validate\n": false,
		BootstrapMismatchMessage + " again\n":    false,
		"":                                       false,
	} {
		if got := errors.Is(windowError(400, "", []byte(body)), ErrBootstrapMismatch); got != want {
			t.Errorf("body %q: mismatch %v, want %v", body, got, want)
		}
	}
	if errors.Is(windowError(400, RefusalOtherInstaller, []byte(BootstrapMismatchMessage)), ErrBootstrapMismatch) {
		t.Error("a 400 with a refusal header is a bootstrap mismatch")
	}
	if errors.Is(windowError(409, "", []byte(BootstrapMismatchMessage)), ErrBootstrapMismatch) {
		t.Error("a 409 is a bootstrap mismatch")
	}
}
