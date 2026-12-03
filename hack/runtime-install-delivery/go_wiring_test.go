package delivery_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func require(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Fatalf("missing wiring %q", part)
		}
	}
}
func TestGoStartupAndIsolatedBuildInputs(t *testing.T) {
	service := read(t, "fleet-install-go.service")
	require(t, service, "ExecStartPre=/usr/local/libexec/fleet-bootstrap load\n", "ExecStart=/usr/local/libexec/fleet-install --bootstrap /run/fleet-bootstrap/bootstrap.json --erase-disk\n", "Restart=no\n", "Requires=systemd-udev-settle.service\n")
	for _, line := range strings.Split(service, "\n") {
		if strings.HasPrefix(line, "Exec") && !strings.HasPrefix(line, "ExecStart=/usr/local/libexec/fleet-install ") && line != "ExecStartPre=/usr/local/libexec/fleet-bootstrap load" {
			t.Fatalf("unexpected executable: %s", line)
		}
	}
	for _, tc := range []struct {
		recipe, script string
		inputs         map[string]bool
	}{
		{"Containerfile.go-v2", "build-iso-go.sh", map[string]bool{"fleet-bootstrap": true, "fleet-install": true, "fleet-install-go.service": true, "installer.network": true, "grub.cfg": true, "99-fleet-optical-go.rules": true}},
		{"../runtime-os-proof/Containerfile.go-v2", "../runtime-os-proof/build-go.sh", map[string]bool{"fleet-runtime-proof": true, "check-go-rootfs": true}},
	} {
		recipe := read(t, tc.recipe)
		script := read(t, tc.script)
		for _, text := range []string{recipe, script, service} {
			for _, forbidden := range []string{"python", ".py ", "start-install.sh", "run-v2", "install-v2"} {
				if strings.Contains(strings.ToLower(text), forbidden) {
					t.Fatalf("legacy runtime dependency %q", forbidden)
				}
			}
		}
		copied := map[string]bool{}
		for _, line := range strings.Split(recipe, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || fields[0] != "COPY" {
				continue
			}
			if strings.HasPrefix(fields[1], "--from=") {
				continue
			}
			for _, input := range fields[1 : len(fields)-1] {
				if !tc.inputs[input] {
					t.Fatalf("unapproved build context input %s", input)
				}
				copied[input] = true
				if strings.HasPrefix(input, "fleet-") && !strings.HasSuffix(input, ".service") || input == "check-go-rootfs" {
					require(t, script, "-o \"$context/"+input+"\"")
				} else {
					if _, e := os.Stat(filepath.Join(filepath.Dir(tc.recipe), input)); e != nil {
						t.Fatal(e)
					}
				}
			}
		}
		if len(copied) != len(tc.inputs) {
			t.Fatal("missing build inputs")
		}
		require(t, script, "CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build", "context=$(mktemp -d)", "--file \"$context/Containerfile.go-v2\"", "\"$context\"")
		require(t, script, `docker --context "${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}" buildx build`)
	}
	require(t, read(t, "Containerfile.go-v2"), "systemctl enable systemd-networkd systemd-networkd-wait-online systemd-resolved fleet-install-go", "COPY 99-fleet-optical-go.rules /etc/udev/rules.d/99-fleet-optical-go.rules")
	require(t, read(t, "99-fleet-optical-go.rules"), `OWNER="root", GROUP="root", MODE="0600"`)
}
func TestGoPublicPXEArtifacts(t *testing.T) {
	recipe := read(t, "Containerfile.go-v2")
	require(t, recipe,
		"cp /iso/live/vmlinuz /iso/live/initrd /iso/live/filesystem.squashfs /out/",
		"sha256sum fleet-installer-go-amd64.iso vmlinuz initrd filesystem.squashfs packages.tsv > SHA256SUMS",
	)
}
func TestGoRootfsArchiveAndForcedCommand(t *testing.T) {
	recipe := read(t, "../runtime-os-proof/Containerfile.go-v2")
	require(t, recipe, "COPY fleet-runtime-proof /usr/local/libexec/fleet-runtime-proof", "--hard-dereference", "--numeric-owner", "-czf /out/rootfs-go.tar.gz", "&& /tmp/check-go-rootfs /out/rootfs-go.tar.gz &&", "--exclude=./tmp", "rm -f /etc/ssh/ssh_host_*", "-name '*.network' -o -name '*.netdev'")
	if strings.Contains(recipe, "--dereference ") {
		t.Fatal("archive follows symlinks")
	}
	require(t, read(t, "../runtime-os-proof/check-go-rootfs/main.go"), "guestinstall.PreflightArchive(os.Args[1])")
	require(t, recipe, "FROM --platform=$BUILDPLATFORM", "AS validation", "COPY --from=validation /out/ /")
	require(t, read(t, "../runtime-os-proof/build-go.sh"), `GOARCH="$checker_arch"`, "unsupported native archive-checker architecture")
	// Check the real installer still emits the path packaged here; changes to its
	// forced-command contract must update this integration intentionally.
	require(t, read(t, "../../internal/guestinstall/target.go"), "/usr/local/libexec/fleet-runtime-proof")
}
