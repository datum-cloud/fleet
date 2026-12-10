// Package protocoltest pins what the boot files of one generation and the
// boot endpoint say to each other. An installer and a burn-in image record
// the requests they send; the endpoint's test replays exactly those and
// records its answers. Both are compared with files in the repository, so a
// change to either side shows up as a change to a file a reviewer reads
// next to the rule that governs it.
package protocoltest

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Rule is what a failure says. A test that pins the protocol ends its
// message with it.
const Rule = `An endpoint serves the loaders, installers and burn-in images of earlier generations, so what they send and what they are answered is a contract between published generations. ` +
	`Read "Compatibility between generations" in docs/development/https-install-contract.md before changing either side. ` +
	`If the change is one that rule allows, run the test again with FLEET_UPDATE_PROTOCOL=1 and commit the file it rewrites.`

var (
	capability = regexp.MustCompile(`^(/boot/v1/w/)[0-9a-f]{64}(/)`)
	key        = regexp.MustCompile(`^(/boot/v1/report/)[0-9a-f]{16}$`)
)

// Path replaces the secret or the key in a boot route with its name.
func Path(path string) string {
	path = capability.ReplaceAllString(path, "${1}{capability}${2}")
	return key.ReplaceAllString(path, "${1}{key}")
}

// Shape is a JSON body with every value replaced by the name of its type,
// and its keys in order. The value of "state" is kept: it is the vocabulary
// of the status route.
func Shape(t testing.TB, body []byte) string {
	t.Helper()
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("the body %q is not JSON: %v", body, err)
	}
	out, err := json.Marshal(typed("", value))
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func typed(name string, value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for field, inner := range v {
			out[field] = typed(field, inner)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, inner := range v {
			out[i] = typed("", inner)
		}
		return out
	case string:
		if name == "state" {
			return v
		}
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	}
	return "null"
}

// Request is one line for a request: the method, the path with its secret
// named, and for a body its content type and shape.
func Request(t testing.TB, method, path, contentType string, body []byte) string {
	t.Helper()
	line := method + " " + Path(path)
	if len(body) > 0 {
		line += " " + contentType + " " + Shape(t, body)
	}
	return line
}

// Section is a named run of lines in a protocol file.
type Section struct {
	Name  string
	Lines []string
}

// Format writes sections as a protocol file. Consecutive equal lines are
// one: a request sent again is a retry.
func Format(sections []Section) string {
	var out strings.Builder
	for i, section := range sections {
		if i > 0 {
			out.WriteString("\n")
		}
		out.WriteString("# " + section.Name + "\n")
		last := ""
		for _, line := range section.Lines {
			if line != last {
				out.WriteString(line + "\n")
			}
			last = line
		}
	}
	return out.String()
}

// Read returns the sections of a protocol file.
func Read(t testing.TB, file string) []Section {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v\n%s", err, Rule)
	}
	var sections []Section
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		switch {
		case strings.HasPrefix(line, "# "):
			sections = append(sections, Section{Name: strings.TrimPrefix(line, "# ")})
		case line != "" && len(sections) > 0:
			sections[len(sections)-1].Lines = append(sections[len(sections)-1].Lines, line)
		}
	}
	return sections
}

// Compare fails unless the protocol file holds exactly got.
func Compare(t testing.TB, file, got string) {
	t.Helper()
	if os.Getenv("FLEET_UPDATE_PROTOCOL") == "1" {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v\n%s", err, Rule)
	}
	if bytes.Equal(want, []byte(got)) {
		return
	}
	wantLines, gotLines := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wantLines) || i < len(gotLines); i++ {
		var w, g string
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if w != g {
			t.Fatalf("%s line %d changed:\n  was: %s\n  now: %s\n%s", file, i+1, w, g, Rule)
		}
	}
}
