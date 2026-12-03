package guestbootstrap

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type medium interface {
	io.ReaderAt
	io.Closer
	metadata() (uint64, int, error)
}

var opticalName = regexp.MustCompile(`^sr[0-9]+$`)

func discover(sysfs string, open func(string) (medium, error)) (Document, error) {
	entries, e := os.ReadDir(sysfs)
	if e != nil || len(entries) > 4096 {
		return Document{}, errInvalid
	}
	var selected medium
	defer func() {
		if selected != nil {
			selected.Close()
		}
	}()
	for _, entry := range entries {
		name := entry.Name()
		if !opticalName.MatchString(name) {
			continue
		}
		f, e := os.Open(filepath.Join(sysfs, name, "device/type"))
		if e != nil {
			return Document{}, errInvalid
		}
		raw, e := io.ReadAll(io.LimitReader(f, 17))
		f.Close()
		if e != nil || len(raw) > 16 {
			return Document{}, errInvalid
		}
		if strings.TrimSpace(string(raw)) != "5" {
			continue
		}
		m, e := open(name)
		if e != nil {
			return Document{}, errInvalid
		}
		size, readonly, e := m.metadata()
		if e != nil {
			m.Close()
			return Document{}, errInvalid
		}
		header := make([]byte, len(magic))
		_, readErr := m.ReadAt(header, 0)
		candidate := size == Size || (readErr == nil && string(header) == magic)
		if !candidate {
			m.Close()
			continue
		}
		if selected != nil || size != Size || readonly != 1 {
			m.Close()
			return Document{}, errInvalid
		}
		selected = m
	}
	if selected == nil {
		return Document{}, errInvalid
	}
	raw := make([]byte, Size)
	if _, e = selected.ReadAt(raw, 0); e != nil {
		return Document{}, errInvalid
	}
	size, readonly, e := selected.metadata()
	if e != nil || size != Size || readonly != 1 {
		return Document{}, errInvalid
	}
	return Decode(raw)
}
