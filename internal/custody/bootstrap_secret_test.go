package custody

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/sealed"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const cloudInitUserData = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleOnly ops@example\n"

func digestKey(t *testing.T) *sealed.DigestKey {
	t.Helper()
	key, err := sealed.NewDigestKey(bytes.Repeat([]byte{0x5a}, sealed.DigestKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// calls counts what the coordinator asks the API server for, by kind.
type calls struct {
	mu            sync.Mutex
	secretReads   int
	payloadCalls  int
	failSecret    error
	beforeCustody func(*ops.DeviceCustody) error
}

func (c *calls) secret() (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secretReads++
	return c.secretReads, c.failSecret
}

func (c *calls) payload() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payloadCalls++
}

func (c *calls) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secretReads, c.payloadCalls
}

func (c *calls) set(apply func(*calls)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	apply(c)
}

// bootstrapCoordinator is the environment's coordinator with a digest key,
// with Secrets admitted, behind a client that counts its Secret reads and
// sealed store calls.
func (e *env) bootstrapCoordinator(key *sealed.DigestKey) *calls {
	e.t.Helper()
	recorded := &calls{}
	base, err := client.NewWithWatch(e.config, client.Options{Scheme: e.scheme})
	if err != nil {
		e.t.Fatal(err)
	}
	api := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			switch object.(type) {
			case *corev1.Secret:
				if _, err := recorded.secret(); err != nil {
					return err
				}
			case *ops.SealedPayload:
				recorded.payload()
			}
			return c.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if _, ok := list.(*ops.SealedPayloadList); ok {
				recorded.payload()
			}
			return c.List(ctx, list, options...)
		},
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if _, ok := object.(*ops.SealedPayload); ok {
				recorded.payload()
			}
			return c.Create(ctx, object, options...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.DeleteOption) error {
			if _, ok := object.(*ops.SealedPayload); ok {
				recorded.payload()
			}
			return c.Delete(ctx, object, options...)
		},
		Update: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.UpdateOption) error {
			if custody, ok := object.(*ops.DeviceCustody); ok && custody.Spec.ActiveOperation != nil {
				recorded.mu.Lock()
				hook := recorded.beforeCustody
				recorded.beforeCustody = nil
				recorded.mu.Unlock()
				if hook != nil {
					if err := hook(custody); err != nil {
						return err
					}
				}
			}
			return c.Update(ctx, object, options...)
		},
	})
	e.coord = e.coordinator(api)
	e.coord.BootstrapKey = key
	e.coord.Config.AdmitBootstrapSecrets = true
	return recorded
}

func (e *env) cloudInitSecret(name string, kind corev1.SecretType, data map[string][]byte) *corev1.Secret {
	e.t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Type: kind, Data: data}
	if err := e.admin.Create(e.ctx, secret); err != nil {
		e.t.Fatal(err)
	}
	return secret
}

func (e *env) editSecret(name, userData string) *corev1.Secret {
	e.t.Helper()
	secret := &corev1.Secret{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, secret); err != nil {
		e.t.Fatal(err)
	}
	secret.Data = map[string][]byte{sealed.KeyCloudInitUserData: []byte(userData)}
	if err := e.admin.Update(e.ctx, secret); err != nil {
		e.t.Fatal(err)
	}
	return secret
}

func (e *env) copies(operation string) []ops.SealedPayload {
	e.t.Helper()
	var list ops.SealedPayloadList
	if err := e.admin.List(e.ctx, &list, client.InNamespace("default")); err != nil {
		e.t.Fatal(err)
	}
	return slices.DeleteFunc(list.Items, func(p ops.SealedPayload) bool { return p.Spec.OperationName != operation })
}

// expectedDigest is the digest the coordinator's key gives the Secret now.
func (e *env) expectedDigest(name string, key *sealed.DigestKey) string {
	e.t.Helper()
	secret := &corev1.Secret{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: name}, secret); err != nil {
		e.t.Fatal(err)
	}
	resolved, err := sealed.ResolveCloudInit(secret, key, "any")
	if err != nil {
		e.t.Fatal(err)
	}
	return resolved.Record.Digest
}

func named(secret, digest string) func(*ops.DeviceInstallationSpec) {
	return func(spec *ops.DeviceInstallationSpec) {
		spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: secret, Digest: digest}
	}
}

func userData(value string) map[string][]byte {
	return map[string][]byte{sealed.KeyCloudInitUserData: []byte(value)}
}

// TestBootstrapSecretRefusals: every installation whose Secret cannot be
// installed ends Failed with the design's reason and message, custody is
// untouched, and no sealed copy is left.
func TestBootstrapSecretRefusals(t *testing.T) {
	e := startEnv(t)
	n := 7000
	pinnedElsewhere := "sha256:" + strings.Repeat("0", 64)
	for name, tc := range map[string]struct {
		setup    func(e *env, device *inventory.Device, recorded *calls) string
		mutate   func(secret string) func(*ops.DeviceInstallationSpec)
		reason   string
		message  func(e *env, secret string) string
		resolved bool
	}{
		"no digest key": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.coord.BootstrapKey = nil
				e.cloudInitSecret("cloud-init-a", sealed.CloudInitSecretType, userData(cloudInitUserData))
				return "cloud-init-a"
			},
			reason:  ReasonBootstrapUnsupported,
			message: func(*env, string) string { return NoDigestKey },
		},
		"no such Secret": {
			setup:  func(*env, *inventory.Device, *calls) string { return "cloud-init-absent" },
			reason: sealed.ReasonBootstrapNotFound,
			message: func(_ *env, secret string) string {
				return `no Secret "` + secret + `" in namespace "default"; create it with type fleet.datumapis.com/cloud-init and a user-data key`
			},
		},
		"another type": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-c", corev1.SecretTypeOpaque, userData(cloudInitUserData))
				return "cloud-init-c"
			},
			reason: sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string {
				return `Secret "` + secret + `" is not of type fleet.datumapis.com/cloud-init; a Secret's type cannot be changed, so create a new one`
			},
		},
		"no user-data key": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-d", sealed.CloudInitSecretType, map[string][]byte{"userData": []byte(cloudInitUserData)})
				return "cloud-init-d"
			},
			reason:  sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string { return `Secret "` + secret + `" has no user-data key` },
		},
		"another key": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-e", sealed.CloudInitSecretType, map[string][]byte{sealed.KeyCloudInitUserData: []byte(cloudInitUserData), "network-config": []byte("version: 2\n")})
				return "cloud-init-e"
			},
			reason:  sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string { return `Secret "` + secret + `" holds a key other than user-data` },
		},
		"empty user-data": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-f", sealed.CloudInitSecretType, userData(""))
				return "cloud-init-f"
			},
			reason:  sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string { return `Secret "` + secret + `": user-data is empty` },
		},
		"not UTF-8": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-g", sealed.CloudInitSecretType, userData(cloudInitUserData+"\xff"))
				return "cloud-init-g"
			},
			reason:  sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string { return `Secret "` + secret + `": user-data is not UTF-8 text` },
		},
		"over 64 KiB": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-h", sealed.CloudInitSecretType, userData(strings.Repeat("x", sealed.MaxBytes+1)))
				return "cloud-init-h"
			},
			reason: sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string {
				return `Secret "` + secret + `": user-data is 65537 bytes; the limit is 65536`
			},
		},
		"too much escaping": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-i", sealed.CloudInitSecretType, userData(strings.Repeat("\x01", sealed.MaxBytes)))
				return "cloud-init-i"
			},
			reason: sealed.ReasonBootstrapInvalid,
			message: func(_ *env, secret string) string {
				return `Secret "` + secret + `": user-data holds too many characters that need escaping`
			},
		},
		"a pin on other content": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-j", sealed.CloudInitSecretType, userData(cloudInitUserData))
				return "cloud-init-j"
			},
			mutate: func(secret string) func(*ops.DeviceInstallationSpec) { return named(secret, pinnedElsewhere) },
			reason: sealed.ReasonBootstrapDigestMismatch,
			message: func(e *env, secret string) string {
				return `Secret "` + secret + `" is at ` + e.expectedDigest(secret, digestKey(e.t)) + `, not the pinned ` + pinnedElsewhere
			},
			resolved: true,
		},
		"Secrets not yet admitted": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.coord.Config.AdmitBootstrapSecrets = false
				e.cloudInitSecret("cloud-init-k", sealed.CloudInitSecretType, userData(cloudInitUserData))
				return "cloud-init-k"
			},
			reason:  ReasonBootstrapUnsupported,
			message: func(*env, string) string { return NoBootstrapSecretYet },
		},
		"a site that cannot carry payloads": {
			setup: func(e *env, device *inventory.Device, _ *calls) string {
				e.sites.mu.Lock()
				e.sites.noPayloads[device.Name] = true
				e.sites.mu.Unlock()
				e.cloudInitSecret("cloud-init-l", sealed.CloudInitSecretType, userData(cloudInitUserData))
				return "cloud-init-l"
			},
			reason:   ReasonBootstrapUnsupported,
			message:  func(*env, string) string { return "a site serving the Device cannot receive bootstrap data" },
			resolved: true,
		},
		"a sealed payload as well": {
			setup: func(e *env, _ *inventory.Device, _ *calls) string {
				e.cloudInitSecret("cloud-init-m", sealed.CloudInitSecretType, userData(cloudInitUserData))
				return "cloud-init-m"
			},
			mutate: func(secret string) func(*ops.DeviceInstallationSpec) {
				return func(spec *ops.DeviceInstallationSpec) {
					named(secret, "")(spec)
					spec.Bootstrap = &ops.SealedInput{Ref: "sealed-example", Digest: imageDigest}
				}
			},
			reason: ReasonServiceInstallInputs,
			message: func(*env, string) string {
				return "an installation names a bootstrap Secret or a sealed payload, not both"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := e.sub(t)
			n++
			device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
			recorded := e.bootstrapCoordinator(digestKey(t))
			secret := tc.setup(e, device, recorded)
			mutate := named(secret, "")
			if tc.mutate != nil {
				mutate = tc.mutate(secret)
			}
			fence := e.custody(device.Name).Spec.Fence
			operation := e.serviceInstallation(device, mutate)
			e.settle(device.Name)
			status := e.requirePhase(operation, ops.PhaseFailed, tc.reason)
			if want := tc.message(e, secret); status.Message != want {
				t.Fatalf("message = %q\nwant      %q", status.Message, want)
			}
			if strings.Contains(status.Message, "AAAA") {
				t.Fatal("the refusal quotes the Secret's content")
			}
			if (status.ResolvedBootstrap != nil) != tc.resolved {
				t.Fatalf("resolvedBootstrap = %+v, want resolved %v", status.ResolvedBootstrap, tc.resolved)
			}
			if status.ResolvedBootstrap != nil {
				if status.ResolvedBootstrap.SecretName != secret || status.ResolvedBootstrap.Digest != e.expectedDigest(secret, digestKey(t)) || status.ResolvedBootstrap.ResolvedAt.IsZero() {
					t.Fatalf("resolvedBootstrap = %+v", status.ResolvedBootstrap)
				}
			}
			if copies := e.copies(operation.Name); len(copies) != 0 {
				t.Fatalf("%d sealed copies remain", len(copies))
			}
			if name == "no digest key" || name == "Secrets not yet admitted" {
				if reads, _ := recorded.counts(); reads != 0 {
					t.Fatalf("the Secret was read %d times", reads)
				}
			}
			e.requireUntouched(device.Name, fence)
		})
	}

	t.Run("a Secret that cannot be read now waits, and is admitted once it can", func(t *testing.T) {
		e := e.sub(t)
		n++
		device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
		recorded := e.bootstrapCoordinator(digestKey(t))
		e.cloudInitSecret("cloud-init-wait", sealed.CloudInitSecretType, userData(cloudInitUserData))
		recorded.set(func(c *calls) { c.failSecret = apierrors.NewTimeoutError("etcd is slow", 1) })
		operation := e.serviceInstallation(device, named("cloud-init-wait", ""))
		outcome := e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhasePending, ReasonBootstrapUnavailable)
		if status.Message != `waiting: Secret "cloud-init-wait" in namespace "default" could not be read (Timeout)` || outcome.RequeueAfter == 0 || status.ResolvedBootstrap != nil {
			t.Fatalf("status = %+v, requeue %s", status, outcome.RequeueAfter)
		}
		recorded.set(func(c *calls) { c.failSecret = nil })
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("a Secret the coordinator may not read waits and names the missing role", func(t *testing.T) {
		for name, bound := range map[string]bool{"until the role is bound": true, "and expires with the cause": false} {
			t.Run(name, func(t *testing.T) {
				e := e.sub(t)
				n++
				device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
				recorded := e.bootstrapCoordinator(digestKey(t))
				secret := fmt.Sprintf("cloud-init-denied-%d", n)
				e.cloudInitSecret(secret, sealed.CloudInitSecretType, userData(cloudInitUserData))
				recorded.set(func(c *calls) {
					c.failSecret = apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, secret, fmt.Errorf("no permission"))
				})
				fence := e.custody(device.Name).Spec.Fence
				operation := e.serviceInstallation(device, named(secret, ""))
				outcome := e.settle(device.Name)
				status := e.requirePhase(operation, ops.PhasePending, ReasonBootstrapUnavailable)
				want := `waiting: the coordinator is not permitted to read Secret "` + secret + `" in namespace "default"; bind the role fleet.datumapis.com-device-bootstrap-reader to its identity in this project`
				if status.Message != want || outcome.RequeueAfter == 0 || status.ResolvedBootstrap != nil {
					t.Fatalf("status = %+v, requeue %s", status, outcome.RequeueAfter)
				}
				e.requireUntouched(device.Name, fence)
				if bound {
					recorded.set(func(c *calls) { c.failSecret = nil })
					e.settle(device.Name)
					e.requirePhase(operation, ops.PhaseAdmitted, "")
					return
				}
				e.clock.Advance(DefaultStaffExpiry + time.Minute)
				e.settle(device.Name)
				if status := e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired); !strings.Contains(status.Message, want) {
					t.Fatalf("message = %q, want the cause it waited for", status.Message)
				}
				if copies := e.copies(operation.Name); len(copies) != 0 {
					t.Fatalf("%d sealed copies remain", len(copies))
				}
				e.requireUntouched(device.Name, fence)
			})
		}
	})
}

// TestBootstrapSecretAdmission covers admission from a Secret: what custody
// and the status record, the one sealed copy, the proof of success, and the
// races the design names.
func TestBootstrapSecretAdmission(t *testing.T) {
	e := startEnv(t)
	n := 7100
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("an admitted installation records the Secret and has exactly one sealed copy", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-admit", sealed.CloudInitSecretType, userData(cloudInitUserData))
		operation := e.serviceInstallation(device, named(secret.Name, ""))
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		digest := e.expectedDigest(secret.Name, digestKey(t))
		want := ops.ResolvedBootstrap{SecretName: secret.Name, SecretUID: string(secret.UID), SecretResourceVersion: secret.ResourceVersion, Digest: digest, DigestKey: digestKey(t).ID(), ResolvedAt: *status.AdmittedAt}
		if status.ResolvedBootstrap == nil || *status.ResolvedBootstrap != want {
			t.Fatalf("resolvedBootstrap = %+v\nwant %+v", status.ResolvedBootstrap, want)
		}
		snapshot := e.custody(device.Name).Spec.ActiveOperation.Snapshot
		if got := sealed.RecordFromSnapshot(&snapshot); got == nil || got.Digest != digest || got.SecretUID != string(secret.UID) || got.SecretResourceVersion != secret.ResourceVersion || got.DigestKey != want.DigestKey {
			t.Fatalf("custody snapshot = %+v", snapshot.Extra)
		}
		copies := e.copies(operation.Name)
		if len(copies) != 1 {
			t.Fatalf("%d sealed copies, want 1", len(copies))
		}
		payload := copies[0]
		if payload.Name != sealed.Name(operation.Name, digest) || payload.Spec.AllocationName != "" || sealed.Verify(&payload, operation.Name, ops.SealedInput{Ref: payload.Name, Digest: digest}) != nil {
			t.Fatalf("payload = %s %+v", payload.Name, payload.Spec.OperationName)
		}
		if decoded, err := sealed.Decode(payload.Spec.Data); err != nil || decoded.UserData != cloudInitUserData {
			t.Fatalf("the sealed copy does not hold the Secret's content: %v", err)
		}

		// Another installation pinning that digest is admitted.
		other := fresh(e)
		pinned := e.serviceInstallation(other, named(secret.Name, digest))
		e.settle(other.Name)
		if status := e.requirePhase(pinned, ops.PhaseAdmitted, ""); status.ResolvedBootstrap.Digest != digest {
			t.Fatalf("pinned digest = %s", status.ResolvedBootstrap.Digest)
		}
	})

	t.Run("success needs the installer to have verified the admitted digest", func(t *testing.T) {
		for name, tc := range map[string]struct {
			verified func(digest string) string
			phase    ops.Phase
			reason   string
		}{
			"the admitted digest": {func(digest string) string { return digest }, ops.PhaseSucceeded, ""},
			"no digest":           {func(string) string { return "" }, ops.PhaseFailed, ReasonInvalidEvidence},
			"another digest":      {func(string) string { return "sha256:" + strings.Repeat("1", 64) }, ops.PhaseFailed, ReasonInvalidEvidence},
			"not a digest":        {func(string) string { return "verified" }, ops.PhaseFailed, ReasonInvalidEvidence},
		} {
			t.Run(name, func(t *testing.T) {
				e := e.sub(t)
				device := fresh(e)
				e.bootstrapCoordinator(digestKey(t))
				secret := e.cloudInitSecret(fmt.Sprintf("cloud-init-proof-%d", n), sealed.CloudInitSecretType, userData(cloudInitUserData))
				operation := e.serviceInstallation(device, named(secret.Name, ""))
				e.settle(device.Name)
				status := e.requirePhase(operation, ops.PhaseAdmitted, "")
				evidence := firstBoot(status, device)
				evidence.InstallerVerifiedBootstrap = tc.verified(status.ResolvedBootstrap.Digest)
				if err := e.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
					t.Fatal(err)
				}
				e.settle(device.Name)
				final := e.requirePhase(operation, tc.phase, tc.reason)
				if final.ResolvedBootstrap == nil || *final.ResolvedBootstrap != *status.ResolvedBootstrap {
					t.Fatalf("the ended installation lost its resolvedBootstrap: %+v", final.ResolvedBootstrap)
				}
				if _, err := sealed.Sweep(e.ctx, e.admin, "default"); err != nil {
					t.Fatal(err)
				}
				if copies := e.copies(operation.Name); len(copies) != 0 {
					t.Fatalf("%d sealed copies remain after the installation ended", len(copies))
				}
			})
		}
	})

	t.Run("a failure before the installer's check carries no digest and stays a failure", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.bootstrapCoordinator(digestKey(t))
		e.cloudInitSecret("cloud-init-step-failed", sealed.CloudInitSecretType, userData(cloudInitUserData))
		operation := e.serviceInstallation(device, named("cloud-init-step-failed", ""))
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Reason: ReasonStepFailed, Message: "the window did not open",
			Evidence: []byte(`{"steps":[{"name":"install-window","completedAt":"2026-01-01T00:00:00Z"}]}`)}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonStepFailed)
	})

	t.Run("deleting the Secret after admission does not affect the installation", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		recorded := e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-deleted", sealed.CloudInitSecretType, userData(cloudInitUserData))
		operation := e.serviceInstallation(device, named(secret.Name, ""))
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		if err := e.admin.Delete(e.ctx, secret); err != nil {
			t.Fatal(err)
		}
		reads, _ := recorded.counts()
		evidence := firstBoot(status, device)
		evidence.InstallerVerifiedBootstrap = status.ResolvedBootstrap.Digest
		if err := e.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseSucceeded, "")
		if after, _ := recorded.counts(); after != reads {
			t.Fatalf("the Secret was read %d more times after admission", after-reads)
		}
		// A later installation naming it is refused.
		later := e.serviceInstallation(device, named(secret.Name, ""))
		e.settle(device.Name)
		e.requirePhase(later, ops.PhaseFailed, sealed.ReasonBootstrapNotFound)
	})

	t.Run("a Secret deleted and created again under its name has a new digest", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-recreated", sealed.CloudInitSecretType, userData(cloudInitUserData))
		before := e.expectedDigest(secret.Name, digestKey(t))
		if err := e.admin.Delete(e.ctx, secret); err != nil {
			t.Fatal(err)
		}
		again := e.cloudInitSecret("cloud-init-recreated", sealed.CloudInitSecretType, userData(cloudInitUserData))
		pinned := e.serviceInstallation(device, named(again.Name, before))
		e.settle(device.Name)
		status := e.requirePhase(pinned, ops.PhaseFailed, sealed.ReasonBootstrapDigestMismatch)
		if status.ResolvedBootstrap.SecretUID != string(again.UID) || status.ResolvedBootstrap.Digest == before {
			t.Fatalf("resolvedBootstrap = %+v", status.ResolvedBootstrap)
		}
	})

	t.Run("an edit between the read and the custody write waits for the next installation", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		recorded := e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-raced", sealed.CloudInitSecretType, userData(cloudInitUserData))
		admitted := e.expectedDigest(secret.Name, digestKey(t))
		recorded.set(func(c *calls) {
			c.beforeCustody = func(*ops.DeviceCustody) error {
				e.editSecret(secret.Name, cloudInitUserData+"packages:\n  - chrony\n")
				return nil
			}
		})
		operation := e.serviceInstallation(device, named(secret.Name, ""))
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		if status.ResolvedBootstrap.Digest != admitted || status.ResolvedBootstrap.SecretResourceVersion != secret.ResourceVersion {
			t.Fatalf("resolvedBootstrap = %+v, want the content read at %s", status.ResolvedBootstrap, secret.ResourceVersion)
		}
		copies := e.copies(operation.Name)
		if len(copies) != 1 || copies[0].Spec.Digest != admitted {
			t.Fatalf("copies = %d", len(copies))
		}
		if decoded, _ := sealed.Decode(copies[0].Spec.Data); decoded.UserData != cloudInitUserData {
			t.Fatal("the sealed copy holds the edit, not the content read")
		}
	})

	t.Run("a failed custody write followed by an edit admits the edit and keeps one copy", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		recorded := e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-retried", sealed.CloudInitSecretType, userData(cloudInitUserData))
		first := e.expectedDigest(secret.Name, digestKey(t))
		var edited *corev1.Secret
		recorded.set(func(c *calls) {
			c.beforeCustody = func(custody *ops.DeviceCustody) error {
				edited = e.editSecret(secret.Name, cloudInitUserData+"packages:\n  - chrony\n")
				return apierrors.NewConflict(schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecustodies"}, custody.Name, fmt.Errorf("custody moved"))
			}
		})
		operation := e.serviceInstallation(device, named(secret.Name, ""))
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		second := e.expectedDigest(secret.Name, digestKey(t))
		if first == second || status.ResolvedBootstrap.Digest != second || status.ResolvedBootstrap.SecretResourceVersion != edited.ResourceVersion {
			t.Fatalf("resolvedBootstrap = %+v, want the edit at %s", status.ResolvedBootstrap, edited.ResourceVersion)
		}
		copies := e.copies(operation.Name)
		if len(copies) != 1 || copies[0].Name != sealed.Name(operation.Name, second) {
			t.Fatalf("%d copies, want only %s", len(copies), sealed.Name(operation.Name, second))
		}
	})

	t.Run("a copy under the derived name that does not verify is replaced", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.bootstrapCoordinator(digestKey(t))
		secret := e.cloudInitSecret("cloud-init-planted", sealed.CloudInitSecretType, userData(cloudInitUserData))
		operation := e.serviceInstallation(device, named(secret.Name, ""))
		digest := e.expectedDigest(secret.Name, digestKey(t))
		planted := &ops.SealedPayload{ObjectMeta: metav1.ObjectMeta{Name: sealed.Name(operation.Name, digest), Namespace: "default"},
			Spec: ops.SealedPayloadSpec{OperationName: operation.Name, Digest: digest, Salt: bytes.Repeat([]byte{1}, 32), Data: []byte(`{"userData":"#cloud-config\nruncmd: [planted]\n"}`)}}
		if err := e.admin.Create(e.ctx, planted); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		copies := e.copies(operation.Name)
		if len(copies) != 1 || copies[0].UID == planted.UID || sealed.Verify(&copies[0], operation.Name, ops.SealedInput{Ref: copies[0].Name, Digest: digest}) != nil {
			t.Fatal("the planted copy was kept")
		}
	})
}

// TestAnInstallationThatNamesNoSecretIsUnchanged: with a key and Secrets
// admitted, an installation that names no Secret reads no Secret, touches
// no sealed copy, records no bootstrap fields and gets no resolvedBootstrap,
// exactly as with neither.
func TestAnInstallationThatNamesNoSecretIsUnchanged(t *testing.T) {
	e := startEnv(t)
	n := 7200
	run := func(t *testing.T, key *sealed.DigestKey) (ops.OperationStatus, ops.OperationStatus, *calls) {
		e := e.sub(t)
		n++
		device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
		recorded := e.bootstrapCoordinator(key)
		if key == nil {
			e.coord.Config.AdmitBootstrapSecrets = false
		}
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		admitted := e.requirePhase(operation, ops.PhaseAdmitted, "")
		evidence := firstBoot(admitted, device)
		if err := e.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		return admitted, e.requirePhase(operation, ops.PhaseSucceeded, ""), recorded
	}
	withKey, finishedWithKey, recorded := run(t, digestKey(t))
	without, finishedWithout, _ := run(t, nil)
	if reads, payloads := recorded.counts(); reads != 0 || payloads != 0 {
		t.Fatalf("Secret reads %d, sealed store calls %d", reads, payloads)
	}
	for _, status := range []ops.OperationStatus{withKey, finishedWithKey, without, finishedWithout} {
		if status.ResolvedBootstrap != nil {
			t.Fatalf("resolvedBootstrap = %+v", status.ResolvedBootstrap)
		}
		keys := slices.Sorted(maps.Keys(status.Snapshot.Extra))
		if !slices.Equal(keys, []string{ExtraDeliveryMethod, SnapshotInstallOverwritten, SnapshotInstallPartnerAbsent, SnapshotSystemID}) {
			t.Fatalf("snapshot fields = %v", keys)
		}
	}
}
