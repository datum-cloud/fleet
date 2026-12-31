package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/sshkeys"
)

// installOptions are the flags of install and reinstall.
type installOptions struct {
	apiOptions
	image, name, replaces string
	sshKeyFiles           []string
	noSSHKey, yes, wait   bool
	timeout               time.Duration
	replaceWorkload       bool
}

// newInstallCommand returns "datumctl metal install".
func newInstallCommand() *cobra.Command {
	var opts installOptions
	cmd := &cobra.Command{
		Use:   "install MACHINE",
		Short: "Request the first OS install on a Machine that has none",
		Long: "Request the first OS install on a Machine. The install writes the Machine's\n" +
			"install disk. The command shows the plan and asks for the Machine's name\n" +
			"first; without a terminal, pass --yes. It creates an Installation request\n" +
			"and returns; --wait waits for the result. Running the same command again\n" +
			"finds the same request.\n\n" +
			"A server may already run a workload that Fleet did not install. The plan\n" +
			"says so, and the install erases it. With --yes, also pass\n" +
			"--replace-workload to say that is intended. The same holds while Fleet\n" +
			"cannot tell whether the server runs one, and while the Machine has an OS\n" +
			"installed, or may have one, but names no current installation.\n\n" +
			"For an image that takes SSH keys, pass --ssh-key with your public key to\n" +
			"log in as the image's login user, or --no-ssh-key to install an OS nobody\n" +
			"can log in to.",
		Example: "  datumctl metal install worker-01 --image debian-12 --ssh-key ~/.ssh/id_ed25519.pub",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInstall(cmd, &opts, args[0], false)
		},
	}
	opts.register(cmd, false)
	return cmd
}

// newReinstallCommand returns "datumctl metal reinstall".
func newReinstallCommand() *cobra.Command {
	var opts installOptions
	cmd := &cobra.Command{
		Use:   "reinstall MACHINE",
		Short: "Request an install that replaces the Machine's current OS",
		Long: "Request an install that replaces the Machine's current installation and\n" +
			"erases its install disk. It replaces the installation the Machine runs\n" +
			"when it starts, shows it, and asks for the Machine's name unless --yes is\n" +
			"given. With --yes, also pass --replaces with the installation you mean to\n" +
			"replace, or a fixed --name, so a rerun never reinstalls a second time.",
		Example: "  datumctl metal reinstall worker-01 --image debian-13 --no-ssh-key\n" +
			"  datumctl metal reinstall worker-01 --image debian-13 --no-ssh-key --replaces worker-01-7c2e91d4 --yes",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInstall(cmd, &opts, args[0], true)
		},
	}
	opts.register(cmd, true)
	return cmd
}

func (o *installOptions) register(cmd *cobra.Command, reinstall bool) {
	markCheckOnly(cmd)
	o.apiOptions.register(cmd)
	flags := cmd.Flags()
	flags.StringVar(&o.image, "image", "", "the image to install (required)")
	flags.StringArrayVar(&o.sshKeyFiles, "ssh-key", nil, "an OpenSSH public key file for the image's login user; repeatable")
	flags.BoolVar(&o.noSSHKey, "no-ssh-key", false, "install with no SSH keys: nobody will be able to log in")
	flags.StringVar(&o.name, "name", "", "the Installation's name (default: derived from the request)")
	flags.BoolVar(&o.yes, "yes", false, "skip the confirmation prompt; required without a terminal")
	flags.BoolVar(&o.wait, "wait", false, "wait for the Installation to finish")
	flags.DurationVar(&o.timeout, "timeout", 30*time.Minute, "how long --wait waits")
	if reinstall {
		flags.StringVar(&o.replaces, "replaces", "", "the Machine's current installation, which this one replaces; refuses if it runs another. --yes needs this or --name")
	} else {
		flags.BoolVar(&o.replaceWorkload, "replace-workload", false, "say that the install may erase the workload the server already runs, which Fleet did not install, or an OS the Machine names no installation of; --yes needs this on such a server, or while Fleet cannot tell")
	}
}

// request is what install or reinstall asks for.
type request struct {
	reinstall bool
	machine   *fleetv1.Machine
	imageName string
	// image is read once the name lookup found nothing.
	image       *fleetv1.MachineImage
	predecessor string
	name        string
	keys        []string
	// replaceWorkload: the install may erase a workload Fleet did not
	// install, and the Installation says so.
	replaceWorkload bool
	// replaceOS: the install may erase an OS the Machine names no
	// installation of. The Installation has no way to say so.
	replaceOS bool
}

func (r *request) installation() *fleetv1.Installation {
	installation := &fleetv1.Installation{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.machine.Namespace, Name: r.name},
		Spec: fleetv1.InstallationSpec{
			MachineRef:          fleetv1.MachineReference{Name: r.machine.Name},
			ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"},
			ImageRef:            fleetv1.LocalReference{Name: r.imageName},
			SSHAuthorizedKeys:   r.keys,
		},
	}
	if len(r.keys) > 0 {
		// The API takes keys only with this fixed name, which keeps a
		// manager that does not read the keys from running the request.
		installation.Spec.BootstrapConfigRef = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}
	}
	if r.predecessor != noPredecessor {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: r.predecessor}
	} else if r.replaceWorkload {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: fleetv1.PredecessorExistingWorkload}
	}
	return installation
}

// same reports whether an existing Installation is this request.
func (r *request) same(existing *fleetv1.Installation) bool {
	want := r.installation()
	return existing.Spec.MachineRef == want.Spec.MachineRef &&
		existing.Spec.ExpectedPredecessor == want.Spec.ExpectedPredecessor &&
		existing.Spec.ImageRef == want.Spec.ImageRef &&
		sameReference(existing.Spec.BootstrapConfigRef, want.Spec.BootstrapConfigRef) &&
		slices.Equal(existing.Spec.SSHAuthorizedKeys, want.Spec.SSHAuthorizedKeys) &&
		belongs(existing, r.machine)
}

func sameReference(a, b *fleetv1.LocalReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameKeys reports whether two lists hold the same SSH keys, whatever their
// order and comments.
func sameKeys(a, b []string) bool {
	bare := func(keys []string) []string {
		var out []string
		for _, key := range keys {
			if fields := strings.Fields(key); len(fields) > 1 {
				key = fields[0] + " " + fields[1]
			}
			out = append(out, key)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(bare(a), bare(b))
}

// derivedName is the Machine's name and a code made from the Machine's
// identity, the installation it replaces and the image. The same request
// gets the same name; a Machine created again under the name gets others.
// The Machine's name is shortened to keep the whole within 63 characters
// with room for a retry suffix.
func derivedName(machine *fleetv1.Machine, predecessor, image string) string {
	sum := sha256.Sum256([]byte(string(machine.UID) + "\x00" + predecessor + "\x00" + image))
	code := hex.EncodeToString(sum[:])[:8]
	base := machine.Name
	if limit := 63 - len("-") - len(code) - len("-99"); len(base) > limit {
		base = strings.TrimRight(base[:limit], "-.")
	}
	return base + "-" + code
}

func runInstall(cmd *cobra.Command, opts *installOptions, machineName string, reinstall bool) error {
	output, err := checkOutput(cmd)
	if err != nil {
		return err
	}
	if opts.image == "" {
		return usagef("--image is required; list the images with: datumctl metal images list")
	}
	if len(opts.sshKeyFiles) > 0 && opts.noSSHKey {
		return usagef("--ssh-key and --no-ssh-key cannot both be given")
	}
	if cmd.Flags().Changed("timeout") && !opts.wait {
		return usagef("--timeout needs --wait")
	}
	if opts.timeout <= 0 {
		return usagef("--timeout must be positive")
	}
	if opts.name != "" {
		if problems := validation.IsDNS1123Subdomain(opts.name); len(problems) > 0 {
			return usagef("--name %q is not a valid name: %s", opts.name, strings.Join(problems, "; "))
		}
	}
	if !opts.yes && !(isTerminal(cmd.InOrStdin()) && isTerminal(cmd.ErrOrStderr())) {
		return usagef("no terminal to confirm on: pass --yes to skip the confirmation")
	}
	keys, err := readKeys(opts.sshKeyFiles)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	scope := opts.scope(cmd)
	c, err := opts.client(cmd)
	if err != nil {
		return err
	}
	machine := &fleetv1.Machine{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: opts.namespace, Name: machineName}, machine); apierrors.IsNotFound(err) {
		return fmt.Errorf("Machine %q does not exist in namespace %q", machineName, opts.namespace)
	} else if err != nil {
		return fmt.Errorf("reading Machine %q: %w", machineName, err)
	}
	h, err := readHistory(ctx, c, opts.namespace)
	if err != nil {
		return err
	}
	mine := h.of(machine)
	current, stale := h.current(machine)
	withKeys := len(keys) > 0

	r := &request{reinstall: reinstall, machine: machine, imageName: opts.image, predecessor: noPredecessor, keys: keys}
	if reinstall {
		named := h.named(opts.name)
		switch {
		case opts.replaces != "":
			r.predecessor = opts.replaces
		case opts.name != "" && named != nil && belongs(named, machine) && predecessorOf(named) != noPredecessor:
			// A rerun with --name: the request of that name already says
			// what it replaces, and may since have become current itself.
			r.predecessor = predecessorOf(named)
		case current != "" && opts.yes && opts.name == "":
			// The command keeps no memory of earlier runs: after a reinstall
			// finished, a rerun would take its result as the one to replace.
			const needs = "reinstall --yes needs --replaces or --name, so that a rerun cannot erase the disk again."
			if earlier, previous := earlierReinstall(h, machine, current, stale, opts.image, keys); previous != nil && earlier.same(previous) && previous.Status.Phase == phaseReady {
				return usagef("%s Machine %s runs %s, which is already the result of this request. Nothing was sent. Adding --replaces %s would erase the disk again", needs, machine.Name, current, shellQuote(current))
			}
			return usagef("%s Machine %s runs %s, which may be the result of an earlier run. Nothing was sent. Only if you mean to erase %s, add: --replaces %s", needs, machine.Name, current, current, shellQuote(current))
		case current != "":
			r.predecessor = current
		default:
			return fmt.Errorf("Machine %s has no current installation to replace. %sTo install it, run:\n  %s", machine.Name, workloadWarning(h, machine), suggestion(h, machine, "", opts.image, withKeys, scope))
		}
	}
	r.name = opts.name
	if r.name == "" {
		r.name = derivedName(machine, r.predecessor, opts.image)
	}
	workload := h.workload(machine)
	if !reinstall {
		// At a terminal the plan names the workload and the prompt asks, as
		// for a reinstall. --yes alone does not say the workload may go.
		replace := opts.replaceWorkload || workload != noWorkload && !opts.yes
		r.replaceOS = replace && workload.fleetInstalled()
		r.setWorkload(h, opts, replace && !r.replaceOS)
	}

	// A rerun of a reinstall without --replaces sees the new installation as
	// current. When that one is this very request, report it rather than
	// plan to replace it. A first install and a stale current installation
	// never count. One that finished with other SSH keys is replaced like any
	// other, and the plan says so. --yes never gets here without --replaces or
	// --name.
	otherKeys := false
	if reinstall && opts.replaces == "" && opts.name == "" {
		if earlier, previous := earlierReinstall(h, machine, current, stale, opts.image, keys); previous != nil && previous.Status.Phase == phaseReady && !sameKeys(previous.Spec.SSHAuthorizedKeys, keys) {
			otherKeys = true
		} else if previous != nil {
			if earlier.same(previous) && previous.Status.Phase == phaseReady {
				fmt.Fprintf(stderr, "Nothing was reinstalled. %s already runs %s, which this same request created, completed %s.\n", machine.Name, previous.Name, longTime(previous.Status.CompletedAt))
				fmt.Fprintf(stderr, "To reinstall it again, run:\n  %s\n", suggestion(h, machine, previous.Name, opts.image, withKeys, scope))
			}
			return reportExisting(ctx, cmd, c, opts, earlier, previous, output)
		}
	}

	// Find before creating.
	if existing := h.named(r.name); existing != nil {
		return reportExisting(ctx, cmd, c, opts, r, existing, output)
	}

	// Check before writing. The service checks again, and its answer wins.
	if machine.DeletionTimestamp != nil {
		return fmt.Errorf("Machine %q is being deleted. Nothing was sent", machineName)
	}
	image, err := getImage(cmd, c, opts.namespace, opts.image)
	if err != nil {
		return err
	}
	r.image = image
	takesKeys := takesSSHKeys(image)
	if withKeys && !takesKeys {
		return fmt.Errorf("image %q takes no SSH keys; install it without --ssh-key. Nothing was sent", image.Name)
	}
	if !withKeys && !opts.noSSHKey && takesKeys {
		return usagef("choose how to log in: --ssh-key FILE, or --no-ssh-key to install an OS nobody can log in to")
	}
	switch availability(image) {
	case imageWithdrawn:
		return fmt.Errorf("image %q is withdrawn and cannot be installed. Nothing was sent", image.Name)
	case imageUnknown:
		return fmt.Errorf("image %q is not ready to install: the provider has not finished publishing it. Nothing was sent", image.Name)
	}
	if reinstall {
		if current == "" {
			return fmt.Errorf("Machine %s has no current installation to replace. %sTo install it, run:\n  %s", machine.Name, workloadWarning(h, machine), suggestion(h, machine, "", image.Name, withKeys, scope))
		}
		if current != r.predecessor {
			return fmt.Errorf("Machine %s runs %s, not %s. Nothing was sent. Check its history with: datumctl metal installations list --machine %s%s", machine.Name, current, r.predecessor, machine.Name, scope)
		}
	} else {
		ready := slices.IndexFunc(mine, func(i *fleetv1.Installation) bool { return i.Status.Phase == phaseReady })
		if current != "" || ready >= 0 {
			replace := current
			if replace == "" {
				replace = mine[ready].Name
			}
			return fmt.Errorf("Machine %s already has an OS installed by %s. To replace it, run:\n  %s", machine.Name, replace, suggestion(h, machine, replace, image.Name, withKeys, scope))
		}
	}
	for _, other := range mine {
		if !finished(other) {
			return fmt.Errorf("Installation %s on Machine %s has not finished, so its outcome is not known yet. Nothing was sent. Wait for it with:\n  datumctl metal installations wait %s%s", other.Name, machine.Name, other.Name, scope)
		}
	}
	if !reinstall && workload != noWorkload && !r.replaceWorkload && !r.replaceOS {
		if r.replaceOS = workload.fleetInstalled(); !r.replaceOS {
			r.setWorkload(h, opts, true)
		}
		return fmt.Errorf("%sNothing was sent. To install anyway, run:\n  %s", workloadWarning(h, machine), rerunCommand(r, scope))
	}

	want := r.installation()
	if len(keys) > 0 {
		err := dryRun(ctx, stderr, c, want)
		if errors.Is(err, errAlreadyExists) {
			// Someone created the name since the lookup: look again.
			existing, getErr := getInstallation(ctx, c, opts.namespace, r.name)
			if getErr != nil {
				return getErr
			}
			return reportExisting(ctx, cmd, c, opts, r, existing, output)
		}
		if err != nil {
			return err
		}
	}

	if otherKeys {
		fmt.Fprintf(stderr, "%s already runs %s, which this command created with other SSH keys. To change them, this reinstalls it.\n", machine.Name, current)
	}
	printPlan(stderr, cmd, opts, r, mine, h, current, stale, takesKeys)
	if !opts.yes {
		fmt.Fprint(stderr, "Type the Machine name to continue: ")
		answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if strings.TrimSpace(answer) != machine.Name {
			fmt.Fprintln(stderr, "That is not the Machine's name. Nothing was sent.")
			return &exitCodeError{code: exitDeclined}
		}
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, "Interrupted. Nothing was sent.")
		return &exitCodeError{code: exitInterrupted}
	}
	if !opts.yes {
		// The Machine is read again after the prompt, which has no time limit.
		err := unchangedSincePlan(ctx, c, machine, current, stale, workload)
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "Interrupted. Nothing was sent.")
			return &exitCodeError{code: exitInterrupted}
		}
		if err != nil {
			return err
		}
	}
	created := want.DeepCopyObject().(*fleetv1.Installation)
	err = c.Create(ctx, created, client.FieldValidation(metav1.FieldValidationStrict))
	switch {
	case apierrors.IsAlreadyExists(err):
		// Someone created the name since the lookup: look again.
		existing, getErr := getInstallation(context.WithoutCancel(ctx), c, opts.namespace, r.name)
		if getErr != nil {
			return lostAnswer(stderr, r, scope, getErr)
		}
		return reportExisting(ctx, cmd, c, opts, r, existing, output)
	case err != nil && !definite(err):
		return lostAnswer(stderr, r, scope, err)
	case err != nil && len(keys) > 0 && unknownField(err):
		return errors.New("this Bare Metal API does not accept SSH keys yet. Nothing was created")
	case err != nil:
		return fmt.Errorf("the API refused Installation %s: %w", r.name, err)
	}
	if !slices.Equal(created.Spec.SSHAuthorizedKeys, keys) {
		if output != "table" {
			_ = printObject(stdout, output, typed(created, "Installation"))
		}
		fmt.Fprintf(stderr, "Installation %s was created WITHOUT the SSH keys you gave: the API dropped them. The service refuses an install with no keys under the SSH key name, before it writes the disk, so expect it to fail. Check it with: datumctl metal installations get %s%s\n", created.Name, created.Name, scope)
		return &exitCodeError{code: exitNotProven}
	}
	if opts.wait {
		return waitAndReport(ctx, cmd, c, opts.apiOptions, created.Name, created, opts.timeout, output)
	}
	if output != "table" {
		return printObject(stdout, output, typed(created, "Installation"))
	}
	fmt.Fprintf(stdout, "Installation %s created. The service installs it next.\n", created.Name)
	fmt.Fprintf(stderr, "Follow it with: datumctl metal installations wait %s%s\n", created.Name, scope)
	return nil
}

// unchangedSincePlan reads the Machine again and refuses when it is no longer
// what the plan showed: another Machine of the name, one being deleted, or one
// whose current installation or workload changed.
func unchangedSincePlan(ctx context.Context, c client.Client, shown *fleetv1.Machine, current string, stale bool, workload workloadState) error {
	machine := &fleetv1.Machine{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(shown), machine); apierrors.IsNotFound(err) {
		return fmt.Errorf("Machine %s does not exist any more. Nothing was sent", shown.Name)
	} else if err != nil {
		return fmt.Errorf("reading Machine %s again: %w. Nothing was sent", shown.Name, err)
	}
	switch {
	case machine.UID != shown.UID:
		return fmt.Errorf("Machine %s is now another Machine of the same name. Nothing was sent. Run the command again to see its plan", shown.Name)
	case machine.DeletionTimestamp != nil:
		return fmt.Errorf("Machine %s is being deleted. Nothing was sent", shown.Name)
	}
	h, err := readHistory(ctx, c, shown.Namespace)
	if err != nil {
		return fmt.Errorf("%w. Nothing was sent", err)
	}
	if now, nowStale := h.current(machine); now != current || nowStale != stale {
		return fmt.Errorf("Machine %s's current installation changed after the plan was shown. Nothing was sent. Run the command again to see the new plan", shown.Name)
	}
	if h.workload(machine) != workload {
		return fmt.Errorf("Machine %s's record of the workload or OS an install would erase changed after the plan was shown. Nothing was sent. Run the command again to see the new plan", shown.Name)
	}
	return nil
}

// setWorkload records whether a first install says that it may erase a workload
// Fleet did not install, and derives its name again. Without the flag, a rerun
// takes that from the request it made before, because the Machine stops
// showing the workload once the install has run. With or without it, a rerun
// finds the same request as an earlier version sent it, with None, unless the
// service refused that one for the workload.
func (r *request) setWorkload(h *history, opts *installOptions, replace bool) {
	overName := derivedName(r.machine, overWorkload, r.imageName)
	r.replaceWorkload = false
	switch earlier := h.named(r.name); {
	case opts.name == "" && h.exists(overName):
		replace = replace || belongs(h.named(overName), r.machine)
	case earlier == nil:
	case opts.name != "" && (!opts.replaceWorkload || r.replaceOS) && belongs(earlier, r.machine):
		replace = replacesWorkload(earlier)
	case r.same(earlier) && !refusedForWorkload(earlier):
		replace = false
	}
	r.replaceWorkload = replace
	if replace && opts.name == "" {
		r.name = overName
	}
}

// earlierReinstall returns the Machine's current Installation, when it is a
// reinstall with this image under the name this command derives, and the
// request that would have created it. It returns nil for any other, and for a
// stale one.
func earlierReinstall(h *history, machine *fleetv1.Machine, current string, stale bool, image string, keys []string) (*request, *fleetv1.Installation) {
	previous := h.named(current)
	if stale || previous == nil || predecessorOf(previous) == noPredecessor ||
		previous.Spec.ImageRef.Name != image || previous.Name != derivedName(machine, predecessorOf(previous), image) {
		return nil, nil
	}
	return &request{reinstall: true, machine: machine, imageName: image, predecessor: predecessorOf(previous), name: previous.Name, keys: keys}, previous
}

// reportExisting reports an Installation found under the request's name:
// the same request is reported or waited for, another is a conflict.
func reportExisting(ctx context.Context, cmd *cobra.Command, c client.Client, opts *installOptions, r *request, existing *fleetv1.Installation, output string) error {
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	if !r.same(existing) {
		return fmt.Errorf("Installation %s already exists with another request: %s. Nothing was changed. Pass another --name to make a new one", existing.Name, describeRequest(existing))
	}
	if !finished(existing) && opts.wait {
		fmt.Fprintf(stderr, "Installation %s already exists.\n", existing.Name)
		return waitAndReport(ctx, cmd, c, opts.apiOptions, existing.Name, existing, opts.timeout, output)
	}
	if output != "table" {
		if err := printObject(stdout, output, typed(existing, "Installation")); err != nil {
			return err
		}
	}
	switch existing.Status.Phase {
	case phaseReady:
		if output == "table" {
			fmt.Fprintf(stdout, "Installation %s already exists and is ready.\n", existing.Name)
			fmt.Fprintln(stdout, readyLine(existing))
		}
		now := r.machine.Status.CurrentInstallationRef
		switch {
		case now != nil && now.Name != existing.Name:
			fmt.Fprintf(stderr, "Machine %s now runs %s, not %s.\n", r.machine.Name, now.Name, existing.Name)
		case now != nil && output == "table":
			// The login is shown only while the Machine names this
			// request's OS as its current one.
			fmt.Fprintln(stdout, loginResult(existing))
		}
		return nil
	case phaseFailed:
		if output == "table" {
			fmt.Fprintf(stdout, "Installation %s already exists and failed.\n", existing.Name)
		}
		return failedResult(ctx, stderr, c, opts.apiOptions, existing, opts.scope(cmd))
	}
	if output == "table" {
		state := existing.Status.Phase
		if state == "" {
			state = "not yet seen by the service"
		}
		fmt.Fprintf(stdout, "Installation %s already exists: %s.\n", existing.Name, state)
	}
	fmt.Fprintf(stderr, "Follow it with: datumctl metal installations wait %s%s\n", existing.Name, opts.scope(cmd))
	return nil
}

func describeRequest(installation *fleetv1.Installation) string {
	replaces := predecessorOf(installation)
	if replacesWorkload(installation) {
		replaces = "any workload Fleet did not install"
	}
	text := fmt.Sprintf("Machine %s, image %s, replaces %s", installation.Spec.MachineRef.Name, installation.Spec.ImageRef.Name, replaces)
	if n := len(installation.Spec.SSHAuthorizedKeys); n > 0 {
		text += ", " + keyCount(n)
	}
	if installation.Spec.NamesBootstrapSecret() {
		text += ", bootstrap data"
	}
	return text
}

// errAlreadyExists: an Installation of the request's name was created since
// the lookup.
var errAlreadyExists = errors.New("the Installation exists")

// dryRun asks the API to check the request with its keys, storing nothing,
// and then checks that nothing was stored.
func dryRun(ctx context.Context, w io.Writer, c client.Client, want *fleetv1.Installation) error {
	checked := want.DeepCopyObject().(*fleetv1.Installation)
	err := c.Create(ctx, checked, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
	var refusal error
	switch {
	case apierrors.IsAlreadyExists(err):
		return errAlreadyExists
	case err != nil && unknownField(err):
		refusal = errors.New("this Bare Metal API does not accept SSH keys yet. Nothing was created")
	case err != nil && definite(err):
		refusal = fmt.Errorf("the API refused a check of Installation %s: %w. Nothing was created", want.Name, err)
	case err != nil:
		refusal = fmt.Errorf("the check of Installation %s did not complete: %w. Nothing was created", want.Name, err)
	case !slices.Equal(checked.Spec.SSHAuthorizedKeys, want.Spec.SSHAuthorizedKeys):
		refusal = errors.New("this Bare Metal API does not accept SSH keys yet: it drops them. Nothing was created")
	}
	// A dry run that was not honored would have created the request.
	stored := &fleetv1.Installation{}
	switch getErr := c.Get(ctx, client.ObjectKeyFromObject(want), stored); {
	case apierrors.IsNotFound(getErr):
	case getErr != nil:
		fmt.Fprintf(w, "Could not confirm that the check of Installation %s stored nothing: %v\n", want.Name, getErr)
		return &exitCodeError{code: exitNotProven}
	default:
		fmt.Fprintf(w, "Installation %s exists after a check that should have stored nothing. It was not confirmed. Inspect it with: datumctl metal installations get %s\n", want.Name, want.Name)
		return &exitCodeError{code: exitNotProven}
	}
	return refusal
}

// definite reports whether an error is a clear refusal: the request was not
// stored. A timeout, a broken connection or a server error may follow a
// stored request.
func definite(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= 400 && code < 500 && code != 408
}

func unknownField(err error) bool {
	return apierrors.IsBadRequest(err) && strings.Contains(err.Error(), "unknown field")
}

// lostAnswer reports a create whose answer was lost: the request may exist.
func lostAnswer(w io.Writer, r *request, scope string, err error) error {
	fmt.Fprintf(w, "The answer to creating Installation %s was lost (%v). The request may exist.\n", r.name, err)
	fmt.Fprintf(w, "Check it with: datumctl metal installations get %s%s\n", r.name, scope)
	fmt.Fprintf(w, "Or run again, which finds it: %s\n", rerunCommand(r, scope))
	return &exitCodeError{code: exitNotProven}
}

// rerunCommand is the command that makes the same request, pinned.
func rerunCommand(r *request, scope string) string {
	verb := "install"
	if r.reinstall {
		verb = "reinstall"
	}
	parts := []string{"datumctl metal", verb, shellQuote(r.machine.Name), "--image", shellQuote(r.imageName)}
	if len(r.keys) > 0 {
		parts = append(parts, "--ssh-key KEY-FILE")
	} else {
		parts = append(parts, "--no-ssh-key")
	}
	if r.reinstall {
		parts = append(parts, "--replaces", shellQuote(r.predecessor))
	}
	if r.replaceWorkload || r.replaceOS {
		parts = append(parts, "--replace-workload")
	}
	parts = append(parts, "--name", shellQuote(r.name))
	return strings.Join(parts, " ") + scope
}

func printPlan(w io.Writer, cmd *cobra.Command, opts *installOptions, r *request, mine []*fleetv1.Installation, h *history, current string, stale, takesKeys bool) {
	machine := r.machine
	if r.reinstall {
		fmt.Fprintf(w, "Reinstall Machine %s\n", machine.Name)
	} else {
		fmt.Fprintf(w, "Install an OS on Machine %s\n", machine.Name)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if project := projectOf(cmd); project != "" && opts.kubeconfig == "" {
		fmt.Fprintf(tw, "  Project:\t%s\n", project)
	}
	if opts.kubeconfig != "" {
		line := opts.kubeconfig
		if opts.context != "" {
			line += ", context " + opts.context
		}
		fmt.Fprintf(tw, "  Kubeconfig:\t%s\n", line)
	}
	fmt.Fprintf(tw, "  Namespace:\t%s\n", machine.Namespace)
	facts := []string{machine.Name, orDash(machine.Status.Phase)}
	if allocated := machine.Status.AllocatedHardware; allocated != nil {
		facts = append(facts, orDash(allocated.Hardware.CPU.Architecture))
		if firmware := allocated.Hardware.Firmware; firmware != nil {
			facts = append(facts, orDash(firmware.BootMode))
		}
	}
	erases := "The install writes the Machine's install disk. Anything on it is lost."
	if r.reinstall {
		erases = "The reinstall erases the Machine's install disk, including the current OS and its data."
	} else {
		switch h.workload(machine) {
		case runsWorkload:
			facts = append(facts, "runs a workload Fleet did not install")
			erases = "The install erases the Machine's install disk, including the workload the server already runs and its data."
		case ranWorkload:
			facts = append(facts, "ran a workload Fleet did not install")
			erases = "The install erases the Machine's install disk, including what is left of the workload the server already ran."
		case unnamedOS:
			facts = append(facts, "OS installed, by an installation Fleet can't name")
			erases = "The install replaces what is on the Machine's boot disk, including the installed OS and its data."
		case unknownOS:
			facts = append(facts, "OS unknown")
			erases = "The install replaces what is on the Machine's boot disk, including any OS and its data."
		case unknownWorkload:
			facts = append(facts, "may run a workload Fleet did not install")
			erases = "The install erases the Machine's install disk, including any workload the server runs and its data."
		default:
			facts = append(facts, "no installation recorded")
		}
	}
	fmt.Fprintf(tw, "  Machine:\t%s\n", strings.Join(facts, ", "))
	if r.reinstall {
		line := r.predecessor
		if previous := h.named(r.predecessor); previous != nil {
			line += ", " + previous.Spec.ImageRef.Name
			if previous.Status.CompletedAt != nil {
				line += ", installed " + longTime(previous.Status.CompletedAt)
			}
		} else {
			line += " (its record is gone)"
		}
		fmt.Fprintf(tw, "  Current:\t%s\n", line)
	}
	fmt.Fprintf(tw, "  Image:\t%s (%s)\n", r.image.Name, imageSummary(r.image))
	installationLine := r.name
	if r.reinstall {
		installationLine += ", replaces " + r.predecessor
	}
	fmt.Fprintf(tw, "  Installation:\t%s\n", installationLine)
	switch {
	case len(r.keys) > 0:
		fmt.Fprintf(tw, "  Login:\t%s, for user %s\n", keyCount(len(r.keys)), r.image.Status.Resolved.LoginUser)
	case takesKeys:
		fmt.Fprintf(tw, "  Login:\tnone. Nobody will be able to log in to this OS.\n")
	default:
		fmt.Fprintf(tw, "  Login:\tthis image takes no SSH keys; this CLI cannot set up a login for it.\n")
	}
	_ = tw.Flush()
	if r.reinstall && stale {
		fmt.Fprintf(w, "A later install failed and may have written the disk, so the Machine may not be running %s any more.\n", current)
	}
	if !r.reinstall {
		for _, other := range mine {
			if mayHaveWritten(other) {
				fmt.Fprintf(w, "The disk may hold an OS from the failed Installation %s.\n", other.Name)
				break
			}
		}
	}
	fmt.Fprintln(w, erases)
}

// maxKeyFile is the most a --ssh-key file may hold. Five public keys fit
// many times over.
const maxKeyFile = 64 << 10

// readKeys reads OpenSSH public key files: one key a line, blank lines and
// comments skipped. It checks them with the service's own rules and never
// prints a file's contents.
func readKeys(files []string) ([]string, error) {
	var keys []string
	for _, file := range files {
		before := len(keys)
		data, err := readKeyFile(file)
		if err != nil {
			return nil, err
		}
		if holdsPrivateKey(data) {
			return nil, usagef("--ssh-key %s holds a private key: give the public key file, such as %s.pub", file, file)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				keys = append(keys, line)
			}
		}
		if len(keys) == before {
			return nil, usagef("--ssh-key %s holds no key", file)
		}
	}
	if _, err := sshkeys.UserData(keys); err != nil {
		message := strings.ReplaceAll(err.Error(), "spec.sshAuthorizedKeys", "the --ssh-key files")
		message = strings.ReplaceAll(message, "Nothing was installed.", "Nothing was sent.")
		return nil, usagef("%s", message)
	}
	return keys, nil
}

// readKeyFile reads at most maxKeyFile bytes, and refuses a larger file.
func readKeyFile(file string) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, &usageError{err: fmt.Errorf("--ssh-key: %w", err)}
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, &usageError{err: fmt.Errorf("--ssh-key: %w", err)}
	}
	if len(data) > maxKeyFile {
		return nil, usagef("--ssh-key %s is larger than %d KiB: give a public key file", file, maxKeyFile>>10)
	}
	return data, nil
}

// holdsPrivateKey reports whether a file has a PEM private key block, such
// as "-----BEGIN OPENSSH PRIVATE KEY-----", so the error can name the file
// and its public key. Any other entry that says "PRIVATE KEY" is refused by
// the service's own key check, as the CRD does.
func holdsPrivateKey(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "-----BEGIN ") && strings.HasSuffix(line, "PRIVATE KEY-----") {
			return true
		}
	}
	return false
}

// keyCount is "1 SSH key" or "2 SSH keys".
func keyCount(n int) string {
	if n == 1 {
		return "1 SSH key"
	}
	return fmt.Sprintf("%d SSH keys", n)
}
