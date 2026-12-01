package redfishwork

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/site"
)

type enrollmentRevokingBody struct {
	io.Reader
	revoke func()
	once   sync.Once
}

func (body *enrollmentRevokingBody) Read(buffer []byte) (int, error) {
	body.once.Do(body.revoke)
	return body.Reader.Read(buffer)
}

func TestRuntimeEnrollmentRevocationBeforeCommit(t *testing.T) {
	for _, stage := range []string{"body", "authority-read"} {
		for _, change := range []string{"expiry", "closure", "fence", "purpose"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				store, receipts, assignment, boot, raw := enrollmentFixture(t)
				revoke := func() {
					var err error
					switch change {
					case "purpose":
						boot.Purpose = ""
					case "expiry":
						boot.Expires = time.Now().Add(-time.Second)
					case "closure":
						boot.Closed = true
					case "fence":
						err = store.Raise(assignment.Device, assignment.Fence+1)
					}
					if change != "fence" {
						err = store.PutRecord(assignment.Device, assignment.Fence, bootRecords, boot.Operation, boot)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				current := func(context.Context, site.Assignment) error { return nil }
				var body io.Reader = bytes.NewReader(raw)
				if stage == "body" {
					body = &enrollmentRevokingBody{Reader: body, revoke: revoke}
				} else {
					var once sync.Once
					current = func(context.Context, site.Assignment) error { once.Do(revoke); return nil }
				}
				request := httptest.NewRequest(http.MethodPost, "https://example.test/runtime-enroll/"+Key(boot.Operation), body)
				request.TLS = &tls.ConnectionState{}
				request.Header.Set("Authorization", "Bearer "+boot.Token)
				response := httptest.NewRecorder()
				RuntimeEnrollmentHandler(store, receipts, current).ServeHTTP(response, request)
				if response.Code == http.StatusOK {
					t.Fatal("revoked boot acknowledged")
				}
				if _, err := receipts.Load(context.Background(), assignment.Key()); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("revoked receipt persisted: %v", err)
				}
			})
		}
	}
}
