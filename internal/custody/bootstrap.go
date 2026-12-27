package custody

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/sealed"
)

// NoDigestKey is the refusal for an installation that names a bootstrap
// Secret while the coordinator holds no digest key. The Secret is not read.
const NoDigestKey = "the coordinator holds no bootstrap digest key, so it cannot install from a bootstrap Secret; create the installation without bootstrapSecretRef"

// NoBootstrapSecretYet is the refusal for an installation that names a bootstrap
// Secret while this deployment carries no bootstrap payloads. The Secret is
// not read.
const NoBootstrapSecretYet = "this Fleet deployment does not carry bootstrap data to its sites yet; create the installation without bootstrapSecretRef"

// CustomerBootstrapUnsupported is the refusal for a customer's Installation
// that names first-boot data, at create and by the manager alike. Nothing has
// looked for the Secret.
const CustomerBootstrapUnsupported = "Fleet does not take first-boot data from a Secret, such as a script, on Machines yet, so it did not read the Secret in spec.bootstrapConfigRef or install anything. Create a new Installation without spec.bootstrapConfigRef."

// ReasonBootstrapUnverified: the installer's written status did not carry
// the admitted bootstrap digest, so the worker did not boot the disk.
const ReasonBootstrapUnverified = "BootstrapUnverified"

// BootstrapReaderRole is the role that lets the coordinator read the Secret an
// installation names.
const BootstrapReaderRole = "fleet.datumapis.com-device-bootstrap-reader"

// bootstrapReasons are the reasons resolving a bootstrap Secret, and
// installing it, raise.
var bootstrapReasons = []Reason{{Name: sealed.ReasonBootstrapNotFound, RaisedBy: RaisedByCoordinator}, {Name: sealed.ReasonBootstrapInvalid, RaisedBy: RaisedByCoordinator},
	{Name: sealed.ReasonBootstrapDigestMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonBootstrapUnverified, RaisedBy: RaisedByWorker}}

// resolveBootstrapSecret reads the Secret a staff installation names, once,
// through to the API server, and fixes its content: the object read is the
// one sealed and recorded. It sets admission.Bootstrap once the content
// resolves, so the status shows what was found even when a later check
// refuses. A read that fails for a reason other than not found decides
// nothing: the installation waits. A forbidden read waits too, because the
// binding that permits it can arrive after the installation, and the message
// names the role that is missing.
func resolveBootstrapSecret(ctx context.Context, admission *Admission, installation *ops.DeviceInstallation) *Refusal {
	reference := installation.Spec.BootstrapSecretRef
	if !admission.AdmitBootstrapSecrets {
		return refuse(ReasonBootstrapUnsupported, NoBootstrapSecretYet)
	}
	if admission.DigestKey == nil {
		return refuse(ReasonBootstrapUnsupported, NoDigestKey)
	}
	secret := &corev1.Secret{}
	err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: reference.Name}, secret)
	switch {
	case apierrors.IsNotFound(err):
		return refuse(sealed.ReasonBootstrapNotFound, "no Secret %q in namespace %q; create it with type %s and a %s key", reference.Name, installation.Namespace, sealed.CloudInitSecretType, sealed.KeyCloudInitUserData)
	case apierrors.IsForbidden(err):
		return undecided(ReasonBootstrapUnavailable, "waiting: the coordinator is not permitted to read Secret %q in namespace %q; bind the role %s to its identity in this project", reference.Name, installation.Namespace, BootstrapReaderRole)
	case err != nil:
		refusal := refuse(ReasonBootstrapUnavailable, "waiting: Secret %q in namespace %q could not be read (%s)", reference.Name, installation.Namespace, apierrors.ReasonForError(err))
		refusal.Retry = true
		return refusal
	}
	resolved, err := sealed.ResolveCloudInit(secret, admission.DigestKey, installation.Name)
	if err != nil {
		var invalid *catalog.Refusal
		if errors.As(err, &invalid) {
			return refuse(invalid.Reason, "%s", invalid.Message)
		}
		return refuse(sealed.ReasonBootstrapInvalid, "Secret %q could not be sealed", reference.Name)
	}
	admission.Bootstrap = resolved
	if pinned := reference.Digest; pinned != "" && pinned != resolved.Record.Digest {
		return refuse(sealed.ReasonBootstrapDigestMismatch, "Secret %q is at %s, not the pinned %s", reference.Name, resolved.Record.Digest, pinned)
	}
	if carriers, ok := admission.Sites.(PayloadCarriers); !ok || !carriers.CarriesPayloads(admission.Device) {
		return refuse(ReasonBootstrapUnsupported, "a site serving the Device cannot receive bootstrap data")
	}
	return nil
}

// seal writes an admission's sealed copy, and first deletes every other
// copy for the operation, such as one a failed custody write left under an
// older digest. A copy already under the derived name is used only if it
// verifies; otherwise it is deleted and the next pass writes it again.
// ready is false when this pass wrote nothing it can admit on. No error
// quotes the payload.
func (c *Coordinator) seal(ctx context.Context, operation ops.Operation, payload *ops.SealedPayload) (ready bool, err error) {
	failed := func(step string, err error) error {
		return fmt.Errorf("custody: the sealed bootstrap copy for %s: %s failed: %s", operation.GetName(), step, apierrors.ReasonForError(err))
	}
	var payloads ops.SealedPayloadList
	if err := c.Client.List(ctx, &payloads, client.InNamespace(payload.Namespace)); err != nil {
		return false, failed("listing", err)
	}
	for index := range payloads.Items {
		other := &payloads.Items[index]
		if other.Spec.OperationName != operation.GetName() || other.Name == payload.Name {
			continue
		}
		uid := other.UID
		if err := c.Client.Delete(ctx, other, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			return false, failed("deleting an older copy", err)
		}
	}
	err = c.Client.Create(ctx, payload.DeepCopyObject().(*ops.SealedPayload))
	if err == nil {
		return true, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, failed("creating", err)
	}
	existing := &ops.SealedPayload{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(payload), existing); err != nil {
		return false, failed("reading", err)
	}
	if sealed.Verify(existing, operation.GetName(), ops.SealedInput{Ref: payload.Name, Digest: payload.Spec.Digest}) == nil {
		return true, nil
	}
	uid := existing.UID
	if err := c.Client.Delete(ctx, existing, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return false, failed("deleting a copy that does not verify", err)
	}
	return false, nil
}
