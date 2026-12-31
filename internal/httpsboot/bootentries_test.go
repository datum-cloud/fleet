package httpsboot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func bootEntriesOf(n int, first int) []BootEntry {
	var out []BootEntry
	for i := range n {
		out = append(out, BootEntry{Number: fmt.Sprintf("%04X", first+i), Label: "Fleet Debian 12"})
	}
	return out
}

func eraseWithEntries(entries *BootEntries) ErasePost {
	post := erasePost(EraseDone, 1<<42, 1<<42)
	post.BootEntries = entries
	return post
}

func cleaned() *BootEntries {
	return &BootEntries{Outcome: BootEntriesClean, Deleted: bootEntriesOf(2, 4), BootNext: BootNextCleared}
}

// runningErase is an erase window whose authorized erase is running.
func runningErase(t *testing.T) eraseWindow {
	t.Helper()
	w := openErase(t)
	if ready, grant, running := w.post(erasePost(EraseReady)), w.grant(nil), w.post(erasePost(EraseRunning, 1<<42, 1<<42)); ready != http.StatusAccepted || grant != http.StatusNoContent || running != http.StatusNoContent {
		t.Fatalf("ready %d, grant %d, running %d", ready, grant, running)
	}
	return w
}

// read is the window's status as the endpoint answers a read that sends
// these WindowFieldsHeader lines.
func (w eraseWindow) read(fields ...string) string {
	w.t.Helper()
	request := httptest.NewRequest(http.MethodGet, EvidenceWindowPath(WindowKey(eraseOp)), nil)
	request.RemoteAddr = workerSource.String() + ":40000"
	request.Header.Set("Authorization", "Bearer "+token)
	for _, field := range fields {
		request.Header.Add(WindowFieldsHeader, field)
	}
	recorder := httptest.NewRecorder()
	w.evidence.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		w.t.Fatalf("read: %d %s", recorder.Code, recorder.Body)
	}
	return recorder.Body.String()
}

func TestBootEntriesAreToldOnlyToAReadThatAsks(t *testing.T) {
	w := runningErase(t)
	if code := w.post(eraseWithEntries(cleaned())); code != http.StatusNoContent {
		t.Fatalf("erased: %d", code)
	}
	// A site from before the field sends no line, or only the first one, and
	// decodes strictly: any field it does not know fails its read.
	for name, fields := range map[string][]string{"a site from before the header": nil, "a site from before the boot entries": {WindowFieldConfigTaken}} {
		if body := w.read(fields...); strings.Contains(body, "bootEntries") || strings.Contains(body, "configTaken") != (len(fields) == 1) {
			t.Errorf("%s reads %s", name, body)
		}
	}
	status, err := DecodeWindowStatus(strings.NewReader(w.read(WindowFieldConfigTaken, WindowFieldBootEntries)))
	if err != nil || status.ConfigTaken == nil || status.BootEntries == nil || !status.BootEntries.Equal(*cleaned()) {
		t.Fatalf("a site that asks reads %+v, %v", status, err)
	}
	// The answer to an open never carries it: a repeated open is answered with
	// the window, and an older site decodes that strictly too.
	request := w.eraseRequest()
	if again := w.open(request); again.code != http.StatusOK || strings.Contains(again.body, "bootEntries") {
		t.Fatalf("the repeated open is answered %d %s", again.code, again.body)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An endpoint from before the boot entries answers whether the config was
// taken only when the first line of the header is exactly that field.
func TestAReadStillAsksAnOlderEndpointWhetherTheConfigWasTaken(t *testing.T) {
	ca := newAuthority(t)
	client := evidenceClient(t, newInstallFixture(t), "https://127.0.0.1:1", ca.pem, tokenFile(t))
	var lines []string
	first := ""
	client.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		lines, first = r.Header.Values(WindowFieldsHeader), r.Header.Get(WindowFieldsHeader)
		return httptest.NewRecorder().Result(), nil
	})
	_, _, _ = client.Window(t.Context(), WindowKey(eraseOp))
	if first != "config-taken" || !slices.Equal(lines, []string{"config-taken", "boot-entries", "installer-last-status", "unplanned-disk"}) {
		t.Fatalf("a read asks for %q", lines)
	}
}

func TestARepeatedEraseMayLoseItsBootEntries(t *testing.T) {
	other := &BootEntries{Outcome: BootEntriesUnknown}
	for name, test := range map[string]struct {
		first, again *BootEntries
		code         int
		kept         *BootEntries
	}{
		"the same post":              {cleaned(), cleaned(), http.StatusNoContent, cleaned()},
		"without them after with":    {cleaned(), nil, http.StatusNoContent, cleaned()},
		"with them after without":    {nil, cleaned(), http.StatusNoContent, nil},
		"without them, both times":   {nil, nil, http.StatusNoContent, nil},
		"with another cleanup after": {cleaned(), other, http.StatusConflict, cleaned()},
	} {
		t.Run(name, func(t *testing.T) {
			w := runningErase(t)
			if code := w.post(eraseWithEntries(test.first)); code != http.StatusNoContent {
				t.Fatalf("first: %d", code)
			}
			if code := w.post(eraseWithEntries(test.again)); code != test.code {
				t.Fatalf("again: %d, want %d", code, test.code)
			}
			status, err := DecodeWindowStatus(strings.NewReader(w.read(WindowFieldBootEntries)))
			if err != nil || status.Erase.State != EraseDone || (status.BootEntries == nil) != (test.kept == nil) || (test.kept != nil && !status.BootEntries.Equal(*test.kept)) {
				t.Fatalf("the window keeps %+v, %v", status.BootEntries, err)
			}
		})
	}
}

func TestOnlyAFinishedEraseSaysWhatItDidWithBootEntries(t *testing.T) {
	for _, state := range []string{EraseReady, EraseRunning, InstallerFailed} {
		post := erasePost(state)
		if state == InstallerFailed {
			post.Code = "erase-failed"
		}
		if err := post.Validate(); err != nil {
			t.Fatal(err)
		}
		if post.BootEntries = cleaned(); post.Validate() == nil {
			t.Errorf("a post of %s names boot entries", state)
		}
	}
}

func TestBootEntriesSayWhatTheirOutcomeDoes(t *testing.T) {
	entry := bootEntriesOf(1, 4)
	for name, test := range map[string]struct {
		entries BootEntries
		ok      bool
	}{
		"none found":                     {BootEntries{Outcome: BootEntriesClean}, true},
		"deleted":                        {*cleaned(), true},
		"left":                           {BootEntries{Outcome: BootEntriesIncomplete, Left: entry}, true},
		"a boot setting left":            {BootEntries{Outcome: BootEntriesIncomplete, Deleted: entry, BootNext: BootNextLeft}, true},
		"unknown":                        {BootEntries{Outcome: BootEntriesUnknown}, true},
		"counted past a full list":       {BootEntries{Outcome: BootEntriesClean, Deleted: bootEntriesOf(MaxBootEntries, 0), DeletedMore: 1}, true},
		"no outcome":                     {BootEntries{}, false},
		"clean with one left":            {BootEntries{Outcome: BootEntriesClean, Left: entry}, false},
		"clean with a boot setting left": {BootEntries{Outcome: BootEntriesClean, Deleted: entry, BootNext: BootNextLeft}, false},
		"incomplete with nothing left":   {BootEntries{Outcome: BootEntriesIncomplete, Deleted: entry}, false},
		"unknown with one deleted":       {BootEntries{Outcome: BootEntriesUnknown, Deleted: entry}, false},
		"counted past a list with room":  {BootEntries{Outcome: BootEntriesClean, Deleted: entry, DeletedMore: 1}, false},
		"too many":                       {BootEntries{Outcome: BootEntriesClean, Deleted: bootEntriesOf(MaxBootEntries+1, 0)}, false},
		"one entry twice":                {BootEntries{Outcome: BootEntriesIncomplete, Deleted: entry, Left: entry}, false},
		"a lowercase number":             {BootEntries{Outcome: BootEntriesClean, Deleted: []BootEntry{{Number: "000a", Label: "Fleet Talos"}}}, false},
		"a label with a control byte":    {BootEntries{Outcome: BootEntriesClean, Deleted: []BootEntry{{Number: "0004", Label: "Fleet\tTalos"}}}, false},
		"a boot setting of no entry":     {BootEntries{Outcome: BootEntriesClean, BootNext: BootNextCleared}, false},
		"a boot setting nobody writes":   {BootEntries{Outcome: BootEntriesClean, Deleted: entry, BootNext: "Kept"}, false},
		"an entry that is counted as -1": {BootEntries{Outcome: BootEntriesClean, DeletedMore: -1}, false},
	} {
		if err := test.entries.Validate(); (err == nil) != test.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestTheLargestFinishedEraseFitsItsLimit posts as many disks and boot
// entries as a post may list, each as long as it may be, and reads them back.
func TestTheLargestFinishedEraseFitsItsLimit(t *testing.T) {
	const size = 1<<62 + 4096
	label := strings.Repeat("W", 64)
	entries := &BootEntries{Outcome: BootEntriesIncomplete, DeletedMore: 65000, LeftMore: 65000, BootNext: BootNextCleared}
	for i := range MaxBootEntries {
		entries.Deleted = append(entries.Deleted, BootEntry{Number: fmt.Sprintf("%04X", i), Label: label})
		entries.Left = append(entries.Left, BootEntry{Number: fmt.Sprintf("F%03X", i), Label: label})
	}
	post := ErasePost{Run: eraseRun, State: EraseDone, BootEntries: entries}
	for i := range MaxEraseDisks {
		disk := ErasedDisk{Serial: fmt.Sprintf("%s%02d", strings.Repeat("S", 54), i), SizeBytes: size, Method: EraseBlockErase, Verify: EraseVerifyCanary, Samples: MaxCanarySamples, WrittenBytes: size}
		disk.VerifiedBytes = disk.VerifyBytes()
		post.Disks = append(post.Disks, disk)
	}
	body, err := json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the largest finished erase is %d of %d bytes", len(body), MaxErasePostBytes)
	if _, err := DecodeErasePost(strings.NewReader(string(body))); err != nil {
		t.Fatal(err)
	}

	f := newInstallFixture(t)
	request := f.eraseRequest()
	request.Erase.Disks = nil
	for _, disk := range post.Disks {
		request.Erase.Disks = append(request.Erase.Disks, EraseDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Method: disk.Method, Verify: disk.Verify, Samples: disk.Samples})
	}
	if opened := f.open(request); opened.code != http.StatusOK {
		t.Fatalf("open: %d %s", opened.code, opened.body)
	}
	f.pin(request, installSource)
	w := eraseWindow{f, t, f.capability(installSource, request.MACs[0])}
	ready := post
	ready.State, ready.BootEntries, ready.Disks = EraseReady, nil, slices.Clone(post.Disks)
	for i := range ready.Disks {
		ready.Disks[i].WrittenBytes, ready.Disks[i].VerifiedBytes = 0, 0
	}
	if ready, grant, done := w.post(ready), w.grant(nil), w.post(post); ready != http.StatusAccepted || grant != http.StatusNoContent || done != http.StatusNoContent {
		t.Fatalf("ready %d, grant %d, erased %d", ready, grant, done)
	}
	if status, err := DecodeWindowStatus(strings.NewReader(w.read(WindowFieldConfigTaken, WindowFieldBootEntries))); err != nil || !status.BootEntries.Equal(*entries) {
		t.Fatalf("read back: %v", err)
	}
}
