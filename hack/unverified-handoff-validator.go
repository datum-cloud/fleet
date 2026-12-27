//go:build ignore

// Fails when a Kustomize root turns on the manager's unverified-handoff
// setting, or gives the manager an argument that could turn it on unseen, and
// is not one of the lab roots listed below. See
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
	"path"
	"path/filepath"
	"regexp"
	"slices"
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
	"overlays/physical-catalog-staging": "the non-production physical catalog overlay, whose new servers have never been wiped",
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
		found, unseen, err := renders(root)
		if err != nil {
			// A root that does not render proves nothing about itself.
			failures = append(failures, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if _, lab := labRoots[name]; !lab {
			for _, reason := range unseen {
				failures = append(failures, fmt.Sprintf("%s could turn on --%s unseen: %s", name, setting, reason))
			}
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
// setting, as "Kind/name", and the reasons a manager's arguments could name
// it only in the cluster.
func renders(root string) (found, unseen []string, err error) {
	output, err := exec.Command("kustomize", "build", root).CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("kustomize build: %w: %s", err, bytes.TrimSpace(output))
	}
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(output)))
	for {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		var object map[string]any
		if err := yaml.Unmarshal(document, &object); err != nil {
			return nil, nil, err
		}
		kind, _ := object["kind"].(string)
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		for _, reason := range unseenArguments(name, object) {
			unseen = append(unseen, kind+"/"+name+" "+reason)
		}
		if names(object) {
			found = append(found, kind+"/"+name)
		}
	}
	sort.Strings(found)
	return found, unseen, nil
}

// unseenArguments checks every manager container in the decoded object named
// workload, at any depth, so each workload kind's Pod template is covered.
func unseenArguments(workload string, value any) []string {
	var reasons []string
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			reasons = append(reasons, unseenArguments(workload, item)...)
		}
	case map[string]any:
		for key, item := range typed {
			if list, ok := item.([]any); ok && (key == "containers" || key == "initContainers") {
				for _, entry := range list {
					if container, ok := entry.(map[string]any); ok {
						reasons = append(reasons, managerArguments(workload, container)...)
					}
				}
				continue
			}
			reasons = append(reasons, unseenArguments(workload, item)...)
		}
	}
	return reasons
}

// unknown stands for text the rendered output does not show. It is in no
// YAML string.
const unknown = "\x00"

var (
	// Kubernetes replaces $(NAME) in a command, an argument and a variable's
	// value. $$ is an escaped $, so $$(NAME) stays as text.
	reference = regexp.MustCompile(`\$\$|\$\(([^)]*)\)`)
	// Flux replaces ${NAME} in the rendered text, before it is applied.
	substitution = regexp.MustCompile(`\$\{[^}]*\}?`)
)

// managerArguments returns why a container that runs the manager could be
// given the setting without the rendered output naming it. A value the output
// does not show may only follow "--flag=": Kubernetes never splits an
// argument, so it cannot name another flag there.
func managerArguments(workload string, container map[string]any) []string {
	command, commandShown := texts(container["command"])
	args, argsShown := texts(container["args"])
	values := environment(container)
	// A command the output does not show could be the manager.
	if commandShown && !runsManager(workload, container, command, args, values) {
		return nil
	}
	name, _ := container["name"].(string)
	var reasons []string
	if !commandShown {
		reasons = append(reasons, fmt.Sprintf("container %q command %v is not a list of strings", name, container["command"]))
	}
	if !argsShown {
		reasons = append(reasons, fmt.Sprintf("container %q args %v is not a list of strings", name, container["args"]))
	}
	for _, argument := range append(slices.Clone(command), args...) {
		expanded := expand(argument, values)
		// A substitution can hold a line break, so it can add an argument
		// wherever it stands.
		if found := substitution.FindString(argument + "\n" + expanded); found != "" {
			reasons = append(reasons, fmt.Sprintf("container %q argument %q takes the substitution %s, which is not resolved here", name, argument, found))
			continue
		}
		if strings.Contains(expanded, setting) && !strings.Contains(argument, setting) {
			reasons = append(reasons, fmt.Sprintf("container %q argument %q expands to %q", name, argument, expanded))
			continue
		}
		flag, _, _ := strings.Cut(expanded, "=")
		if !strings.Contains(expanded, unknown) || strings.HasPrefix(flag, "-") && flag != expanded && !strings.Contains(flag, unknown) {
			continue
		}
		for _, match := range reference.FindAllStringSubmatch(argument, -1) {
			if match[0] != "$$" && strings.Contains(expand(match[0], values), unknown) {
				reasons = append(reasons, fmt.Sprintf("container %q argument %q takes variable %s, which is not a literal value or a fieldRef in that container", name, argument, match[1]))
			}
		}
	}
	return reasons
}

// runsManager reports whether a container runs the manager, or could: by its
// command and arguments, since a command can be a wrapper that starts the program
// its arguments name, or, with no command, by its name, its workload's name, or the image whose
// entrypoint is the manager. A program or an image name the output does not
// show could be the manager.
func runsManager(workload string, container map[string]any, command, args []string, values map[string]string) bool {
	if len(command) != 0 {
		program := expand(command[0], values)
		return strings.Contains(program, unknown) || substitution.MatchString(program) ||
			slices.ContainsFunc(append(slices.Clone(command), args...), func(text string) bool {
				return strings.Contains(expand(text, values), "fleet-manager")
			})
	}
	name, _ := container["name"].(string)
	image, _ := container["image"].(string)
	image, _, _ = strings.Cut(substitution.ReplaceAllString(image, unknown), "@")
	repository, _, _ := strings.Cut(path.Base(image), ":")
	return workload == "fleet-manager" || name == "fleet-manager" || name == "manager" ||
		repository == "fleet" || strings.Contains(image, "fleet-manager") || strings.Contains(repository, unknown)
}

// environment returns the container's variables as Kubernetes sets them, in
// order. A value the output does not show holds unknown.
func environment(container map[string]any) map[string]string {
	values := map[string]string{}
	list, _ := container["env"].([]any)
	for _, item := range list {
		variable, _ := item.(map[string]any)
		name, _ := variable["name"].(string)
		source, _ := variable["valueFrom"].(map[string]any)
		field, _ := source["fieldRef"].(map[string]any)
		fieldPath, _ := field["fieldPath"].(string)
		switch {
		case source == nil:
			value, _ := variable["value"].(string)
			values[name] = expand(value, values)
		// A label or an annotation holds any text. Every other field is the
		// Pod's own name, namespace, account, node or address.
		case fieldPath != "" && !strings.HasPrefix(fieldPath, "metadata.labels") && !strings.HasPrefix(fieldPath, "metadata.annotations"):
			values[name] = "<" + fieldPath + ">"
		default:
			values[name] = unknown
		}
	}
	return values
}

// expand replaces each reference in text. A name that env does not set is
// unknown: envFrom could set it.
func expand(text string, values map[string]string) string {
	return reference.ReplaceAllStringFunc(text, func(match string) string {
		if match == "$$" {
			return "$"
		}
		if value, ok := values[match[2:len(match)-1]]; ok {
			return value
		}
		return unknown
	})
}

// texts returns a list's strings, and whether the value is absent or a list
// of nothing else.
func texts(value any) ([]string, bool) {
	list, ok := value.([]any)
	shown := ok || value == nil
	var out []string
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			shown = false
			continue
		}
		out = append(out, text)
	}
	return out, shown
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
