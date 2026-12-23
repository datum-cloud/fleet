package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

func TestBurnInPlanReplacesPlansAndTakesServersOffSale(t *testing.T) {
	args := []string{"burnin-plan", "--name", "burnin-v2", "--namespace", "default", "--username", "plan-author@example.com", "--select", "example.com/model=example",
		"--image-digest", "sha256:" + strings.Repeat("c", 64), "--duration", "10m", "--cores", "64", "--memory", "512Gi", "--disks", "2", "--min-disk", "400Gi", "--interfaces", "2"}
	supersedes := func(count int) (out []string) {
		for index := range count {
			out = append(out, "--supersedes", fmt.Sprintf("burnin-old-%d", index))
		}
		return out
	}
	for name, test := range map[string]struct {
		flags      []string
		annotation string
		supersedes []string
		refused    string
	}{
		"neither flag":           {},
		"both":                   {flags: []string{"--supersedes", "burnin-v1", "--take-off-sale", "server-a"}, annotation: "server-a", supersedes: []string{"burnin-v1"}},
		"lists and repeats":      {flags: []string{"--take-off-sale", "server-a, server-b", "--take-off-sale", "server-c"}, annotation: "server-a,server-b,server-c"},
		"sixteen plans":          {flags: supersedes(16), supersedes: slices.DeleteFunc(supersedes(16), func(arg string) bool { return arg == "--supersedes" })},
		"seventeen plans":        {flags: supersedes(17), refused: "at most 16"},
		"a plan twice":           {flags: []string{"--supersedes", "burnin-v1", "--supersedes", "burnin-v1"}, refused: "burnin-v1 twice"},
		"the plan itself":        {flags: []string{"--supersedes", "burnin-v2"}, refused: "the plan itself"},
		"plans in one value":     {flags: []string{"--supersedes", "burnin-v1,burnin-v0"}, refused: "not an object name"},
		"an empty server name":   {flags: []string{"--take-off-sale", "server-a,"}, refused: "not an object name"},
		"an empty plan replaced": {flags: []string{"--supersedes", ""}, refused: "not an object name"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := run(slices.Concat(args, test.flags), &out)
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) || out.Len() != 0 {
					t.Fatalf("err = %v, printed %q", err, out.String())
				}
				return
			}
			var plan ops.DeviceCommissioningPlan
			if err != nil || json.Unmarshal(out.Bytes(), &plan) != nil {
				t.Fatalf("err = %v, printed %q", err, out.String())
			}
			if plan.Annotations[ops.AnnotationTakesOffSale] != test.annotation || !slices.Equal(plan.Spec.Supersedes, test.supersedes) {
				t.Fatalf("annotations %v, supersedes %v", plan.Annotations, plan.Spec.Supersedes)
			}
			if len(test.flags) == 0 && (strings.Contains(out.String(), "annotations") || strings.Contains(out.String(), "supersedes")) {
				t.Fatalf("printed a field no flag asked for: %s", out.String())
			}
		})
	}
}
