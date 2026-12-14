//go:build ignore

// Fails when a Kustomize root turns on the manager's unverified-handoff
// setting and is not one of the lab roots listed below. See
// config/README.md#unverified-handoff.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// setting is the manager flag without its dashes, so the check also finds
// it written as --flag=value, inside a longer string, or in a ConfigMap.
const setting = "physical-unverified-handoff"

// labRoots are the only roots, relative to the config tree, that may turn
// the setting on. Every other root fails if it does: a new root is refused
// until it is added here with its reason, and a production root is never
// added. Keep config/README.md#unverified-handoff in step.
var labRoots = map[string]string{
	"overlays/physical-catalog-staging": "the non-production physical catalog overlay, for a site that has no physical wipe worker yet",
}

// productionRoots are the roots this repository publishes for production.
// None may be listed in labRoots, whatever reason is given.
var productionRoots = []string{"milo", "overlays/management-plane"}

func main() {
	if len(os.Args) != 2 {
		fatalf("usage: %s CONFIG_ROOT", os.Args[0])
	}
	configRoot, err := filepath.Abs(os.Args[1])
	check(err)
	configRoot, err = filepath.EvalSymlinks(configRoot)
	check(err)
	for _, root := range productionRoots {
		if _, listed := labRoots[root]; listed {
			fatalf("%s is a production root and must never be allowed to turn on --%s", root, setting)
		}
	}

	var roots, sources []string
	check(filepath.WalkDir(configRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		switch entry.Name() {
		case "kustomization.yaml", "kustomization.yml", "Kustomization":
			roots = append(roots, filepath.Dir(path))
		}
		// Documentation may name the setting. Everything else is input
		// to a render, here or in a deploying repository.
		if strings.EqualFold(filepath.Ext(path), ".md") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(setting)) {
			sources = append(sources, path)
		}
		return nil
	}))
	if len(roots) == 0 {
		fatalf("no Kustomize root found below %s", configRoot)
	}
	sort.Strings(roots)

	var failures []string
	// A file that names the setting outside a lab root can reach any root
	// that includes it, such as a component a deploying repository adds.
	for _, source := range sources {
		if lab := labRootOf(configRoot, filepath.Dir(source)); lab == "" {
			failures = append(failures, fmt.Sprintf("%s names --%s outside a lab root", relative(configRoot, source), setting))
		}
	}
	enabled := map[string]bool{}
	for _, root := range roots {
		name := relative(configRoot, root)
		found, err := renders(root)
		if err != nil {
			// A root that does not render proves nothing about itself.
			failures = append(failures, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if len(found) == 0 {
			continue
		}
		enabled[name] = true
		if _, lab := labRoots[name]; !lab {
			failures = append(failures, fmt.Sprintf("%s turns on --%s in %s; only a listed lab root may, and a production root never", name, setting, strings.Join(found, ", ")))
		}
	}
	// A listed root that is gone, or no longer turns the setting on, is a
	// standing exemption nobody uses: remove it from the list.
	for root := range labRoots {
		if !enabled[root] {
			failures = append(failures, fmt.Sprintf("%s is listed as a lab root but does not turn on --%s; remove it from the list", root, setting))
		}
	}
	if len(failures) != 0 {
		sort.Strings(failures)
		fatalf("%s", strings.Join(failures, "\n"))
	}
}

// labRootOf returns the lab root a directory is in, or "".
func labRootOf(configRoot, dir string) string {
	name := relative(configRoot, dir)
	for root := range labRoots {
		if name == root || strings.HasPrefix(name, root+"/") {
			return root
		}
	}
	return ""
}

// renders builds a root and returns the objects whose content names the
// setting, as "Kind/name".
func renders(root string) ([]string, error) {
	output, err := exec.Command("kustomize", "build", root).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("kustomize build: %w: %s", err, bytes.TrimSpace(output))
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(output)))
	var found []string
	for {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		var object map[string]any
		if err := yaml.Unmarshal(document, &object); err != nil {
			return nil, err
		}
		if !names(object) {
			continue
		}
		kind, _ := object["kind"].(string)
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		found = append(found, kind+"/"+name)
	}
	sort.Strings(found)
	return found, nil
}

// names reports whether any key or string value of a decoded object names
// the setting. Decoding first means YAML quoting, folding or escapes cannot
// hide it.
func names(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.Contains(typed, setting)
	case []any:
		for _, item := range typed {
			if names(item) {
				return true
			}
		}
	case map[string]any:
		for key, item := range typed {
			if strings.Contains(key, setting) || names(item) {
				return true
			}
		}
	}
	return false
}

func relative(root, path string) string {
	name, err := filepath.Rel(root, path)
	check(err)
	return filepath.ToSlash(name)
}

func check(err error) {
	if err != nil {
		fatalf("%v", err)
	}
}

func fatalf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...); os.Exit(1) }
