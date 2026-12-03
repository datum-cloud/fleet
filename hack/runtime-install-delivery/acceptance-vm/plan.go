package acceptancevm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"go.datum.net/fleet/internal/guestbootstrap"
)

type Artifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type Config struct {
	OperationKey    string              `json:"operationKey"`
	ProofNonce      string              `json:"proofNonce"`
	OutputDirectory string              `json:"outputDirectory"`
	DiskBytes       int64               `json:"diskBytes"`
	DiskSerial      string              `json:"diskSerial"`
	TimeoutSeconds  int                 `json:"timeoutSeconds"`
	Topology        string              `json:"topology"`
	Artifacts       map[string]Artifact `json:"artifacts"`
}

type Phase struct {
	Name                   string   `json:"name"`
	BootSource             string   `json:"bootSource"`
	PrivateOpticalAttached bool     `json:"privateOpticalAttached"`
	PXEEnabled             bool     `json:"pxeEnabled"`
	RequiredEvidence       []string `json:"requiredEvidence"`
}

type Plan struct {
	Config             Config   `json:"inputs"`
	DiskPath           string   `json:"disposableDiskPath"`
	VariablesPath      string   `json:"writableUEFIVariablesPath"`
	Phases             []Phase  `json:"phases"`
	ExecutionAvailable bool     `json:"executionAvailable"`
	MissingAdapters    []string `json:"missingAdapters"`
	Qualification      string   `json:"qualification"`
}

var artifactNames = []string{"firmwareCode", "firmwareVariables", "pxeLoader", "kernel", "initrd", "liveFilesystem", "rootfs", "privateOptical"}
var safeID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func safePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, ",\r\n\x00")
}

func verifyArtifact(name string, artifact Artifact, operationKey string) error {
	if !safePath(artifact.Path) || len(artifact.SHA256) != 64 || strings.ToLower(artifact.SHA256) != artifact.SHA256 {
		return fmt.Errorf("%s: absolute clean path and lowercase SHA256 required", name)
	}
	if _, err := hex.DecodeString(artifact.SHA256); err != nil {
		return fmt.Errorf("%s: invalid SHA256", name)
	}
	resolved, err := filepath.EvalSymlinks(artifact.Path)
	if err != nil || resolved != artifact.Path {
		return fmt.Errorf("%s: symlink-free existing artifact required", name)
	}
	file, err := os.OpenFile(artifact.Path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("%s: artifact open failed", name)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("%s: nonempty regular file required", name)
	}
	if name == "privateOptical" && (info.Size() != guestbootstrap.Size || info.Mode().Perm()&0077 != 0) {
		return errors.New("privateOptical: exact 65536-byte owner-private frame required")
	}
	hash := sha256.New()
	if name == "privateOptical" {
		raw, err := io.ReadAll(io.LimitReader(file, guestbootstrap.Size+1))
		if err != nil {
			return errors.New("privateOptical: read failed")
		}
		digest := sha256.Sum256(raw)
		if hex.EncodeToString(digest[:]) != artifact.SHA256 {
			return errors.New("privateOptical: digest mismatch")
		}
		document, err := guestbootstrap.Decode(raw)
		if err != nil || document.OperationKey != operationKey {
			return errors.New("private optical contract or operation binding invalid")
		}
		return nil
	}
	if _, err := io.Copy(hash, file); err != nil {
		return fmt.Errorf("%s: artifact read failed", name)
	}
	if hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
		return fmt.Errorf("%s: digest mismatch", name)
	}
	return nil
}

func BuildPlan(config Config) (Plan, error) {
	var empty Plan
	if !safePath(config.OutputDirectory) || config.OutputDirectory == "/" {
		return empty, errors.New("new absolute dedicated output directory required")
	}
	if _, err := os.Lstat(config.OutputDirectory); !os.IsNotExist(err) {
		return empty, errors.New("output directory must not already exist")
	}
	parent := filepath.Dir(config.OutputDirectory)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || resolved != parent {
		return empty, errors.New("output parent must exist without symlink components")
	}
	if !safeID.MatchString(config.DiskSerial) || config.ProofNonce == "" || len(config.ProofNonce) > 256 {
		return empty, errors.New("disk serial and bounded fresh proof nonce required")
	}
	if config.DiskBytes < 8<<30 || config.DiskBytes > 64<<30 || config.TimeoutSeconds < 1 || config.TimeoutSeconds > 3600 {
		return empty, errors.New("disk must be 8..64 GiB and lifecycle timeout 1..3600 seconds")
	}
	if config.Topology != "usernet-smoke" {
		return empty, errors.New("only usernet-smoke is planned; LACP/VLAN topology adapter is not implemented")
	}
	if len(config.Artifacts) != len(artifactNames) {
		return empty, errors.New("all eight exact artifact roles required; unknown roles rejected")
	}
	for _, name := range artifactNames {
		if err := verifyArtifact(name, config.Artifacts[name], config.OperationKey); err != nil {
			return empty, err
		}
	}
	return Plan{
		Config:        config,
		DiskPath:      filepath.Join(config.OutputDirectory, "disk.raw"),
		VariablesPath: filepath.Join(config.OutputDirectory, "uefi-vars.fd"),
		Phases: []Phase{
			{Name: "install", BootSource: "uefi-pxe", PrivateOpticalAttached: true, PXEEnabled: true, RequiredEvidence: []string{"authenticated-bootstrap", "installer-reported-flushed-unmounted-completion", "durably-recorded-enrollment", "guest-poweroff"}},
			{Name: "disk-boot", BootSource: "uefi-disk-only", RequiredEvidence: []string{"fresh-nonce-bound-runtime-proof", "installed-disk-identity", "separate-pinned-management-key-challenge"}},
		},
		MissingAdapters: []string{"owned QEMU process and QMP event transport", "isolated PXE/public HTTP and private TLS reachability", "acceptance-server receipt and runtime proof verification", "disk capacity preflight and exclusive artifact staging"},
		Qualification:   "plan only; no bootstrap, installation, disk boot, or network qualification",
	}, nil
}
