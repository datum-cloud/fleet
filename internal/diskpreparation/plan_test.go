package diskpreparation

import "testing"

func TestPlanBoundsAndIdentity(t *testing.T) {
	for _, mode := range []string{"valid", "duplicate serial", "duplicate logical", "duplicate path", "empty", "three", "wrong role", "missing identity", "bad method", "partition", "capacity"} {
		t.Run(mode, func(t *testing.T) {
			p := &Plan{Targets: []Target{{"boot", "Install", "/dev/disk/by-id/a", "a", "", "Kingston", 4 << 30, Method}, {"spare", "EraseOnly", "/dev/disk/by-id/b", "b", "", "Kingston", 4 << 30, Method}}}
			switch mode {
			case "duplicate serial":
				p.Targets[1].Serial = "a"
			case "duplicate logical":
				p.Targets[1].LogicalTarget = "boot"
			case "duplicate path":
				p.Targets[1].ByID = p.Targets[0].ByID
			case "empty":
				p.Targets = nil
			case "three":
				p.Targets = append(p.Targets, p.Targets[1])
			case "wrong role":
				p.Targets[1].Role = "Install"
			case "missing identity":
				p.Targets[1].Serial = ""
			case "bad method":
				p.Targets[1].Method = "discard"
			case "partition":
				p.Targets[1].ByID += "-part1"
			case "capacity":
				p.Targets[1].CapacityBytes++
			}
			if err := p.Validate("/dev/disk/by-id/a"); (err == nil) != (mode == "valid") {
				t.Fatalf("unexpected %v", err)
			}
		})
	}
}
