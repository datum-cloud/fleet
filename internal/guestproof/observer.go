// Package guestproof produces bounded, untrusted observations for the static v2
// verifier. It never grants installation authority or modifies host state.
package guestproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"go.datum.net/fleet/internal/closedjson"
	"go.datum.net/fleet/internal/runtimeproofv2"
)

const MaxBytes = runtimeproofv2.MaxBytes

// Observer permits fixture-only testing of every host observation. Implementors
// must return errors for unavailable observations, including permission errors.
type Observer interface {
	ReadFile(string) ([]byte, error)
	ReadDir(string) ([]string, error)
	Exists(string) (bool, error)
	Resolve(string) (string, error)
	Command(context.Context, string, ...string) ([]byte, error)
}

type System struct{}

func (System) ReadFile(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if len(b) > MaxBytes {
		return nil, errors.New("file exceeds bound")
	}
	return b, e
}
func (System) ReadDir(path string) ([]string, error) {
	f, e := os.Open(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	entries, e := f.ReadDir(4097)
	if e != nil && e != io.EOF {
		return nil, e
	}
	if len(entries) > 4096 {
		return nil, errors.New("directory exceeds bound")
	}
	names := make([]string, len(entries))
	for i, v := range entries {
		names[i] = v.Name()
	}
	return names, nil
}
func (System) Exists(path string) (bool, error) {
	_, e := os.Stat(path)
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	return e == nil, e
}
func (System) Resolve(path string) (string, error) { return filepath.EvalSymlinks(path) }

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > MaxBytes {
		return 0, errors.New("command output exceeds bound")
	}
	return b.Buffer.Write(p)
}
func (System) Command(ctx context.Context, path string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, path, args...)
	c.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	c.WaitDelay = time.Second
	var out, stderr boundedBuffer
	c.Stdout = &out
	c.Stderr = &stderr
	if e := c.Run(); e != nil {
		return nil, fmt.Errorf("observation %s failed: %w", path, e)
	}
	return out.Bytes(), nil
}

// Decode rejects duplicate keys even in native tool output. Closed versioned
// contracts additionally reject unknown fields; native tools have extensible fields.
func decode(raw []byte, v any, closed bool) error {
	if len(raw) == 0 || len(raw) > MaxBytes {
		return errors.New("JSON size invalid")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var walk func() error
	walk = func() error {
		t, e := d.Token()
		if e != nil {
			return e
		}
		if x, ok := t.(json.Delim); ok {
			switch x {
			case '{':
				seen := map[string]bool{}
				for d.More() {
					k, e := d.Token()
					if e != nil {
						return e
					}
					s, ok := k.(string)
					if !ok || seen[s] {
						return errors.New("duplicate JSON key")
					}
					seen[s] = true
					if e = walk(); e != nil {
						return e
					}
				}
			case '[':
				for d.More() {
					if e := walk(); e != nil {
						return e
					}
				}
			default:
				return errors.New("invalid JSON")
			}
			_, e = d.Token()
			return e
		}
		return nil
	}
	if e := walk(); e != nil {
		return e
	}
	if _, e := d.Token(); e != io.EOF {
		return errors.New("trailing JSON")
	}
	if closed {
		return closedjson.Decode(raw, v)
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	return d.Decode(v)
}
func read(o Observer, path string) ([]byte, error) {
	b, e := o.ReadFile(path)
	if len(b) > MaxBytes {
		return nil, errors.New("file exceeds bound")
	}
	return b, e
}
func command(ctx context.Context, o Observer, path string, args ...string) ([]byte, error) {
	b, e := o.Command(ctx, path, args...)
	if len(b) > MaxBytes {
		return nil, errors.New("command exceeds bound")
	}
	return bytes.TrimSpace(b), e
}
func commandJSON(ctx context.Context, o Observer, v any, path string, args ...string) error {
	b, e := command(ctx, o, path, args...)
	if e != nil {
		return e
	}
	return decode(b, v, false)
}
