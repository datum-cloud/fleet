package redfishwork

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// A planned drive's serial number that another Storage lists too, at a path
// Fleet never erases, refuses the BMC erase, and so does a volume on that
// Storage. Whether that Storage's controllers can be read changes neither.
func TestAReleaseWipeRefusesADriveAnotherStorageListsToo(t *testing.T) {
	const (
		other       = systemPath + "/Storage/NVMeSSD"
		controllers = other + "/Controllers"
		alias       = other + "/Drives/Disk.0"
	)
	link := func(p string) map[string]string { return map[string]string{"@odata.id": p} }
	for name, tc := range map[string]struct {
		unreadable bool
		volumes    []any
		says       string
	}{
		"controllers read":               {false, nil, "more than once"},
		"controllers unreadable":         {true, nil, "more than once"},
		"controllers read, a volume":     {false, []any{link(other + "/Volumes/1")}, "holds 1 volumes"},
		"controllers unreadable, volume": {true, []any{link(other + "/Volumes/1")}, "holds 1 volumes"},
	} {
		t.Run(name, func(t *testing.T) {
			r, raid := newBMCReleaseTest(t)
			docs := map[string]any{
				other:              map[string]any{"Id": "NVMeSSD", "Controllers": link(controllers), "Drives": []any{link(alias)}, "Volumes": link(other + "/Volumes")},
				controllers:        map[string]any{"Members": []any{link(controllers + "/0")}},
				controllers + "/0": map[string]any{"SupportedRAIDTypes": []string{"RAID1"}},
				other + "/Volumes": map[string]any{"Members": tc.volumes},
				alias:              map[string]any{"SerialNumber": hiddenSerials[0], "Protocol": "NVMe", "MediaType": "SSD", "CapacityBytes": hiddenBytes},
			}
			r.bmc.extra = func(w http.ResponseWriter, req *http.Request) bool {
				path := strings.TrimSuffix(req.URL.Path, "/")
				doc, ok := docs[path]
				if !ok || req.Method != http.MethodGet {
					return raid.serve(w, req)
				}
				if path == controllers && tc.unreadable {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
				_ = json.NewEncoder(w).Encode(doc)
				return true
			}
			result := r.finish(t)
			if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, tc.says) {
				t.Fatalf("result %+v, want a failure that says %q", result, tc.says)
			}
			if posts, _ := raid.sent(); len(posts) != 0 {
				t.Fatalf("posts %v, want none", posts)
			}
			if len(r.authorizations()) != 0 || len(r.eraser.wrote()) != 0 {
				t.Fatal("the installer was authorized after the refusal")
			}
		})
	}
}
