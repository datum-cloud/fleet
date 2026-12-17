package bmctest

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

var update = flag.Bool("update", false, "rewrite the fault list in docs/troubleshooting/bmc-faults.md")

var untestedFaults = []int{}

const (
	catalogFile = "docs/troubleshooting/bmc-faults.yaml"
	pageFile    = "docs/troubleshooting/bmc-faults.md"
	listBegin   = "<!-- faults:begin -->\n"
	listEnd     = "<!-- faults:end -->\n"
)

type catalogedFault struct {
	Issue    int    `json:"issue"`
	Title    string `json:"title"`
	Vendor   string `json:"vendor"`
	Model    string `json:"model"`
	Firmware string `json:"firmware"`
	Symptom  string `json:"symptom"`
	Fix      struct {
		State   string `json:"state"`
		Pulls   []int  `json:"pulls"`
		Summary string `json:"summary"`
	} `json:"fix"`
	Tests    []catalogedTest `json:"tests"`
	Untested string          `json:"untested"`
	Fixture  struct {
		Source string `json:"source"`
		From   string `json:"from"`
	} `json:"fixture"`
	Hardware struct {
		Result   string `json:"result"`
		Evidence string `json:"evidence"`
	} `json:"hardware"`
}

type catalogedTest struct {
	Package string `json:"package"`
	Name    string `json:"name"`
	Proves  string `json:"proves"`
}

func checkCatalog(root string, data []byte, untested []int) ([]catalogedFault, error) {
	var catalog struct {
		Faults []catalogedFault `json:"faults"`
	}
	if err := yaml.UnmarshalStrict(data, &catalog); err != nil {
		return nil, err
	}
	if len(catalog.Faults) == 0 {
		return nil, errors.New("the catalog has no entries")
	}
	var errs []error
	seen := map[int]bool{}
	packages := map[string]map[string]bool{}
	for index, fault := range catalog.Faults {
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("entry %d, issue %d: %s", index+1, fault.Issue, fmt.Sprintf(format, args...)))
		}
		if fault.Issue <= 0 {
			fail("issue is required")
		}
		if seen[fault.Issue] {
			fail("the issue has two entries")
		}
		seen[fault.Issue] = true
		for _, field := range []struct{ name, value string }{
			{"title", fault.Title}, {"vendor", fault.Vendor}, {"model", fault.Model}, {"firmware", fault.Firmware}, {"symptom", fault.Symptom},
			{"fix.summary", fault.Fix.Summary}, {"fixture.from", fault.Fixture.From}, {"hardware.evidence", fault.Hardware.Evidence},
		} {
			if strings.TrimSpace(field.value) == "" {
				fail("%s is required", field.name)
			}
		}
		for _, field := range []struct {
			name, value string
			allowed     []string
		}{
			{"fix.state", fault.Fix.State, []string{"merged", "partial", "none"}},
			{"fixture.source", fault.Fixture.Source, []string{"recorded", "partly", "described"}},
			{"hardware.result", fault.Hardware.Result, []string{"worked", "partly", "unproven"}},
		} {
			if !slices.Contains(field.allowed, field.value) {
				fail("%s is %q, want one of %s", field.name, field.value, strings.Join(field.allowed, ", "))
			}
		}
		fixed := fault.Fix.State != "none"
		if fixed != (len(fault.Fix.Pulls) != 0) {
			fail("fix.pulls names the pull requests of a fix, and only of a fix")
		}
		if !fixed && fault.Hardware.Result != "unproven" {
			fail("a fault with no fix cannot have a hardware result")
		}
		if len(fault.Tests) == 0 {
			switch {
			case fault.Untested == "":
				fail("names no test")
			case fixed:
				fail("a fix needs a test")
			case !slices.Contains(untested, fault.Issue):
				fail("is untested and not listed in untestedFaults")
			}
			continue
		}
		if fault.Untested != "" || slices.Contains(untested, fault.Issue) {
			fail("has tests, so remove untested and its place in untestedFaults")
		}
		if fixed && !slices.ContainsFunc(fault.Tests, func(test catalogedTest) bool { return test.Proves == "fix" }) {
			fail("no test proves the fix")
		}
		for _, test := range fault.Tests {
			if test.Proves != "fault" && (test.Proves != "fix" || !fixed) {
				fail("%s proves %q, want fault, or fix where there is one", test.Name, test.Proves)
			}
			tests, ok := packages[test.Package]
			if !ok {
				var err error
				if tests, err = testsCIRuns(root, test.Package); err != nil {
					fail("package %q: %v", test.Package, err)
				}
				packages[test.Package] = tests
			}
			if !tests[test.Name] {
				fail("package %q has no test %q", test.Package, test.Name)
			}
		}
	}
	for _, issue := range untested {
		if !seen[issue] {
			errs = append(errs, fmt.Errorf("untestedFaults lists issue %d, which has no entry", issue))
		}
	}
	return catalog.Faults, errors.Join(errs...)
}

var testName = regexp.MustCompile(`^Test([^a-z].*)?$`)

func testsCIRuns(root, path string) (map[string]bool, error) {
	if path == "" || !filepath.IsLocal(filepath.FromSlash(path)) {
		return nil, errors.New("want a directory of this module")
	}
	linux := build.Default
	linux.GOOS, linux.GOARCH, linux.CgoEnabled = "linux", "amd64", true
	found, err := linux.ImportDir(filepath.Join(root, filepath.FromSlash(path)), 0)
	if err != nil {
		return nil, err
	}
	tests := map[string]bool{}
	for _, name := range append(found.TestGoFiles, found.XTestGoFiles...) {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(found.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, declaration := range file.Decls {
			if function, ok := declaration.(*ast.FuncDecl); ok && isTest(function) {
				tests[function.Name.Name] = true
			}
		}
	}
	return tests, nil
}

func isTest(function *ast.FuncDecl) bool {
	if function.Recv != nil || function.Name.Name == "TestMain" || !testName.MatchString(function.Name.Name) || function.Type.Params.NumFields() != 1 {
		return false
	}
	pointer, ok := function.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	selector, ok := pointer.X.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == "T"
}

func catalog(t *testing.T) (root string, data []byte) {
	t.Helper()
	root = Root(t)
	data, err := os.ReadFile(filepath.Join(root, catalogFile))
	if err != nil {
		t.Fatal(err)
	}
	return root, data
}

func TestFaultCatalog(t *testing.T) {
	root, data := catalog(t)
	if _, err := checkCatalog(root, data, untestedFaults); err != nil {
		t.Fatalf("%s:\n%v", catalogFile, err)
	}
}

func TestFaultPage(t *testing.T) {
	root, data := catalog(t)
	faults, err := checkCatalog(root, data, untestedFaults)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, pageFile)
	page, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, rest, begun := strings.Cut(string(page), listBegin)
	_, after, ended := strings.Cut(rest, listEnd)
	if !begun || !ended {
		t.Fatalf("%s has no generated list", pageFile)
	}
	want := before + listBegin + render(faults) + listEnd + after
	if want == string(page) {
		return
	}
	if !*update {
		t.Fatalf("%s is out of date: run go test ./internal/bmctest -run TestFaultPage -update", pageFile)
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
}

func render(faults []catalogedFault) string {
	const repository = "https://github.com/datum-cloud/fleet/"
	line := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	cell := func(text string) string { return strings.ReplaceAll(line(text), "|", `\|`) }
	var out strings.Builder
	out.WriteString("\n| Issue | Fault | Vendor and model | Fix | On hardware |\n| --- | --- | --- | --- | --- |\n")
	for _, fault := range faults {
		fmt.Fprintf(&out, "| [%d](%sissues/%d) | %s | %s, %s | `%s` | `%s` |\n", fault.Issue, repository, fault.Issue,
			cell(fault.Title), cell(fault.Vendor), cell(fault.Model), fault.Fix.State, fault.Hardware.Result)
	}
	for _, fault := range faults {
		fmt.Fprintf(&out, "\n### %d: %s\n\n", fault.Issue, line(fault.Title))
		fmt.Fprintf(&out, "- **Seen on:** vendor %s, model %s, BMC firmware %s\n", line(fault.Vendor), line(fault.Model), line(fault.Firmware))
		fmt.Fprintf(&out, "- **Symptom:** %s\n", line(fault.Symptom))
		var pulls []string
		for _, pull := range fault.Fix.Pulls {
			pulls = append(pulls, fmt.Sprintf("[%d](%spull/%d)", pull, repository, pull))
		}
		merged := ""
		if len(pulls) != 0 {
			merged = " in " + strings.Join(pulls, ", ")
		}
		fmt.Fprintf(&out, "- **Fix:** `%s`%s. %s\n", fault.Fix.State, merged, line(fault.Fix.Summary))
		if len(fault.Tests) == 0 {
			fmt.Fprintf(&out, "- **Tests:** none. %s\n", line(fault.Untested))
		} else {
			out.WriteString("- **Tests:**\n")
		}
		for _, test := range fault.Tests {
			fmt.Fprintf(&out, "  - `%s` in `%s`, proves the %s\n", test.Name, test.Package, test.Proves)
		}
		fmt.Fprintf(&out, "- **Fixture:** `%s`. %s\n", fault.Fixture.Source, line(fault.Fixture.From))
		fmt.Fprintf(&out, "- **On hardware:** `%s`. %s\n", fault.Hardware.Result, line(fault.Hardware.Evidence))
	}
	out.WriteString("\n")
	return out.String()
}

func TestFaultCatalogCheckFails(t *testing.T) {
	const entry = `faults:
- issue: 1
  title: t
  vendor: v
  model: m
  firmware: f
  symptom: s
  fix: {state: merged, pulls: [2], summary: s}
  tests: [{package: internal/bmctest, name: TestFaultCatalog, proves: fix}]
  fixture: {source: described, from: f}
  hardware: {result: unproven, evidence: e}
`
	const tests = "  tests: [{package: internal/bmctest, name: TestFaultCatalog, proves: fix}]\n"
	const fix = "fix: {state: merged, pulls: [2], summary: s}"
	const none = "fix: {state: none, summary: s}"
	root := Root(t)
	edit := func(pairs ...string) string {
		t.Helper()
		out := entry
		for i := 0; i < len(pairs); i += 2 {
			if !strings.Contains(out, pairs[i]) {
				t.Fatalf("%q is not in the entry", pairs[i])
			}
			out = strings.Replace(out, pairs[i], pairs[i+1], 1)
		}
		return out
	}
	for name, test := range map[string]struct {
		catalog  string
		untested []int
		want     string
	}{
		"a valid entry":                    {catalog: entry},
		"an empty file":                    {catalog: "", want: "no entries"},
		"an empty list":                    {catalog: "faults: []\n", want: "no entries"},
		"another key":                      {catalog: strings.Replace(entry, "faults:", "fault:", 1), want: "unknown field"},
		"no tests":                         {catalog: edit(tests, ""), want: "names no test"},
		"an empty test list":               {catalog: edit(tests, "  tests: []\n"), want: "names no test"},
		"a test that does not exist":       {catalog: edit("TestFaultCatalog", "TestNoSuchFault"), want: `has no test "TestNoSuchFault"`},
		"a subtest name":                   {catalog: edit("TestFaultCatalog", "TestFaultCatalog/x"), want: "has no test"},
		"a function that is not a test":    {catalog: edit("TestFaultCatalog", "checkCatalog"), want: "has no test"},
		"a package that does not exist":    {catalog: edit("internal/bmctest", "internal/nowhere"), want: "internal/nowhere"},
		"a package outside the module":     {catalog: edit("internal/bmctest", "../elsewhere"), want: "want a directory of this module"},
		"no firmware":                      {catalog: edit("  firmware: f\n", ""), want: "firmware is required"},
		"no symptom":                       {catalog: edit("symptom: s", `symptom: " "`), want: "symptom is required"},
		"no fix":                           {catalog: edit("  "+fix+"\n", ""), want: "fix.state"},
		"no fixture source":                {catalog: edit("source: described, ", ""), want: "fixture.source"},
		"no hardware result":               {catalog: edit("result: unproven, ", ""), want: "hardware.result"},
		"an invented hardware result":      {catalog: edit("unproven", "probably"), want: "hardware.result"},
		"a misspelled field":               {catalog: edit("symptom:", "symptoms:"), want: "unknown field"},
		"two entries for an issue":         {catalog: entry + strings.TrimPrefix(entry, "faults:\n"), want: "two entries"},
		"a fix only shown as a fault":      {catalog: edit("proves: fix", "proves: fault"), want: "no test proves the fix"},
		"a fix with no pull request":       {catalog: edit(", pulls: [2]", ""), want: "fix.pulls"},
		"hardware proof of no fix":         {catalog: edit(fix, none, "proves: fix", "proves: fault", "unproven", "worked"), want: "cannot have a hardware result"},
		"an open fault with a test":        {catalog: edit(fix, none, "proves: fix", "proves: fault")},
		"an untested fault, listed":        {catalog: edit(fix, none, tests, "  untested: why\n"), untested: []int{1}},
		"an untested fault, not listed":    {catalog: edit(fix, none, tests, "  untested: why\n"), want: "not listed in untestedFaults"},
		"an untested fault with no reason": {catalog: edit(fix, none, tests, ""), untested: []int{1}, want: "names no test"},
		"an untested fix":                  {catalog: edit(tests, "  untested: why\n"), untested: []int{1}, want: "a fix needs a test"},
		"a listed fault that has a test":   {catalog: entry, untested: []int{1}, want: "has tests"},
		"a listed fault with no entry":     {catalog: entry, untested: []int{9}, want: "has no entry"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkCatalog(root, []byte(test.catalog), test.untested)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
		})
	}
}
