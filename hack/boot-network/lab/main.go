// Command lab drives the boot network lab: it serves a site's reservation
// feed from a site store over TLS, and opens and closes boot admissions in
// that store as a Redfish worker would. The store lives in the serving
// process, as a site's does, so open and close ask that process over
// loopback. The lab script runs it beside real Kea and the real
// synchronizer. It is a lab seam, never deployed.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/redfishwork"
)

// control is where the serving process takes open and close. It is
// loopback, so only a command run in the same container reaches it.
const control = "127.0.0.1:8091"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "lab:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: lab serve|open|close [flags]")
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
	bootDir := fs.String("boot", "", "boot evidence directory (serve)")
	tokenFile := fs.String("token-file", "", "synchronizer token file (serve)")
	cert := fs.String("cert", "", "TLS certificate (serve)")
	key := fs.String("key", "", "TLS key (serve)")
	device := fs.String("device", "fleet-provider/server-example-001", "Device namespace/name")
	operation := fs.String("operation", "", "operation UID (open, close)")
	fence := fs.Int64("fence", 1, "operation fence (open)")
	mac := fs.String("mac", "", "boot NIC MAC (open)")
	address := fs.String("address", "", "boot address (open)")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}
	switch os.Args[1] {
	case "serve":
		token, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		// The same listener the site process runs, on :8081, serving the
		// expected DHCP instances of the same synced enrollment.
		enrollment, err := redfish.ParseEnrollment([]byte(os.Getenv("FLEET_REDFISH_ENROLLMENT")))
		if err != nil {
			return err
		}
		if enrollment.DHCP != redfish.DHCPSynced {
			return errors.New("the lab feed needs a synced enrollment")
		}
		store := site.NewStore(nil)
		go func() {
			fmt.Fprintln(os.Stderr, "lab:", http.ListenAndServe(control, admissions(store)))
			os.Exit(1)
		}()
		return redfishwork.BootServer{Store: store, BootRoot: *bootDir, DHCPInstances: enrollment.DHCPInstances}.ServeDHCP(strings.TrimSpace(string(token)), *cert, *key)
	case "open", "close":
		query := url.Values{"device": {*device}, "operation": {*operation}, "fence": {strconv.FormatInt(*fence, 10)}, "mac": {*mac}, "address": {*address}}
		response, err := http.Post("http://"+control+"/"+os.Args[1]+"?"+query.Encode(), "", nil)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
			return errors.New(strings.TrimSpace(string(body)))
		}
		return nil
	}
	return errors.New("unknown command")
}

// admissions opens and closes boot admissions in the serving process's store.
func admissions(store *site.Store) http.Handler {
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
		}
	}
	mux.HandleFunc("POST /open", func(w http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		device, operation := query.Get("device"), query.Get("operation")
		fence, err := strconv.ParseInt(query.Get("fence"), 10, 64)
		normalized, ok := bootnet.NormalizeMAC(query.Get("mac"))
		if err != nil || !ok || operation == "" {
			answer(w, errors.New("open needs an operation, a fence and a MAC"))
			return
		}
		if err := store.Raise(device, fence); err != nil {
			answer(w, err)
			return
		}
		now := time.Now().UTC()
		boot := redfishwork.Boot{Operation: operation, Fence: fence, Mode: "install", MAC: normalized, Address: query.Get("address"), Receipt: "lab", Token: strings.Repeat("0", 64), Created: now, Expires: now.Add(20 * time.Minute)}
		answer(w, store.PutRecord(device, fence, "boot", operation, boot))
	})
	mux.HandleFunc("POST /close", func(w http.ResponseWriter, request *http.Request) {
		device, operation := request.URL.Query().Get("device"), request.URL.Query().Get("operation")
		var boot redfishwork.Boot
		found, err := store.GetRecord(device, "boot", operation, &boot)
		if err != nil || !found {
			answer(w, fmt.Errorf("no boot admission %s: %v", operation, err))
			return
		}
		boot.Closed = true
		answer(w, store.PutRecord(device, boot.Fence, "boot", operation, boot))
	})
	return mux
}
