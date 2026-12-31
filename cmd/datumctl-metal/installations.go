package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// An Installation's phases, as the service writes them. An Installation
// with no phase has not been seen yet.
const (
	phaseReady  = "Ready"
	phaseFailed = "Failed"
	// phaseReplaced is final: a later install succeeded.
	phaseReplaced = "Replaced"
)

const (
	// exitDeclined: the confirmation was declined or mistyped. It is the
	// activation SDK's code for a declined prompt.
	exitDeclined = 9
	// exitInterrupted: Ctrl-C. Anything already created continues.
	exitInterrupted = 130
)

const noPredecessor = "None"

// overWorkload takes the predecessor's place in the derived name of an install
// that may erase a workload Fleet did not install, so it never shares a name
// with one that does not say so. No Installation can have this name.
const overWorkload = fleetv1.PredecessorExistingWorkload

// finished reports whether the service wrote an Installation's result.
func finished(installation *fleetv1.Installation) bool {
	return installation.Status.Phase == phaseReady || installation.Status.Phase == phaseFailed || installation.Status.Phase == phaseReplaced
}

// belongs reports whether an Installation is the Machine's: the service
// recorded it for this Machine, or has not matched it to a Machine yet and
// may still match it to this one. One recorded for an earlier Machine of the
// same name is not.
func belongs(installation *fleetv1.Installation, machine *fleetv1.Machine) bool {
	if installation.Spec.MachineRef.Name != machine.Name {
		return false
	}
	recorded := installation.Status.MachineUID
	return recorded == "" || recorded == string(machine.UID)
}

// mayHaveWritten reports whether a failed Installation may have written the
// disk. A result without an outcome is treated as if it may have.
func mayHaveWritten(installation *fleetv1.Installation) bool {
	if installation.Status.Phase != phaseFailed {
		return false
	}
	outcome := installation.Status.Outcome
	return outcome == nil || outcome.DiskEffect != "NothingSent" && outcome.DiskEffect != "Unchanged"
}

// diskEffect is what an ended Installation did to the disk, or "".
func diskEffect(installation *fleetv1.Installation) string {
	if outcome := installation.Status.Outcome; outcome != nil {
		return outcome.DiskEffect
	}
	return ""
}

// predecessorOf is the name of the Installation this one replaces, or None.
func predecessorOf(installation *fleetv1.Installation) string {
	if installation.Spec.ExpectedPredecessor.Type == "Installation" {
		return installation.Spec.ExpectedPredecessor.Name
	}
	return noPredecessor
}

// replacesWorkload reports whether an Installation says that it may erase a
// workload Fleet did not install.
func replacesWorkload(installation *fleetv1.Installation) bool {
	return installation.Spec.ExpectedPredecessor.Type == fleetv1.PredecessorExistingWorkload
}

// refusedForWorkload reports whether the service refused an Installation
// because it does not say that it may erase the server's workload.
func refusedForWorkload(installation *fleetv1.Installation) bool {
	ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready")
	return installation.Status.Phase == phaseFailed && ready != nil && ready.Reason == "WorkloadNotAcknowledged"
}

// history is the Installations of one namespace and its Machines.
type history struct {
	installations []fleetv1.Installation
	machines      map[string]*fleetv1.Machine
}

func readHistory(ctx context.Context, c client.Client, namespace string) (*history, error) {
	var installations fleetv1.InstallationList
	if err := c.List(ctx, &installations, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing Installations: %w", err)
	}
	var machines fleetv1.MachineList
	if err := c.List(ctx, &machines, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing Machines: %w", err)
	}
	h := &history{installations: installations.Items, machines: map[string]*fleetv1.Machine{}}
	for index := range machines.Items {
		h.machines[machines.Items[index].Name] = &machines.Items[index]
	}
	slices.SortFunc(h.installations, func(a, b fleetv1.Installation) int {
		if c := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return h, nil
}

// of returns the Machine's Installations, newest first.
func (h *history) of(machine *fleetv1.Machine) []*fleetv1.Installation {
	var result []*fleetv1.Installation
	for index := range h.installations {
		if belongs(&h.installations[index], machine) {
			result = append(result, &h.installations[index])
		}
	}
	return result
}

func (h *history) named(name string) *fleetv1.Installation {
	for index := range h.installations {
		if h.installations[index].Name == name {
			return &h.installations[index]
		}
	}
	return nil
}

func (h *history) exists(name string) bool { return h.named(name) != nil }

// current is the Machine's current Installation, as the Machine names it,
// and whether that one is stale: another Installation of the Machine failed
// and may have written the disk, after the current one completed or at a
// time not known. The Machine's record still names the current one, but its
// OS may be gone.
func (h *history) current(machine *fleetv1.Machine) (name string, stale bool) {
	ref := machine.Status.CurrentInstallationRef
	if ref == nil || ref.Name == "" {
		return "", false
	}
	return ref.Name, h.unknownSince(machine) != ""
}

// unknownSince names the newest Installation of the Machine that failed and
// may have written the disk, after the current one completed or at a time not
// known. It is "" when there is none.
func (h *history) unknownSince(machine *fleetv1.Machine) string {
	var name string
	var current *fleetv1.Installation
	if ref := machine.Status.CurrentInstallationRef; ref != nil {
		name, current = ref.Name, h.named(ref.Name)
	}
	for _, other := range h.of(machine) {
		if other.Name == name || !mayHaveWritten(other) {
			continue
		}
		if other.Status.CompletedAt == nil || current == nil || current.Status.CompletedAt == nil || other.Status.CompletedAt.After(current.Status.CompletedAt.Time) {
			return other.Name
		}
	}
	return ""
}

// adoptedReasons are the reasons Fleet writes on Ready for a bound server
// that ran a workload before Fleet took it over.
var adoptedReasons = []string{"Adopted", "AdoptedUnobserved", "AdoptedNetworkNotAttached"}

// workloadState is what is known of what a first install would erase on a
// Machine's server: a workload that Fleet did not install, or an OS of which
// the Machine names no install.
type workloadState int

const (
	noWorkload workloadState = iota
	runsWorkload
	// ranWorkload: a failed install may have written over it since.
	ranWorkload
	// unknownWorkload: Fleet does not say now whether there is one.
	unknownWorkload
	// unnamedOS: Fleet installed an OS, and the Machine names no install of
	// it.
	unnamedOS
	// unknownOS: an install may have changed the disk, and the Machine names
	// no current one.
	unknownOS
)

// fleetInstalled reports whether what an install would erase is, or may be, an
// OS of Fleet's own. The person says that it may go, as for a workload, and the
// request still says None: the service takes ExistingWorkload only while no
// install has succeeded on the server. None is refused once an install the
// Machine can name has succeeded, so it never replaces one not shown.
func (s workloadState) fleetInstalled() bool { return s == unnamedOS || s == unknownOS }

// workload reports whether the Machine's server was adopted with a workload,
// and no Installation has succeeded on it since. The Ready reason alone does
// not say so, because it stays after an install. The service also says so when
// it refuses an Installation that does not mention it. The reason CustodyLost
// replaces it on any Machine that Fleet bound to a server and can no longer
// confirm holds it. A Machine never bound has other reasons. With no current
// installation named, the Machine's OS status says whether an OS may be there
// all the same.
func (h *history) workload(machine *fleetv1.Machine) workloadState {
	mine := h.of(machine)
	if current, _ := h.current(machine); current != "" || slices.ContainsFunc(mine, func(i *fleetv1.Installation) bool { return i.Status.Phase == phaseReady }) {
		return noWorkload
	}
	refused := slices.ContainsFunc(mine, refusedForWorkload)
	if bound := apiMeta.FindStatusCondition(machine.Status.Conditions, "Bound"); !refused && bound != nil && bound.Status != metav1.ConditionTrue && bound.Reason == "CustodyLost" {
		return unknownWorkload
	}
	osState := ""
	if status := machine.Status.OperatingSystem; status != nil {
		osState = status.State
	}
	ready := apiMeta.FindStatusCondition(machine.Status.Conditions, "Ready")
	adopted := refused || ready != nil && slices.Contains(adoptedReasons, ready.Reason)
	switch {
	case osState == fleetv1.OSInstalled:
		return unnamedOS
	case !adopted && osState == fleetv1.OSUnknown:
		return unknownOS
	case !adopted:
		return noWorkload
	case slices.ContainsFunc(mine, mayHaveWritten):
		return ranWorkload
	}
	return runsWorkload
}

// workloadWarning says that an install erases the workload the Machine's
// server has, or may have, with a space after it. It is "" when there is none.
func workloadWarning(h *history, machine *fleetv1.Machine) string {
	switch h.workload(machine) {
	case runsWorkload:
		return fmt.Sprintf("Machine %s's server already runs a workload that Fleet did not install, and an install erases it. ", machine.Name)
	case ranWorkload:
		return fmt.Sprintf("Machine %s's server already ran a workload that Fleet did not install, and an install erases what is left of it. ", machine.Name)
	case unnamedOS:
		return fmt.Sprintf("Machine %s has an OS installed that Fleet can't tie to a named installation, and an install replaces what is on the boot disk. ", machine.Name)
	case unknownOS:
		return fmt.Sprintf("Fleet can't tell which OS Machine %s has, and an install replaces what is on the boot disk. ", machine.Name)
	case unknownWorkload:
		return fmt.Sprintf("Fleet cannot confirm now which server Machine %s holds, so it cannot tell whether the server runs a workload that an install would erase. ", machine.Name)
	}
	return ""
}

// currentMark is the CURRENT column of an Installation: yes, stale or "".
func (h *history) currentMark(installation *fleetv1.Installation) string {
	machine := h.machines[installation.Spec.MachineRef.Name]
	if machine == nil || !belongs(installation, machine) {
		return ""
	}
	name, stale := h.current(machine)
	switch {
	case name != installation.Name:
		return ""
	case stale:
		return "stale"
	}
	return "yes"
}

// newInstallationsCommand returns "datumctl metal installations".
func newInstallationsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "installations",
		Short: "Show and follow OS Installations",
		Long: "Show OS Installations and follow them until they finish. These commands\n" +
			"write nothing. An Installation cannot be cancelled, and deleting one does\n" +
			"not remove the OS it installed.",
	}
	markCheckOnly(cmd)
	cmd.AddCommand(newInstallationsListCommand(), newInstallationsGetCommand(), newInstallationsDescribeCommand(), newInstallationsWaitCommand())
	return cmd
}

func newInstallationsListCommand() *cobra.Command {
	var opts apiOptions
	var machineName string
	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List Installations, newest first, with each Machine's current one marked",
		Example: "  datumctl metal installations list --machine worker-01",
		Args:    exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			output, err := checkOutput(cmd)
			if err != nil {
				return err
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			h, err := readHistory(cmd.Context(), c, opts.namespace)
			if err != nil {
				return err
			}
			items := h.installations
			if machineName != "" {
				if h.machines[machineName] == nil {
					return fmt.Errorf("Machine %q does not exist in namespace %q", machineName, opts.namespace)
				}
				items = slices.DeleteFunc(slices.Clone(items), func(i fleetv1.Installation) bool { return i.Spec.MachineRef.Name != machineName })
			}
			if output != "table" {
				list := &fleetv1.InstallationList{Items: items}
				for index := range list.Items {
					typed(&list.Items[index], "Installation")
				}
				return printObject(cmd.OutOrStdout(), output, typed(list, "InstallationList"))
			}
			return printInstallationTable(cmd.OutOrStdout(), h, items)
		},
	}
	opts.register(cmd)
	cmd.Flags().StringVar(&machineName, "machine", "", "list only the Installations of this Machine")
	return cmd
}

func printInstallationTable(w io.Writer, h *history, items []fleetv1.Installation) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tMACHINE\tIMAGE\tPHASE\tDISK\tCREATED (UTC)\tCOMPLETED (UTC)\tCURRENT")
	for index := range items {
		installation := &items[index]
		created := installation.CreationTimestamp
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", installation.Name, installation.Spec.MachineRef.Name, installation.Spec.ImageRef.Name,
			orDash(installation.Status.Phase), orDash(diskEffect(installation)), tableTime(&created), tableTime(installation.Status.CompletedAt), h.currentMark(installation))
	}
	return tw.Flush()
}

func newInstallationsGetCommand() *cobra.Command {
	var opts apiOptions
	cmd := &cobra.Command{
		Use:     "get NAME",
		Short:   "Show one Installation, or with -o the API object",
		Example: "  datumctl metal installations get worker-01-7c2e91d4 -o json",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := checkOutput(cmd)
			if err != nil {
				return err
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			installation, err := getInstallation(cmd.Context(), c, opts.namespace, args[0])
			if err != nil {
				return err
			}
			if output != "table" {
				return printObject(cmd.OutOrStdout(), output, typed(installation, "Installation"))
			}
			h, err := readHistory(cmd.Context(), c, opts.namespace)
			if err != nil {
				return err
			}
			return printInstallationTable(cmd.OutOrStdout(), h, []fleetv1.Installation{*installation})
		},
	}
	opts.register(cmd)
	return cmd
}

func getInstallation(ctx context.Context, c client.Client, namespace, name string) (*fleetv1.Installation, error) {
	installation := &fleetv1.Installation{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, installation); apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("Installation %q does not exist in namespace %q", name, namespace)
	} else if err != nil {
		return nil, fmt.Errorf("reading Installation %q: %w", name, err)
	}
	return installation, nil
}

func newInstallationsDescribeCommand() *cobra.Command {
	var opts apiOptions
	cmd := &cobra.Command{
		Use:     "describe NAME",
		Short:   "Explain one Installation: request, result, disk and what to do next",
		Example: "  datumctl metal installations describe worker-01-7c2e91d4",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output := outputOf(cmd); output != "table" {
				return usagef("describe has no --output %s; use datumctl metal installations get -o %s", output, output)
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			installation, err := getInstallation(cmd.Context(), c, opts.namespace, args[0])
			if err != nil {
				return err
			}
			h, err := readHistory(cmd.Context(), c, opts.namespace)
			if err != nil {
				return err
			}
			describe(cmd.OutOrStdout(), h, installation)
			if installation.Status.Phase == phaseFailed {
				fmt.Fprintln(cmd.OutOrStdout())
				guidance(cmd.OutOrStdout(), h, installation, opts.scope(cmd))
			}
			return nil
		},
	}
	opts.register(cmd)
	return cmd
}

func describe(w io.Writer, h *history, installation *fleetv1.Installation) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Installation:\t%s\n", installation.Name)
	machine := h.machines[installation.Spec.MachineRef.Name]
	mark := h.currentMark(installation)
	about := "not its current installation"
	switch {
	case machine == nil:
		about = "the Machine does not exist"
	case !belongs(installation, machine):
		about = "for an earlier Machine of this name"
	case mark == "yes":
		about = "current installation"
	case mark == "stale":
		about = "current installation, but a later install may have written the disk"
	}
	fmt.Fprintf(tw, "Machine:\t%s (%s)\n", installation.Spec.MachineRef.Name, about)
	requested := "image " + installation.Spec.ImageRef.Name
	if n := len(installation.Spec.SSHAuthorizedKeys); n > 0 {
		requested += ", " + keyCount(n)
	}
	fmt.Fprintf(tw, "Requested:\t%s\n", requested)
	installed := "-"
	if resolved := installation.Status.ResolvedImage; resolved != nil && installation.Status.Phase == phaseReady {
		installed = resolved.Name + ", " + resolved.Digest
	} else if resolved != nil {
		installed = "- (admitted " + resolved.Name + ", " + resolved.Digest + ")"
	}
	fmt.Fprintf(tw, "Installed:\t%s\n", installed)
	replaces := predecessorOf(installation)
	if replaces == noPredecessor {
		replaces = "nothing (a first install)"
	}
	if replacesWorkload(installation) {
		replaces = "any workload Fleet did not install"
	}
	fmt.Fprintf(tw, "Replaces:\t%s\n", replaces)
	fmt.Fprintf(tw, "Phase:\t%s\n", orDash(installation.Status.Phase))
	fmt.Fprintf(tw, "Disk:\t%s\n", orDash(diskEffect(installation)))
	created := installation.CreationTimestamp
	fmt.Fprintf(tw, "Created:\t%s\n", longTime(&created))
	fmt.Fprintf(tw, "Completed:\t%s\n", longTime(installation.Status.CompletedAt))
	fmt.Fprintf(tw, "Login:\t%s\n", loginLine(installation, mark == "stale"))
	if ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready != nil {
		fmt.Fprintf(tw, "Status:\t%s: %s\n", ready.Reason, ready.Message)
	}
	_ = tw.Flush()
}

func loginLine(installation *fleetv1.Installation, stale bool) string {
	login := installation.Status.Login
	switch {
	case login != nil && login.Address != "":
		line := "ssh " + login.User + "@" + login.Address
		if stale {
			line += " (a later install may have written the disk, so this OS may be gone)"
		}
		return line
	case login != nil:
		return "user " + login.User + "; the service has no address for it"
	case len(installation.Spec.SSHAuthorizedKeys) == 0:
		return "none. This Installation set no SSH keys."
	case installation.Status.Phase == phaseReady:
		return "none reported"
	}
	return "-"
}

// retrySafe is the retry safety, in an Installation's outcome, of an install
// that may be asked for again as it was.
const retrySafe = "Safe"

// guidance explains a failed Installation: the service's reason and
// sentence, what is known of the disk, and the command its recorded outcome
// calls for. It suggests the same request again only when the outcome says
// that is safe and the Machine still runs what the request replaces. It gives
// no command for an Installation with no outcome, or when a later install
// finished.
func guidance(w io.Writer, h *history, installation *fleetv1.Installation, scope string) {
	reason, message := "InstallationFailed", ""
	if ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready != nil {
		reason, message = ready.Reason, ready.Message
	}
	fmt.Fprintf(w, "Installation %s failed (%s). %s\n", installation.Name, reason, message)
	outcome := installation.Status.Outcome
	later := installedSince(h, installation)
	switch {
	case mayHaveWritten(installation) && later != "":
		fmt.Fprintf(w, "The disk may have been written, but %s has installed over it since.\n", later)
	case mayHaveWritten(installation):
		fmt.Fprintln(w, "The disk may have been written, so the OS on it is unknown. Reinstall before using the Machine.")
	default:
		fmt.Fprintln(w, "The disk was not written.")
	}
	if outcome == nil {
		fmt.Fprintln(w, "The service recorded no outcome for this Installation, so it does not say whether trying again is safe.")
		return
	}
	again := outcome.Retry.Safety == retrySafe && !mayHaveWritten(installation)
	switch {
	case again, outcome.Next == fleetv1.InstallNextReinstall, outcome.Next == fleetv1.InstallNextReplaceWorkload:
	default:
		advice := outcome.Retry.Reason
		if outcome.Cause != nil {
			// The cause's words are the service's sentence, printed above.
			advice = strings.TrimSpace(strings.TrimPrefix(advice, outcome.Cause.Message))
		}
		if advice != "" {
			fmt.Fprintln(w, advice)
		}
		return
	}
	machine := h.machines[installation.Spec.MachineRef.Name]
	if machine == nil {
		fmt.Fprintf(w, "Machine %s does not exist any more.\n", installation.Spec.MachineRef.Name)
		return
	}
	if !belongs(installation, machine) {
		return
	}
	keys := len(installation.Spec.SSHAuthorizedKeys) > 0
	image := installation.Spec.ImageRef.Name
	current, stale := h.current(machine)
	replaces := predecessorOf(installation)
	if replaces == noPredecessor {
		replaces = ""
	}
	retry := again && current == replaces
	if !retry && (later != "" || again && current != "" && !stale) {
		fmt.Fprintf(w, "The Machine now runs %s.\n", current)
		return
	}
	if warning := workloadWarning(h, machine); warning != "" {
		fmt.Fprintln(w, strings.TrimSpace(warning))
	}
	var command string
	switch {
	case retry:
		fmt.Fprintln(w, "To try again, run:")
		command = suggestion(h, machine, replaces, image, keys, scope)
	case outcome.Next == fleetv1.InstallNextReplaceWorkload && current == "":
		fmt.Fprintln(w, "To install and replace the workload, run:")
		command = suggestion(h, machine, "", image, keys, scope)
	default:
		// Act on the Machine as it is now. One that never wrote was
		// overtaken by a newer install.
		if newer := h.unknownSince(machine); newer != "" && newer != installation.Name {
			fmt.Fprintf(w, "Installation %s may have written the disk, so the Machine's OS is unknown. Reinstall before using it.\n", newer)
		}
		if current != "" {
			fmt.Fprintf(w, "The Machine now runs %s. To replace it, run:\n", current)
		} else {
			fmt.Fprintln(w, "The Machine has no current installation. To install it, run:")
		}
		command = suggestion(h, machine, current, image, keys, scope)
	}
	fmt.Fprintln(w, "  "+command)
}

// installedSince names the Machine's current installation when it finished
// after installation and no installation that may have written the disk
// finished after it, so what installation left on the disk is gone. It is ""
// otherwise.
func installedSince(h *history, installation *fleetv1.Installation) string {
	machine := h.machines[installation.Spec.MachineRef.Name]
	if machine == nil || !belongs(installation, machine) {
		return ""
	}
	name, stale := h.current(machine)
	current := h.named(name)
	if name == "" || name == installation.Name || stale || current == nil || current.Status.CompletedAt == nil || installation.Status.CompletedAt == nil ||
		!current.Status.CompletedAt.After(installation.Status.CompletedAt.Time) {
		return ""
	}
	return name
}

// suggestion is the command to request an install of image on the Machine
// that replaces the named installation, or none for "". It adds a new
// --name when the request's derived name is taken.
func suggestion(h *history, machine *fleetv1.Machine, replaces, image string, keys bool, scope string) string {
	predecessor := replaces
	verb := "reinstall"
	if replaces == "" {
		predecessor, verb = noPredecessor, "install"
	}
	parts := []string{"datumctl metal", verb, shellQuote(machine.Name), "--image", shellQuote(image)}
	if keys {
		parts = append(parts, "--ssh-key KEY-FILE")
	} else {
		parts = append(parts, "--no-ssh-key")
	}
	if replaces != "" {
		parts = append(parts, "--replaces", shellQuote(replaces))
	} else if workload := h.workload(machine); workload != noWorkload {
		if !workload.fleetInstalled() {
			predecessor = overWorkload
		}
		parts = append(parts, "--replace-workload")
	}
	derived := derivedName(machine, predecessor, image)
	first := h.named(derivedName(machine, noPredecessor, image))
	switch {
	case h.exists(derived):
		parts = append(parts, "--name", retryName(h, derived))
	case predecessor == overWorkload && first != nil && !refusedForWorkload(first):
		// Without a name, install would find this earlier request again.
		parts = append(parts, "--name", derived)
	case predecessor == noPredecessor && h.exists(derivedName(machine, overWorkload, image)):
		// The same holds for one that may erase a workload.
		parts = append(parts, "--name", derived)
	}
	return strings.Join(parts, " ") + scope
}

// retryName is the first unused name of base-2, base-3 and so on.
func retryName(h *history, base string) string {
	for n := 2; ; n++ {
		if name := fmt.Sprintf("%s-%d", base, n); !h.exists(name) {
			return name
		}
	}
}

func newInstallationsWaitCommand() *cobra.Command {
	var opts apiOptions
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait NAME",
		Short: "Wait for an Installation to finish; it writes nothing",
		Long: "Wait for an Installation to finish. It exits 0 when the Installation is\n" +
			"ready, 1 when it failed or does not exist, 3 when the time runs out or the\n" +
			"Installation is deleted, and 130 when interrupted. Neither a timeout nor\n" +
			"Ctrl-C stops the install.",
		Example: "  datumctl metal installations wait worker-01-7c2e91d4 --timeout 30m",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, err := checkOutput(cmd)
			if err != nil {
				return err
			}
			if timeout <= 0 {
				return usagef("--timeout must be positive")
			}
			c, err := opts.client(cmd)
			if err != nil {
				return err
			}
			return waitAndReport(cmd.Context(), cmd, c, opts, args[0], nil, timeout, output)
		},
	}
	opts.register(cmd)
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait")
	return cmd
}

// waitAndReport waits for the Installation, prints the result, and returns
// the error that carries its exit code. initial, when not nil, is the
// Installation this command created or found: the wait follows that object
// and no other of its name. Ctrl-C stops the wait, not the install.
func waitAndReport(ctx context.Context, cmd *cobra.Command, c client.Client, opts apiOptions, name string, initial *fleetv1.Installation, timeout time.Duration, output string) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	scope := opts.scope(cmd)
	fmt.Fprintf(stderr, "Waiting for Installation %s. Ctrl-C stops waiting; the install continues.\n", name)
	last, code, err := waitFor(ctx, c, opts.namespace, name, initial, timeout, stderr, scope)
	if err != nil {
		return err
	}
	if output != "table" && last != nil {
		if err := printObject(stdout, output, typed(last, "Installation")); err != nil {
			return err
		}
	}
	switch code {
	case 0:
		if output == "table" {
			fmt.Fprintln(stdout, readyLine(last))
			fmt.Fprintln(stdout, loginResult(last))
		}
		return nil
	case exitError:
		if output == "table" {
			fmt.Fprintf(stdout, "Installation %s failed.\n", name)
		}
		return failedResult(context.WithoutCancel(ctx), stderr, c, opts, last, scope)
	}
	return &exitCodeError{code: code}
}

// failedResult prints the guidance for a failed Installation and returns
// exit 1.
func failedResult(ctx context.Context, w io.Writer, c client.Client, opts apiOptions, installation *fleetv1.Installation, scope string) error {
	h, err := readHistory(ctx, c, opts.namespace)
	if err != nil {
		fmt.Fprintf(w, "Installation %s failed. Its guidance could not be read: %v\n", installation.Name, err)
		return &exitCodeError{code: exitError}
	}
	guidance(w, h, installation, scope)
	return &exitCodeError{code: exitError}
}

func readyLine(installation *fleetv1.Installation) string {
	line := "Ready: installed"
	if resolved := installation.Status.ResolvedImage; resolved != nil {
		line += " " + resolved.Name + ", " + resolved.Digest
	}
	if completed := installation.Status.CompletedAt; completed != nil {
		line += ", at " + longTime(completed)
	}
	return line + "."
}

// loginResult says how to log in to a ready Installation. Every install,
// the first one included, boots an OS that makes a new SSH host key, and the
// address may have belonged to an earlier OS or server, so the hint always
// says how to drop a host key that ssh remembers for the address.
func loginResult(installation *fleetv1.Installation) string {
	if login := installation.Status.Login; login != nil && login.Address != "" {
		return "Log in with: ssh " + login.User + "@" + login.Address + "\n" +
			"The install made a new SSH host key. If ssh says it changed, run: ssh-keygen -R " + login.Address
	}
	if len(installation.Spec.SSHAuthorizedKeys) == 0 {
		return "No login: this Installation set no SSH keys."
	}
	return "No login address reported."
}

// waitFor reads the Installation until it finishes, the time runs out or ctx
// ends. It follows one object: initial, or the first one read, and treats
// another of the same name as its own deletion. It reports each change of
// phase or reason on w, and returns the last Installation read and the exit
// code: 0 ready, 1 failed or missing, 3 timed out or deleted, 130
// interrupted. Neither a timeout nor ctx stops the install.
func waitFor(ctx context.Context, c client.Client, namespace, name string, initial *fleetv1.Installation, timeout time.Duration, w io.Writer, scope string) (*fleetv1.Installation, int, error) {
	deadline := time.Now().Add(timeout)
	follow := fmt.Sprintf("datumctl metal installations wait %s%s", name, scope)
	interrupted := func(last *fleetv1.Installation) (*fleetv1.Installation, int, error) {
		fmt.Fprintf(w, "Interrupted. Installation %s continues; follow it with: %s\n", name, follow)
		return last, exitInterrupted, nil
	}
	last := initial
	seen, readErr := "", error(nil)
	for {
		read, cancel := context.WithDeadline(ctx, deadline)
		installation := &fleetv1.Installation{}
		err := c.Get(read, client.ObjectKey{Namespace: namespace, Name: name}, installation)
		cancel()
		switch {
		case ctx.Err() != nil:
			return interrupted(last)
		case err != nil && !time.Now().Before(deadline):
			// The deadline ends the wait, and any read it cut short.
		case apierrors.IsNotFound(err) && last == nil:
			return nil, 0, fmt.Errorf("Installation %q does not exist in namespace %q", name, namespace)
		case apierrors.IsNotFound(err) || (err == nil && last != nil && last.UID != "" && installation.UID != last.UID):
			fmt.Fprintf(w, "Installation %s was deleted while waiting. Deleting it does not stop its install, so its outcome is unknown.\n", name)
			return last, exitNotProven, nil
		case err != nil:
			if readErr == nil {
				fmt.Fprintf(w, "Reading Installation %s failed, retrying: %v\n", name, err)
			}
			readErr = err
		default:
			readErr = nil
			last = installation
			state := installation.Status.Phase
			if ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready != nil {
				state += "\x00" + ready.Reason + "\x00" + ready.Message
			}
			if state != seen && !finished(installation) {
				seen = state
				fmt.Fprintln(w, progressLine(installation))
			}
			switch installation.Status.Phase {
			case phaseReady:
				return installation, 0, nil
			case phaseFailed:
				return installation, exitError, nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if readErr != nil {
				fmt.Fprintf(w, "Stopped waiting after %s while reads of Installation %s were failing, so its state is unknown. The install, if any, continues. Follow it with: %s\n", timeout, name, follow)
			} else {
				fmt.Fprintf(w, "Stopped waiting after %s. Installation %s is not finished and continues. Follow it with: %s\n", timeout, name, follow)
			}
			return last, exitNotProven, nil
		}
		select {
		case <-ctx.Done():
			return interrupted(last)
		case <-time.After(min(pollInterval, remaining)):
		}
	}
}

// progressLine is the phase and the service's sentence. The phase Installing
// begins once the server job exists, so while the job waits the line says
// Waiting, and from admission until the site's first step it says only that
// the install is under way.
func progressLine(installation *fleetv1.Installation) string {
	if installation.Status.Phase == "" {
		return "Not yet seen by the service."
	}
	line := installation.Status.Phase
	if ready := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready != nil && ready.Message != "" {
		switch reason := ops.WaitingReason(ready.Reason); {
		case reason == ops.WaitingForSite:
			line = "Under way"
		case ops.WaitingMessages[reason] != "":
			line = "Waiting"
		}
		line += ": " + ready.Message
	}
	return line
}
