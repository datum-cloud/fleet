package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// newMetalClient returns a client for the project's Machines, Installations
// and MachineImages. Tests replace it.
var newMetalClient = func(c credentials) (client.Client, error) {
	config, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}

// isTerminal reports whether stdin or stderr is a terminal. Tests replace
// it.
var isTerminal = func(f any) bool {
	file, ok := f.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

// pollInterval is how often a wait reads the Installation. Tests shorten it.
var pollInterval = 3 * time.Second

// apiOptions are the flags every images, installations and install command
// shares.
type apiOptions struct {
	namespace, kubeconfig, context string
}

func (o *apiOptions) register(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&o.namespace, "namespace", "default", "namespace of the project's Machines, Installations and images")
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig of the project's API, instead of the project datumctl selected; skips the Bare Metal access check")
	flags.StringVar(&o.context, "context", "", "context in --kubeconfig to use; needs --kubeconfig")
	cmd.ValidArgsFunction = plugin.WithFlagCompletion(nil)
}

func (o *apiOptions) client(cmd *cobra.Command) (client.Client, error) {
	return newMetalClient(credentials{Kubeconfig: o.kubeconfig, Context: o.context, Project: projectOf(cmd), Plugin: plugin.Context()})
}

// scope is the flags a printed next-step command needs to act on the same
// project and namespace as this one.
func (o *apiOptions) scope(cmd *cobra.Command) string {
	var parts []string
	if o.kubeconfig == "" {
		if project := projectOf(cmd); project != "" {
			parts = append(parts, "--project", shellQuote(project))
		}
	} else {
		parts = append(parts, "--kubeconfig", shellQuote(o.kubeconfig))
		if o.context != "" {
			parts = append(parts, "--context", shellQuote(o.context))
		}
	}
	if o.namespace != "default" {
		parts = append(parts, "--namespace", shellQuote(o.namespace))
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

// shellQuote quotes a value for a command a person copies, when it needs it.
func shellQuote(value string) string {
	if value != "" && strings.Trim(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@+,") == "" {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// checkOutput refuses an --output other than table, json or yaml.
func checkOutput(cmd *cobra.Command) (string, error) {
	output := outputOf(cmd)
	if output != "table" && output != "json" && output != "yaml" {
		return "", usagef("--output must be table, json or yaml")
	}
	return output, nil
}

// printObject writes one API object as JSON or YAML, without its
// managedFields, which are the API server's bookkeeping.
func printObject(w io.Writer, output string, object runtime.Object) error {
	object = withoutManagedFields(object)
	if output == "yaml" {
		data, err := yaml.Marshal(object)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(object)
}

// typed sets the kind of an object read with the typed client, which leaves
// it empty, so a printed object says what it is.
// withoutManagedFields copies an object, or a list and its items, with no
// managedFields.
func withoutManagedFields(object runtime.Object) runtime.Object {
	object = object.DeepCopyObject()
	clearFields := func(o runtime.Object) error {
		if accessor, err := meta.Accessor(o); err == nil {
			accessor.SetManagedFields(nil)
		}
		return nil
	}
	if meta.IsListType(object) {
		_ = meta.EachListItem(object, clearFields)
	} else {
		_ = clearFields(object)
	}
	return object
}

func typed(object runtime.Object, kind string) runtime.Object {
	object.GetObjectKind().SetGroupVersionKind(fleetv1.GroupVersion.WithKind(kind))
	return object
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// tableTime formats a time for a table, or "-".
func tableTime(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

// longTime formats a time for a sentence, or "-".
func longTime(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}
