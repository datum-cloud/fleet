package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (string, string, []byte) {
	t.Helper()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	var manifest strings.Builder
	for _, artifact := range artifacts {
		data := []byte("synthetic " + artifact.name + "\x00\n")
		write(t, filepath.Join(source, artifact.name), data)
		manifest.WriteString(digest(data) + "  " + artifact.name + "\n")
	}
	raw := []byte(manifest.String())
	write(t, filepath.Join(source, "SHA256SUMS"), raw)
	return source, filepath.Join(root, "public"), raw
}

func noManifest(t *testing.T, output string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(output, "SHA256SUMS")); !os.IsNotExist(err) {
		t.Fatalf("completed manifest exists or cannot be checked: %v", err)
	}
}

func TestPrepareExactBundle(t *testing.T) {
	source, output, raw := fixture(t)
	write(t, filepath.Join(source, "private-do-not-copy"), []byte("synthetic private input"))
	var report bytes.Buffer
	if err := run([]string{"--source", source, "--output", output, "--full-manifest-sha256", digest(raw)}, &report, io.Discard); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(output)
	if err != nil || len(entries) != 4 {
		t.Fatalf("output entries: %v, %v", entries, err)
	}
	for _, artifact := range artifacts[1:4] {
		original, err := os.ReadFile(filepath.Join(source, artifact.name))
		if err != nil {
			t.Fatal(err)
		}
		copied, err := os.ReadFile(filepath.Join(output, artifact.name))
		if err != nil || !bytes.Equal(original, copied) {
			t.Fatalf("copy %s differs: %v", artifact.name, err)
		}
		originalInfo, _ := os.Stat(filepath.Join(source, artifact.name))
		copiedInfo, _ := os.Stat(filepath.Join(output, artifact.name))
		if os.SameFile(originalInfo, copiedInfo) {
			t.Fatal("artifact is linked rather than copied")
		}
	}
	public, err := os.ReadFile(filepath.Join(output, "SHA256SUMS"))
	expected := strings.Join(strings.Split(string(raw), "\n")[1:4], "\n") + "\n"
	if err != nil || string(public) != expected {
		t.Fatalf("noncanonical public manifest: %q, %v", public, err)
	}
	var mapping provenance
	if err := json.Unmarshal(report.Bytes(), &mapping); err != nil {
		t.Fatal(err)
	}
	if mapping.FullExportSHA256 != digest(raw) || mapping.PublicManifestSHA256 != digest(public) || mapping.FullExportSHA256 == mapping.PublicManifestSHA256 {
		t.Fatalf("incorrect provenance: %+v", mapping)
	}
}

func TestTamperingEveryArtifact(t *testing.T) {
	for _, artifact := range artifacts {
		t.Run(artifact.name, func(t *testing.T) {
			source, output, raw := fixture(t)
			write(t, filepath.Join(source, artifact.name), []byte("tampered"))
			if err := prepare(source, output, digest(raw), io.Discard); err == nil {
				t.Fatal("accepted tampering")
			}
			noManifest(t, output)
		})
	}
}

func TestMalformedManifest(t *testing.T) {
	_, _, raw := fixture(t)
	lines := strings.Split(string(raw), "\n")
	cases := map[string]string{
		"extra":          string(raw) + lines[0] + "\n",
		"duplicate":      strings.Replace(string(raw), lines[1], lines[0], 1),
		"traversal":      strings.Replace(string(raw), "vmlinuz", "../vmlinuz", 1),
		"reordered":      strings.Join([]string{lines[1], lines[0], lines[2], lines[3], lines[4], ""}, "\n"),
		"missing":        strings.Join(lines[1:], "\n"),
		"no-final-lf":    strings.TrimSuffix(string(raw), "\n"),
		"crlf":           strings.ReplaceAll(string(raw), "\n", "\r\n"),
		"one-space":      strings.Replace(string(raw), "  ", " ", 1),
		"three-spaces":   strings.Replace(string(raw), "  ", "   ", 1),
		"uppercase-hash": strings.ToUpper(lines[0][:64]) + string(raw)[64:],
		"invalid-hash":   "z" + string(raw)[1:],
		"oversized":      strings.Repeat("x", manifestLimit+1),
		"empty":          "",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			source, output, _ := fixture(t)
			write(t, filepath.Join(source, "SHA256SUMS"), []byte(text))
			if err := prepare(source, output, digest([]byte(text)), io.Discard); err == nil {
				t.Fatal("accepted pinned malformed manifest")
			}
			noManifest(t, output)
		})
	}
}

func TestWrongPinAndCLIInputs(t *testing.T) {
	for _, pin := range []string{"", "sha256:" + strings.Repeat("0", 64), strings.Repeat("A", 64), strings.Repeat("0", 64)} {
		source, output, _ := fixture(t)
		if err := run([]string{"--source", source, "--output", output, "--full-manifest-sha256", pin}, io.Discard, io.Discard); err == nil {
			t.Fatalf("accepted pin %q", pin)
		}
		noManifest(t, output)
	}
	for _, args := range [][]string{nil, {"--unknown"}, {"unexpected"}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("accepted arguments %v", args)
		}
	}
}

func TestNonregularInputs(t *testing.T) {
	names := []string{"SHA256SUMS"}
	for _, artifact := range artifacts {
		names = append(names, artifact.name)
	}
	for _, name := range names {
		for _, kind := range []string{"symlink", "directory", "fifo", "empty", "missing"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				source, output, raw := fixture(t)
				path := filepath.Join(source, name)
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				var err error
				switch kind {
				case "symlink":
					err = os.Symlink(path+".original", path)
				case "directory":
					err = os.Mkdir(path, 0700)
				case "fifo":
					err = unix.Mkfifo(path, 0600)
				case "empty":
					write(t, path, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := prepare(source, output, digest(raw), io.Discard); err == nil {
					t.Fatal("accepted invalid input")
				}
				noManifest(t, output)
			})
		}
	}
}

func TestAliasingAndExistingOutput(t *testing.T) {
	source, output, raw := fixture(t)
	alias := filepath.Join(filepath.Dir(source), "alias")
	if err := os.Symlink(source, alias); err != nil {
		t.Fatal(err)
	}
	if err := prepare(alias, output, digest(raw), io.Discard); err == nil {
		t.Fatal("accepted symlink source")
	}
	for _, target := range []string{source, alias, filepath.Join(source, "public"), filepath.Join(alias, "public"), filepath.Dir(source)} {
		if err := prepare(source, target, digest(raw), io.Discard); err == nil {
			t.Fatalf("accepted alias or existing output %s", target)
		}
	}
	for _, kind := range []string{"file", "directory", "dangling-symlink"} {
		t.Run(kind, func(t *testing.T) {
			source, output, raw := fixture(t)
			var err error
			switch kind {
			case "file":
				write(t, output, []byte("keep"))
			case "directory":
				err = os.Mkdir(output, 0700)
				write(t, filepath.Join(output, "SHA256SUMS"), []byte("keep"))
			case "dangling-symlink":
				err = os.Symlink(filepath.Join(source, "absent"), output)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := prepare(source, output, digest(raw), io.Discard); err == nil {
				t.Fatal("accepted existing output")
			}
			if _, err := os.Lstat(output); err != nil {
				t.Fatalf("removed existing output: %v", err)
			}
			if kind != "dangling-symlink" {
				path := output
				if kind == "directory" {
					path = filepath.Join(output, "SHA256SUMS")
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != "keep" {
					t.Fatalf("changed existing output: %q, %v", data, err)
				}
			}
		})
	}
}

type failedWriter struct{}

func (failedWriter) Write([]byte) (int, error) { return 0, errors.New("synthetic write failure") }

func TestReportFailureLeavesNoCompletedManifest(t *testing.T) {
	source, output, raw := fixture(t)
	if err := prepare(source, output, digest(raw), failedWriter{}); err == nil {
		t.Fatal("ignored report failure")
	}
	noManifest(t, output)
	if err := prepare(source, output, digest(raw), io.Discard); err == nil {
		t.Fatal("reused failed output")
	}
}

func TestBoundedVerificationAndCopy(t *testing.T) {
	data := []byte("tiny synthetic artifact")
	if err := verify(bytes.NewReader(data), int64(len(data)-1), digest(data)); err == nil {
		t.Fatal("accepted oversized stream")
	}
	path := filepath.Join(t.TempDir(), "source")
	write(t, path, data)
	if file, err := openRegular(path, int64(len(data)-1)); err == nil {
		file.Close()
		t.Fatal("accepted oversized file")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	output := filepath.Join(t.TempDir(), "copy")
	if err := copyArtifact(file, output, 1024, digest([]byte("original bytes"))); err == nil {
		t.Fatal("accepted changed source during copy")
	}
}
