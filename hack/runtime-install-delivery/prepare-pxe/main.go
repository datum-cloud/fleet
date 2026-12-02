package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const manifestLimit = 4096

var artifacts = []struct {
	name  string
	limit int64
}{
	{"fleet-installer-go-amd64.iso", 16 << 30},
	{"vmlinuz", 128 << 20},
	{"initrd", 512 << 20},
	{"filesystem.squashfs", 8 << 30},
	{"packages.tsv", 16 << 20},
}

type provenance struct {
	FullExportSHA256     string `json:"fullExportSHA256"`
	PublicManifestSHA256 string `json:"publicManifestSHA256"`
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == value
}

func openRegular(path string, limit int64) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		file.Close()
		return nil, fmt.Errorf("%s: expected nonempty bounded regular file", path)
	}
	return file, nil
}

func verify(reader io.Reader, limit int64, expected string) error {
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(reader, limit+1))
	if err != nil {
		return err
	}
	if size == 0 || size > limit || hex.EncodeToString(hash.Sum(nil)) != expected {
		return errors.New("size or SHA-256 mismatch")
	}
	return nil
}

func parseManifest(raw []byte, pinned string) ([]string, error) {
	if len(raw) > manifestLimit || !validDigest(pinned) || digest(raw) != pinned {
		return nil, errors.New("full export manifest does not match pinned SHA-256")
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) != len(artifacts)+1 || lines[len(artifacts)] != "" {
		return nil, errors.New("expected exact five-line full export manifest")
	}
	hashes := make([]string, len(artifacts))
	for index, artifact := range artifacts {
		value, name, ok := strings.Cut(lines[index], "  ")
		if !ok || name != artifact.name || !validDigest(value) {
			return nil, fmt.Errorf("noncanonical manifest entry %d", index+1)
		}
		hashes[index] = value
	}
	return hashes, nil
}

func paths(source, output string) (string, string, error) {
	if source == "" || output == "" {
		return "", "", errors.New("source and output are required")
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return "", "", err
	}
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() {
		return "", "", errors.New("source must be a non-symlink directory")
	}
	source, err = filepath.EvalSymlinks(source)
	if err != nil {
		return "", "", err
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return "", "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return "", "", err
	}
	output = filepath.Join(parent, filepath.Base(output))
	relative, err := filepath.Rel(source, output)
	if err != nil || relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))) {
		return "", "", errors.New("output must be outside source directory")
	}
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		return "", "", errors.New("output must not exist")
	}
	return source, output, nil
}

func copyArtifact(source *os.File, path string, limit int64, expected string) error {
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := verify(io.TeeReader(source, file), limit, expected); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := verify(file, limit, expected); err != nil {
		return err
	}
	return file.Close()
}

func prepare(source, output, pinned string, report io.Writer) error {
	source, output, err := paths(source, output)
	if err != nil {
		return err
	}
	manifest, err := openRegular(filepath.Join(source, "SHA256SUMS"), manifestLimit)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(manifest, manifestLimit+1))
	manifest.Close()
	if err != nil {
		return err
	}
	hashes, err := parseManifest(raw, pinned)
	if err != nil {
		return err
	}
	files := make([]*os.File, len(artifacts))
	for index, artifact := range artifacts {
		file, err := openRegular(filepath.Join(source, artifact.name), artifact.limit)
		if err != nil {
			return err
		}
		defer file.Close()
		files[index] = file
		if err := verify(file, artifact.limit, hashes[index]); err != nil {
			return fmt.Errorf("%s: %w", artifact.name, err)
		}
	}
	if err := os.Mkdir(output, 0755); err != nil {
		return err
	}
	var public strings.Builder
	for index := 1; index <= 3; index++ {
		artifact := artifacts[index]
		if err := copyArtifact(files[index], filepath.Join(output, artifact.name), artifact.limit, hashes[index]); err != nil {
			return fmt.Errorf("copy %s: %w", artifact.name, err)
		}
		fmt.Fprintf(&public, "%s  %s\n", hashes[index], artifact.name)
	}
	pending := filepath.Join(output, ".SHA256SUMS.pending")
	file, err := os.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := io.WriteString(file, public.String()); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := json.NewEncoder(report).Encode(provenance{pinned, digest([]byte(public.String()))}); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(output, "SHA256SUMS"))
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("prepare-pxe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	source := flags.String("source", "", "local full-export directory")
	output := flags.String("output", "", "new public-only directory (parent must exist)")
	pinned := flags.String("full-manifest-sha256", "", "pinned full-export SHA256SUMS hash (64 lowercase hex digits)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || !validDigest(*pinned) {
		return errors.New("explicit lowercase full-manifest-sha256 required; positional arguments refused")
	}
	return prepare(*source, *output, *pinned, stdout)
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
