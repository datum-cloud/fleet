package guestinstall

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"go.datum.net/fleet/internal/guestproof"
	"go.datum.net/fleet/internal/networkd"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
)

var protectedDirectories = []string{"etc", "etc/fleet-runtime-proof", "etc/systemd", "etc/systemd/network", "etc/ssh", "etc/default", "root", "root/.ssh", "dev", "proc", "sys", "run", "tmp", "boot", "boot/efi"}
var protected = []string{"etc/fleet-runtime-proof/config.json", "etc/fleet-runtime-proof/identity.json", "etc/ssh/sshd_config", "etc/ssh/ssh_host_ed25519_key", "etc/ssh/ssh_host_ed25519_key.pub", "root/.ssh/authorized_keys", "etc/fleet-runtime-proof", "etc/systemd/network", "etc/ssh", "root/.ssh", "etc/fstab", "etc/hostname", "etc/hosts", "etc/default/grub", "etc/resolv.conf", "dev", "proc", "sys", "run", "tmp", "boot/efi"}

func digestFile(p string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	_, e = io.Copy(h, f)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), e
}

// PreflightArchive rejects traversal, link ancestors, special files and existing
// network policy before the first destructive disk command. The controlled image
// may contain ordinary usr-merge symlinks, but never links at protected paths.
func PreflightArchive(filename string) error {
	f, e := os.Open(filename)
	if e != nil {
		return e
	}
	defer f.Close()
	gz, e := gzip.NewReader(f)
	if e != nil {
		return e
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	links := map[string]bool{}
	names := map[string]bool{}
	var all []string
	var expanded int64
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		n := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if n == "." || n == "" {
			continue
		}
		if path.IsAbs(n) || path.Clean(n) != n || n == ".." || strings.HasPrefix(n, "../") || names[n] {
			return errors.New("unsafe or duplicate archive member")
		}
		for _, directory := range protectedDirectories {
			if n == directory && h.Typeflag != tar.TypeDir {
				return errors.New("non-directory at protected archive path")
			}
		}
		if n == "etc/ssh/ssh_host_ed25519_key" || n == "etc/ssh/ssh_host_ed25519_key.pub" {
			return errors.New("preexisting SSH host key in archive")
		}
		if slices.Contains(protected, n) && !slices.Contains(protectedDirectories, n) && h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
			return errors.New("non-regular protected archive output")
		}
		names[n] = true
		all = append(all, n)
		expanded += h.Size
		if expanded > 32<<30 || len(all) > 1000000 {
			return errors.New("expanded archive exceeds bound")
		}
		if strings.Contains("/"+n, "/systemd/network/") && (strings.HasSuffix(n, ".network") || strings.HasSuffix(n, ".netdev")) {
			return errors.New("preexisting archive network configuration")
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir:
		case tar.TypeLink:
			return errors.New("archive hard links are unsupported")
		case tar.TypeSymlink:
			links[n] = true
			for _, p := range protected {
				if p == n || strings.HasPrefix(p, n+"/") {
					return errors.New("link at protected archive path")
				}
			}

		default:
			return errors.New("unsupported archive member")
		}
	}
	for _, n := range all {
		for p := path.Dir(n); p != "."; p = path.Dir(p) {
			if links[p] {
				return errors.New("archive member beneath link")
			}
		}
	}
	return nil
}
func safePath(root, relative string) error {
	for p := filepath.Join(root, relative); ; p = filepath.Dir(p) {
		i, e := os.Lstat(p)
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if e == nil && i.Mode()&os.ModeSymlink != 0 {
			return errors.New("symlink in protected target path")
		}
		if p == root {
			break
		}
		if p == "/" {
			return errors.New("target path escaped root")
		}
	}
	return nil
}
func SafeRoot(root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("controlled target root required")
	}
	resolved, e := filepath.EvalSymlinks(root)
	if e != nil || resolved != root {
		return errors.New("unsafe target root")
	}
	for _, p := range protectedDirectories {
		info, err := os.Lstat(filepath.Join(root, p))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && !info.IsDir() {
			return errors.New("non-directory target ancestor")
		}
	}
	for _, p := range protected {
		if e := safePath(root, p); e != nil {
			return e
		}
		info, err := os.Lstat(filepath.Join(root, p))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && info.IsDir() && !slices.Contains(protectedDirectories, p) {
			return errors.New("directory at target file output")
		}
		if err == nil && !info.IsDir() {
			if !info.Mode().IsRegular() {
				return errors.New("non-regular target output")
			}
			if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
				return errors.New("linked target output")
			}
		}
	}
	for _, p := range []string{"etc/systemd/network", "usr/lib/systemd/network", "lib/systemd/network", "run/systemd/network"} {
		dir := filepath.Join(root, p)
		resolved, e := filepath.EvalSymlinks(dir)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
			return errors.New("network directory escapes target")
		}
		entries, e := os.ReadDir(resolved)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".network") || strings.HasSuffix(entry.Name(), ".netdev") {
				return errors.New("preexisting target network configuration")
			}
		}
	}
	return nil
}
func write(root, relative string, raw []byte, mode os.FileMode) error {
	if e := safePath(root, relative); e != nil {
		return e
	}
	p := filepath.Join(root, relative)
	if e := os.MkdirAll(filepath.Dir(p), 0755); e != nil {
		return e
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, mode)
	if e != nil {
		return e
	}
	defer f.Close()
	if e = f.Chmod(mode); e != nil {
		return e
	}
	if _, e = f.Write(raw); e != nil {
		return e
	}
	return f.Sync()
}
func Configure(root string, c v2.Config, uuid string) error {
	if !regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`).MatchString(uuid) {
		return errors.New("invalid root UUID")
	}
	raw, e := c.Canonical()
	if e != nil {
		return e
	}
	files, e := networkd.Render(c.Network)
	if e != nil {
		return e
	}
	if e = SafeRoot(root); e != nil {
		return e
	}
	identity := guestproof.Identity{Schema: guestproof.IdentitySchema, RootUUID: uuid, Disk: c.Disk, InstallationIncarnation: c.InstallationIncarnation, ImageDigest: c.ImageDigest, ConfigDigest: v2.Hash(raw)}
	id, _ := json.Marshal(identity)
	outputs := map[string][]byte{"etc/fleet-runtime-proof/config.json": raw, "etc/fleet-runtime-proof/identity.json": id, "etc/fstab": []byte("UUID=" + uuid + " / ext4 defaults 0 1\n"), "etc/hostname": []byte("fleet-runtime-proof\n"), "etc/hosts": []byte("127.0.0.1 localhost\n127.0.1.1 fleet-runtime-proof\n"), "etc/default/grub": []byte("GRUB_TIMEOUT=0\nGRUB_DISTRIBUTOR=Debian\nGRUB_CMDLINE_LINUX=\"\"\nGRUB_DISABLE_OS_PROBER=true\n"), "etc/ssh/sshd_config": []byte("Port 22\nAddressFamily any\nHostKey /etc/ssh/ssh_host_ed25519_key\nPermitRootLogin prohibit-password\nAllowUsers root\nPubkeyAuthentication yes\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nUsePAM yes\nAuthorizedKeysFile /root/.ssh/authorized_keys\nStrictModes yes\nPermitUserEnvironment no\nPermitUserRC no\nX11Forwarding no\nMaxAuthTries 3\nLoginGraceTime 20\n")}
	for n, b := range files {
		if v2.Hash(b) != c.RenderedFiles[n] {
			return errors.New("rendered hash mismatch")
		}
		outputs["etc/systemd/network/"+n] = b
	}
	for p, b := range outputs {
		if e = write(root, p, b, 0644); e != nil {
			return e
		}
	}
	keys := strings.Join(c.ManagementPublicKeys, "\n") + "\nrestrict,command=\"/usr/local/libexec/fleet-runtime-proof\" " + c.ProofPublicKey + "\n"
	if e = write(root, "root/.ssh/authorized_keys", []byte(keys), 0600); e != nil {
		return e
	}
	if e = os.Chmod(filepath.Join(root, "root/.ssh"), 0700); e != nil {
		return e
	}
	resolver := filepath.Join(root, "etc/resolv.conf")
	if e = os.Remove(resolver); e != nil && !os.IsNotExist(e) {
		return e
	}
	return os.Symlink("/run/systemd/resolve/stub-resolv.conf", resolver)
}

type manifestEntry struct {
	Mode     os.FileMode
	UID, GID uint32
	Content  string
}

func manifest(root string) (map[string]manifestEntry, error) {
	m := map[string]manifestEntry{}
	e := filepath.Walk(root, func(p string, i os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		s, ok := i.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("missing ownership metadata")
		}
		v := manifestEntry{Mode: i.Mode(), UID: s.Uid, GID: s.Gid}
		switch {
		case i.Mode().IsRegular():
			v.Content, e = digestFile(p)
		case i.Mode()&os.ModeSymlink != 0:
			v.Content, e = os.Readlink(p)
		}
		if e != nil {
			return e
		}
		relative, e := filepath.Rel(root, p)
		m[relative] = v
		return e
	})
	return m, e
}
