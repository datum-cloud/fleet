package main

import (
	"errors"
	"flag"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

var imageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// checkBurnIn refuses an HTTPSBootBurnIn that admission or the site would
// refuse for its duration or its image, before anything is created.
func checkBurnIn(burnIn ops.CommissioningBurnIn) error {
	if !ops.HTTPSBurnInDuration(burnIn.Duration.Duration) {
		return fmt.Errorf("an %s runs for whole seconds from %s to %s, not %s", ops.HTTPSBootBurnIn, ops.MinHTTPSBurnIn, ops.MaxHTTPSBurnIn, burnIn.Duration.Duration)
	}
	if !imageDigest.MatchString(burnIn.Image.Digest) {
		return errors.New("the burn-in image digest must be sha256:<64 lowercase hex>")
	}
	return nil
}

// burnInPlan is the burnin-plan subcommand's flags.
type burnInPlan struct {
	name, namespace, imageName, digest, architecture, memory, minDisk *string
	duration                                                          *time.Duration
	cores, disks, interfaces                                          *int64
	selector                                                          labels
	takeOffSale, supersedes                                           *names
}

// names is a repeated flag of object names. With separator set, one value
// may hold several.
type names struct {
	separator string
	list      []string
}

func (n *names) String() string { return strings.Join(n.list, ",") }

func (n *names) Set(value string) error {
	values := []string{value}
	if n.separator != "" {
		values = strings.Split(value, n.separator)
	}
	for _, name := range values {
		name = strings.TrimSpace(name)
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%q is not an object name", name)
		}
		n.list = append(n.list, name)
	}
	return nil
}

// maxSupersedes is the most plans the API lets one plan supersede.
const maxSupersedes = 16

// labels is a repeated KEY=VALUE flag.
type labels map[string]string

func (l labels) String() string { return fmt.Sprint(map[string]string(l)) }

func (l labels) Set(value string) error {
	key, labelValue, ok := strings.Cut(value, "=")
	if !ok || len(validation.IsQualifiedName(key)) != 0 || labelValue == "" || len(validation.IsValidLabelValue(labelValue)) != 0 {
		return errors.New("want KEY=VALUE, a label the plan's Devices carry")
	}
	l[key] = labelValue
	return nil
}

func burnInPlanFlags(flags *flag.FlagSet) burnInPlan {
	draft := burnInPlan{selector: labels{}, takeOffSale: &names{separator: ","}, supersedes: &names{}}
	draft.name = flags.String("name", "", "the plan's name (burnin-plan)")
	draft.namespace = flags.String("namespace", "", "the plan's namespace, which is its Devices' (burnin-plan)")
	flags.Var(draft.selector, "select", "a label the plan's Devices carry, as KEY=VALUE; repeat for more (burnin-plan)")
	draft.imageName = flags.String("image-name", "fleet-burnin", "the burn-in image's name (burnin-plan)")
	draft.digest = flags.String("image-digest", "", "the burn-in image digest the site's boot endpoint serves, when it is not read with --site-image (burnin-plan)")
	draft.duration = flags.Duration("duration", 0, "how long the burn-in runs, from 1m to 30m (burnin-plan)")
	draft.architecture = flags.String("architecture", "amd64", "the CPU architecture the server must report (burnin-plan)")
	draft.cores = flags.Int64("cores", 0, "the CPU cores the server must report (burnin-plan)")
	draft.memory = flags.String("memory", "", "the memory the server must report, such as 256Gi (burnin-plan)")
	draft.disks = flags.Int64("disks", 0, "the fewest disks the server may report (burnin-plan)")
	draft.minDisk = flags.String("min-disk", "", "the smallest disk the server may report, such as 400Gi (burnin-plan)")
	draft.interfaces = flags.Int64("interfaces", 0, "the fewest network interfaces the server may report (burnin-plan)")
	flags.Var(draft.takeOffSale, "take-off-sale", "the qualified servers the plan may take off sale until each is qualified again, comma-separated; repeat for more (burnin-plan)")
	flags.Var(draft.supersedes, "supersedes", "a plan this one replaces; repeat for more, at most 16 (burnin-plan)")
	return draft
}

// plan is the DeviceCommissioningPlan the flags describe. The creator must
// be the caller, which admission checks.
func (d burnInPlan) plan(creator ops.Creator) (*ops.DeviceCommissioningPlan, error) {
	switch {
	case *d.name == "" || *d.namespace == "" || creator.Username == "":
		return nil, errors.New("burnin-plan needs --name, --namespace and --username")
	case len(d.selector) == 0:
		return nil, errors.New("burnin-plan needs --select: a plan with an empty selector matches no Device")
	case *d.cores <= 0 || *d.disks <= 0 || *d.interfaces <= 0 || *d.architecture == "":
		return nil, errors.New("burnin-plan needs --architecture, --cores, --disks and --interfaces: the hardware the server must report")
	}
	if len(d.supersedes.list) > maxSupersedes {
		return nil, fmt.Errorf("--supersedes names at most %d plans", maxSupersedes)
	}
	for index, name := range d.supersedes.list {
		if name == *d.name {
			return nil, errors.New("--supersedes names the plan itself")
		}
		if slices.Contains(d.supersedes.list[:index], name) {
			return nil, fmt.Errorf("--supersedes names %s twice", name)
		}
	}
	for flagName, quantity := range map[string]string{"--memory": *d.memory, "--min-disk": *d.minDisk} {
		if parsed, err := resource.ParseQuantity(quantity); err != nil || parsed.Sign() <= 0 {
			return nil, errors.New(flagName + " must be a quantity such as 256Gi")
		}
	}
	content := ops.CommissioningPlanContent{
		Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: *d.architecture, Cores: *d.cores}, Memory: ops.InspectionValue{Capacity: *d.memory},
			Disks: ops.InspectionDisks{Count: *d.disks, MinCapacity: *d.minDisk}, Interfaces: ops.InspectionCount{Count: *d.interfaces}},
		BurnIn: ops.CommissioningBurnIn{Method: ops.HTTPSBootBurnIn, Image: ops.ImageInput{Name: *d.imageName, Digest: *d.digest}, Duration: metav1.Duration{Duration: *d.duration}},
	}
	if err := checkBurnIn(content.BurnIn); err != nil {
		return nil, err
	}
	if _, _, err := custody.HTTPSBurnInFloors(content.Inspection); err != nil {
		return nil, err
	}
	plan := &ops.DeviceCommissioningPlan{TypeMeta: metav1.TypeMeta{APIVersion: ops.GroupVersion.String(), Kind: "DeviceCommissioningPlan"},
		ObjectMeta: metav1.ObjectMeta{Name: *d.name, Namespace: *d.namespace},
		Spec:       ops.DeviceCommissioningPlanSpec{Creator: creator, DeviceSelector: metav1.LabelSelector{MatchLabels: d.selector}, Supersedes: d.supersedes.list, Content: content}}
	if len(d.takeOffSale.list) > 0 {
		plan.Annotations = map[string]string{ops.AnnotationTakesOffSale: d.takeOffSale.String()}
	}
	return plan, nil
}
