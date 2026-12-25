package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestCommandTree(t *testing.T) {
	pluginEnv(t, map[string]string{"DATUM_PROJECT": "project-a", "DATUM_ORG": "org-a"})
	root := newRootCommand()
	if root.Name() != "metal" {
		t.Fatalf("root = %q", root.Name())
	}
	var paths []string
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, child := range c.Commands() {
			if child.Name() == "help" || child.Name() == "completion" {
				continue
			}
			paths = append(paths, strings.TrimPrefix(child.CommandPath(), "metal "))
			walk(child)
		}
	}
	walk(root)
	want := []string{"access", "access request", "bmc", "boot", "boot disk", "boot pxe", "images", "images get", "images list", "install", "installations", "installations describe", "installations get", "installations list", "installations wait", "power", "power cycle", "power off", "power on", "power restart", "power status", "reinstall"}
	slices.Sort(paths)
	if !slices.Equal(paths, want) {
		t.Fatalf("commands = %v, want %v", paths, want)
	}

	// The SDK's root flags default to what datumctl selected.
	for flag, value := range map[string]string{"project": "project-a", "org": "org-a", "output": "table"} {
		if f := root.PersistentFlags().Lookup(flag); f == nil || f.DefValue != value {
			t.Errorf("--%s = %v, want default %q", flag, f, value)
		}
	}
	for _, path := range [][]string{{"bmc"}, {"power", "on"}, {"power", "status"}, {"boot", "pxe"}} {
		c, _, err := root.Find(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{"namespace", "ttl", "kubeconfig", "context", "relay-ca-file"} {
			if c.Flags().Lookup(flag) == nil {
				t.Errorf("%v has no --%s", path, flag)
			}
		}
		if gateExempt(c) || !annotated(c, gateCheckOnlyAnnotation) {
			t.Errorf("%v is not gated check-only", path)
		}
	}
	for _, path := range [][]string{{"install"}, {"reinstall"}, {"images", "list"}, {"images", "get"}, {"installations", "list"}, {"installations", "get"}, {"installations", "describe"}, {"installations", "wait"}} {
		c, _, err := root.Find(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, flag := range []string{"namespace", "kubeconfig", "context"} {
			if c.Flags().Lookup(flag) == nil {
				t.Errorf("%v has no --%s", path, flag)
			}
		}
		if gateExempt(c) || !annotated(c, gateCheckOnlyAnnotation) {
			t.Errorf("%v is not gated check-only", path)
		}
	}
	if c, _, _ := root.Find([]string{"reinstall"}); c.Flags().Lookup("replaces") == nil {
		t.Error("reinstall has no --replaces")
	}
	if c, _, _ := root.Find([]string{"boot", "pxe"}); c.Flags().Lookup("restart") == nil {
		t.Error("boot pxe has no --restart")
	}
	for _, path := range [][]string{{"access"}, {"access", "request"}} {
		if c, _, _ := root.Find(path); !gateExempt(c) {
			t.Errorf("%v is gated", path)
		}
	}
}

func TestManifest(t *testing.T) {
	m := manifest()
	if m.Name != "metal" || m.APIVersion != 1 || m.MinAPIVersion != 1 || m.Description == "" {
		t.Fatalf("manifest = %+v", m)
	}
}
