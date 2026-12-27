package main

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
)

func capturedLog(t *testing.T) (logr.Logger, chan map[string]any) {
	lines := make(chan map[string]any, 100)
	return funcr.NewJSON(func(line string) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Errorf("%s: %v", line, err)
		}
		lines <- entry
	}, funcr.Options{}), lines
}

func TestARefusedHandshakeIsLogged(t *testing.T) {
	logger, lines := capturedLog(t)
	server := httptest.NewUnstartedServer(nil)
	server.Config = webhookServer(http.NotFoundHandler(), &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert}, logger)
	server.TLS = server.Config.TLSConfig
	server.StartTLS()
	defer server.Close()
	if response, err := server.Client().Get(server.URL); err == nil {
		response.Body.Close()
		t.Fatal("a client without a certificate was accepted")
	}
	select {
	case entry := <-lines:
		if text, _ := entry["error"].(string); entry["msg"] != "TLS handshake refused" || !strings.Contains(text, "client didn't provide a certificate") {
			t.Fatalf("logged %v", entry)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refused handshake was not logged")
	}
}

func TestFailedHandshakesCannotFloodTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, lines := capturedLog(t)
		errorLog := serverErrorLog(logger)
		refuse := func() {
			errorLog.Printf("http: TLS handshake error from 192.0.2.1:1234: %s", strings.Repeat("x", 2*handshakeErrorBytes))
		}
		for range errorLogLines + 5 {
			refuse()
		}
		if len(lines) != errorLogLines {
			t.Fatalf("%d lines in one window, want %d", len(lines), errorLogLines)
		}
		for range errorLogLines {
			if text := (<-lines)["error"].(string); len(text) != handshakeErrorBytes {
				t.Fatalf("a line carries %d bytes, want %d", len(text), handshakeErrorBytes)
			}
		}
		errorLog.Print("http: panic serving 192.0.2.1:1234: example")
		if len(lines) != 1 {
			t.Fatal("failed handshakes hid another server error")
		}
		if entry := <-lines; entry["msg"] != "webhook server error" {
			t.Fatalf("logged %v", entry)
		}
		time.Sleep(errorLogWindow)
		refuse()
		if len(lines) != 1 {
			t.Fatal("the next window logged nothing")
		}
		if entry := <-lines; entry["suppressed"] != float64(5) {
			t.Fatalf("suppressed = %v, want 5", entry["suppressed"])
		}
	})
}
