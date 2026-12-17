// Package bmccapture records what a BMC answers, for a fault report or a test
// fixture. It only reads, it reads each page once, and it keeps only what an
// allow-list of Redfish names and values covers. See
// docs/operations/bmc-discovery.md.
package bmccapture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"go.datum.net/fleet/internal/redfish"
)

// Format names the layout of a Bundle.
const Format = "fleet-bmc-capture/v1"

const (
	root           = "/redfish/v1"
	maxRequests    = 150
	maxBytes       = 16 << 20
	maxUnanswered  = 3
	outOfRequests  = "the request limit was reached"
	outOfBytes     = "the size limit was reached"
	outOfTime      = "the time limit was reached"
	refused        = "the BMC refused the credential, which was not sent again"
	unanswered     = "the BMC left 3 requests in a row unanswered"
	failedNoReply  = "no reply in time"
	failedNoAnswer = "the connection failed or the answer could not be read"
)

// Reader sends one GET to a BMC. A *redfish.Client is one.
type Reader interface {
	Read(ctx context.Context, path string, anonymous bool) (redfish.Response, error)
}

// Bundle is one capture with every identifier replaced. The same original
// value has the same replacement everywhere in it.
type Bundle struct {
	Format string `json:"format"`
	// SystemReads is how many of Requests read a System page.
	SystemReads int `json:"systemReads"`
	Requests    int `json:"requests"`
	// Stopped is why the capture ended early. It is empty for a whole one.
	Stopped   string     `json:"stopped,omitempty"`
	Responses []Response `json:"responses"`
}

// Response is the answer to one GET. Document is a JSON body, and Text any
// other body.
type Response struct {
	Path        string `json:"path"`
	Anonymous   bool   `json:"anonymous,omitempty"`
	Status      int    `json:"status,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Failure     string `json:"failure,omitempty"`
	Document    any    `json:"document,omitempty"`
	Text        string `json:"text,omitempty"`
}

type exchange struct {
	path      string
	anonymous bool
	answer    redfish.Response
	failure   string
	document  any
}

var systemPage = regexp.MustCompile(`(?i)^/redfish/v1/systems/[^/]+$`)

var standard = []string{root + "/Systems", root + "/Managers", root + "/UpdateService", root + "/TaskService", root + "/Chassis"}

var followed = strings.Fields(`Systems Managers UpdateService Tasks Chassis Members Bios @Redfish.Settings SettingsObject BootOptions
	EthernetInterfaces SecureBoot Storage Drives Volumes VirtualMedia FirmwareInventory Thermal @Redfish.ActionInfo`)

// Capture reads the anonymous service root, then the pages Fleet uses with
// the client's credential. It fails only when the BMC shows a key other than
// the approved one. The values in known never appear in the Bundle.
func Capture(ctx context.Context, bmc Reader, known []string) (Bundle, error) {
	walk := walk{bmc: bmc, seen: map[string]bool{}}
	if err := walk.run(ctx); err != nil {
		return Bundle{}, err
	}
	redactor := newRedactor(known, walk.exchanges)
	bundle := Bundle{Format: Format, SystemReads: walk.systemReads, Requests: len(walk.exchanges), Stopped: walk.stopped}
	for _, exchange := range walk.exchanges {
		bundle.Responses = append(bundle.Responses, redactor.response(exchange))
	}
	return bundle, nil
}

type walk struct {
	bmc         Reader
	seen        map[string]bool
	queue       []string
	exchanges   []exchange
	systemReads int
	bytes       int
	silent      int
	stopped     string
}

func (w *walk) run(ctx context.Context) error {
	if _, err := w.read(ctx, root+"/", true); err != nil {
		return err
	}
	service, err := w.read(ctx, root+"/", false)
	if err != nil {
		return err
	}
	w.seen[root] = true
	if w.follow(service); len(w.queue) == 0 {
		w.add(standard...)
	}
	for len(w.queue) != 0 && w.stopped == "" {
		if len(w.exchanges) >= maxRequests {
			w.stopped = outOfRequests
			return nil
		}
		path := w.queue[0]
		w.queue = w.queue[1:]
		page, err := w.read(ctx, path, false)
		if err != nil {
			return err
		}
		w.follow(page)
	}
	return nil
}

func (w *walk) read(ctx context.Context, path string, anonymous bool) (exchange, error) {
	if systemPage.MatchString(path) {
		w.systemReads++
	}
	answer, err := w.bmc.Read(ctx, path, anonymous)
	page := exchange{path: path, anonymous: anonymous, answer: answer}
	w.silent++
	switch {
	case errors.Is(err, redfish.ErrPinMismatch):
		return exchange{}, err
	case errors.Is(err, redfish.ErrNoReply):
		page.failure = failedNoReply
	case err != nil:
		page.failure = failedNoAnswer
	default:
		w.silent = 0
	}
	w.bytes += len(answer.Body)
	if strings.Contains(strings.ToLower(answer.ContentType), "json") || answer.ContentType == "" {
		page.document = parse(answer.Body)
	}
	w.exchanges = append(w.exchanges, page)
	switch {
	case ctx.Err() != nil:
		w.stopped = outOfTime
	case w.silent >= maxUnanswered:
		w.stopped = unanswered
	case !anonymous && (answer.Status == http.StatusUnauthorized || answer.Status == http.StatusLocked || answer.Status == http.StatusForbidden && path == root+"/"):
		w.stopped = refused
	case w.bytes > maxBytes:
		w.stopped = outOfBytes
	}
	return page, nil
}

func parse(body []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var document any
	if decoder.Decode(&document) != nil || decoder.More() {
		return nil
	}
	return document
}

func (w *walk) add(paths ...string) {
	for _, path := range paths {
		path = strings.TrimSuffix(path, "/")
		if key := strings.ToLower(path); strings.HasPrefix(path, root+"/") && !strings.Contains(path, "//") && !strings.ContainsAny(path, "#%") && !w.seen[key] {
			w.seen[key] = true
			w.queue = append(w.queue, path)
		}
	}
}

func (w *walk) follow(page exchange) {
	if page.answer.Status != http.StatusOK {
		return
	}
	document, ok := page.document.(map[string]any)
	if !ok {
		return
	}
	if collection := bare(page.path); !systemPage.MatchString(collection) {
		if next, ok := document["Members@odata.nextLink"].(string); ok && strings.HasPrefix(next, collection+"?") {
			w.add(next)
		}
	}
	w.add(links(document)...)
}

func links(value any) []string {
	var out []string
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			out = append(out, links(item)...)
		}
	case map[string]any:
		for _, name := range followed {
			out = append(out, targets(value[name])...)
		}
		for _, name := range slices.Sorted(maps.Keys(value)) {
			out = append(out, links(value[name])...)
		}
	}
	return out
}

func targets(value any) []string {
	var out []string
	switch value := value.(type) {
	case string:
		out = append(out, bare(value))
	case []any:
		for _, item := range value {
			if _, text := item.(string); !text {
				out = append(out, targets(item)...)
			}
		}
	case map[string]any:
		if path, ok := value["@odata.id"].(string); ok {
			out = append(out, bare(path))
		}
	}
	return out
}

func bare(path string) string {
	path, _, _ = strings.Cut(path, "?")
	return path
}
