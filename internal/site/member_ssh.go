package site

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"go.datum.net/fleet/internal/redfish"
	"golang.org/x/crypto/ssh"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const SSHNamespace = "fleet-running-host-ssh"

type SSHEnrollment struct {
	Endpoint        string `json:"endpoint"`
	HostFingerprint string `json:"hostFingerprint"`
	Namespace       string `json:"secretNamespace"`
	Name            string `json:"secretName"`
	UID             string `json:"secretUID"`
	KeyFingerprint  string `json:"keyFingerprint"`
}

func fingerprint(value string) bool {
	raw, ok := strings.CutPrefix(value, "SHA256:")
	digest, err := base64.RawStdEncoding.Strict().DecodeString(raw)
	return ok && err == nil && len(digest) == 32 && base64.RawStdEncoding.EncodeToString(digest) == raw
}

func (route SSHEnrollment) valid(entry MemberEnrollment) bool {
	return redfish.ValidateTCPGateway(route.Endpoint) == nil && fingerprint(route.HostFingerprint) && fingerprint(route.KeyFingerprint) && route.Namespace == SSHNamespace && len(validation.IsDNS1123Subdomain(route.Name)) == 0 && route.UID != "" && !route.conflicts(entry)
}

func (route SSHEnrollment) conflicts(other MemberEnrollment) bool {
	return route != (SSHEnrollment{}) && (route.Namespace == other.CredentialNamespace || route.UID == other.CredentialUID)
}

func (entry MemberEnrollment) SSHSigner(ctx context.Context, reader client.Reader, current func(context.Context) error) (ssh.Signer, error) {
	route := entry.SSH
	if entry.JournalUID == "" || !route.valid(entry) || current == nil || reader == nil {
		return nil, errors.New("no SSH authority")
	}
	if err := current(ctx); err != nil {
		return nil, err
	}
	var secret core.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: route.Namespace, Name: route.Name}, &secret); err != nil {
		return nil, errors.New("SSH identity unavailable")
	}
	key := secret.Data[core.SSHAuthPrivateKey]
	defer clear(key)
	if secret.Namespace != route.Namespace || secret.Name != route.Name || string(secret.UID) != route.UID || secret.DeletionTimestamp != nil || secret.Type != core.SecretTypeSSHAuth {
		return nil, errors.New("SSH Secret binding changed")
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil || ssh.FingerprintSHA256(signer.PublicKey()) != route.KeyFingerprint {
		return nil, errors.New("SSH credential pin mismatch")
	}
	if err = current(ctx); err != nil {
		return nil, err
	}
	return signer, nil
}
