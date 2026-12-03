// Package diskpreparation defines installation-scoped addressable-media preparation.
// It does not authorize release cleaning or claim SSD spare-block sanitization.
package diskpreparation

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

const Method = "zero-full-addressable-range-and-full-readback/v1"

type Target struct {
	LogicalTarget string `json:"logicalTarget"`
	Role          string `json:"role"`
	ByID          string `json:"byID"`
	Serial        string `json:"serial,omitempty"`
	WWN           string `json:"wwn,omitempty"`
	Model         string `json:"model"`
	CapacityBytes int64  `json:"capacityBytes"`
	Method        string `json:"method"`
}
type Plan struct {
	Targets []Target `json:"targets"`
}
type Completion struct {
	Target           Target `json:"target"`
	OverwrittenBytes int64  `json:"overwrittenBytes"`
	ReadbackBytes    int64  `json:"readbackBytes"`
	Flushed          bool   `json:"flushed"`
}

func text(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return len(s) > 0 && len(s) <= 128 && s == strings.TrimSpace(s) && !strings.ContainsAny(s, "\x00\r\n\t")
}
func (p *Plan) Validate(disk string) error {
	if p == nil {
		return nil
	}
	invalid := errors.New("invalid bounded disk preparation plan")
	if len(p.Targets) < 1 || len(p.Targets) > 2 {
		return invalid
	}
	seen := map[string]bool{}
	for n, t := range p.Targets {
		role := "Install"
		if n == 1 {
			role = "EraseOnly"
		}
		if filepath.Clean(t.ByID) != t.ByID || t.Role != role || !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`).MatchString(t.LogicalTarget) || !regexp.MustCompile(`^/dev/disk/by-id/[A-Za-z0-9_.:+-]+$`).MatchString(t.ByID) || regexp.MustCompile(`-part[0-9]+$`).MatchString(t.ByID) || !text(t.Model) || (t.Serial == "" && t.WWN == "") || (t.Serial != "" && !text(t.Serial)) || (t.WWN != "" && !text(t.WWN)) || t.CapacityBytes < 4<<30 || t.CapacityBytes%512 != 0 || t.Method != Method || (n == 0 && t.ByID != disk) {
			return invalid
		}
		for _, k := range []string{"logical:" + t.LogicalTarget, "path:" + t.ByID, "serial:" + t.Serial, "wwn:" + t.WWN} {
			if k == "serial:" || k == "wwn:" {
				continue
			}
			if seen[k] {
				return invalid
			}
			seen[k] = true
		}
	}
	return nil
}
func (p *Plan) Completions() []Completion {
	if p == nil {
		return nil
	}
	out := make([]Completion, len(p.Targets))
	for n, t := range p.Targets {
		out[n] = Completion{t, t.CapacityBytes, t.CapacityBytes, true}
	}
	return out
}
