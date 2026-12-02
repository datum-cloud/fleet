package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOldOrMixedAuthorityRejected(t *testing.T) {
	for _, scenario := range []string{"unversioned", "old-state", "old-document", "old-config"} {
		t.Run(scenario, func(t *testing.T) {
			options, server := fixture(t, "https://127.0.0.1:8443")
			state := server.state
			switch scenario {
			case "unversioned":
				state.Schema = ""
			case "old-state":
				state.Schema = "fleet-acceptance-authority/v2"
			case "old-document":
				state.Document.Schema = "fleet-runtime-install/v2"
			case "old-config":
				state.Document.Config.Schema = "fleet-runtime-config/v2"
			}
			path := filepath.Join(options.directory, "authority.json")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := writeJSON(path, state); err != nil {
				t.Fatal(err)
			}
			if _, err := loadAuthority(options.directory); err == nil {
				t.Fatal("old or mixed authority accepted")
			}
		})
	}
}

func TestOldReceiptAndEndpointsRejected(t *testing.T) {
	_, server := fixture(t, "https://127.0.0.1:8443")
	raw := bytes.Replace(receiptBytes(t, server), []byte("fleet-installer-receipt/v3"), []byte("fleet-installer-receipt/v2"), 1)
	response := respond(server, requestFor(server, http.MethodPost, endpoint(server, "enroll"), bytes.NewReader(raw)))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("old receipt status: %d", response.Code)
	}
	for _, path := range []string{"/runtime-install-v2/" + server.state.Bootstrap.OperationKey + "/config", "/runtime-enroll-v2/" + server.state.Bootstrap.OperationKey} {
		response := respond(server, requestFor(server, http.MethodGet, path, nil))
		if response.Code == http.StatusOK {
			t.Fatal("old endpoint accepted")
		}
	}
	noReceipt(t, server)
}
