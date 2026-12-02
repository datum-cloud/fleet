package site

import (
	"context"
	"errors"

	"go.datum.net/fleet/internal/bmcdiscovery"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func resolveCandidate(ctx context.Context, reader client.Reader, namespace string, binding MemberBinding) (string, string, error) {
	var candidates metav1.PartialObjectMetadataList
	candidates.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "SecretList"})
	if err := reader.List(ctx, &candidates, client.InNamespace(namespace), client.MatchingLabels{bmcdiscovery.CredentialLabel: "true"}); err != nil {
		return "", "", err
	}
	var name, uid string
	for _, candidate := range candidates.Items {
		if bmcdiscovery.CredentialDevice(&candidate, binding.Project) != binding.Device {
			continue
		}
		if name != "" || candidate.Namespace != namespace || candidate.DeletionTimestamp != nil || candidate.UID == "" || len(validation.IsDNS1123Subdomain(candidate.Name)) != 0 {
			return "", "", errors.New("ambiguous or unusable credential binding")
		}
		name, uid = candidate.Name, string(candidate.UID)
	}
	if name == "" || candidates.Continue != "" {
		return "", "", errors.New("no unique credential binding")
	}
	return name, uid, nil
}

func verifyCredentialBinding(ctx context.Context, reader client.Reader, entry MemberEnrollment) error {
	if reader == nil && entry.CredentialName == "" {
		return nil
	}
	name, uid, err := resolveCandidate(ctx, reader, entry.CredentialNamespace, entry.Binding)
	if err != nil {
		return err
	}
	if name != entry.CredentialName || uid != entry.CredentialUID {
		return errors.New("credential selection changed")
	}
	credentials := SecretCredentials{Approved: &entry, Reader: reader, Namespace: entry.CredentialNamespace, Project: entry.Binding.Project}
	if _, found, err := credentials.Lookup(ctx, entry.Binding.Device); err != nil || !found {
		return errors.New("credential no longer matches owner decision")
	}
	return nil
}

func BootstrapDiscoveredMember(ctx context.Context, journals dynamic.ResourceInterface, fleet, credentials client.Reader, namespace, directory, root string, entry MemberEnrollment) error {
	if journals == nil || fleet == nil || credentials == nil || len(validation.IsDNS1123Label(namespace)) != 0 {
		return errors.New("site credential namespace and both APIs required")
	}
	if err := entry.validateDecision(true); err != nil {
		return err
	}
	name, uid, err := resolveCandidate(ctx, credentials, namespace, entry.Binding)
	if err != nil {
		return err
	}
	entry.CredentialNamespace, entry.CredentialName, entry.CredentialUID = namespace, name, uid
	return confirmResolvedMember(ctx, journals, fleet, credentials, directory, root, entry)
}
