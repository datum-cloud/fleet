package runtimeproof

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type revokingBody struct {
	io.Reader
	revoke func()
	once   sync.Once
}

func (body *revokingBody) Read(buffer []byte) (int, error) {
	body.once.Do(body.revoke)
	return body.Reader.Read(buffer)
}

func TestEnrollmentRevalidatesAfterBodyAndReceiptLock(t *testing.T) {
	for _, stage := range []string{"body", "receipt-lock"} {
		t.Run(stage, func(t *testing.T) {
			expected, raw, _ := fixture(t)
			store := newStore(t)
			var revoked atomic.Bool
			authenticated := make(chan struct{})
			var once sync.Once
			handler := Handler{Store: store, Authorize: func(*http.Request) (Expected, error) {
				once.Do(func() { close(authenticated) })
				if revoked.Load() {
					return Expected{}, errors.New("revoked")
				}
				return expected, nil
			}}
			var body io.Reader = bytes.NewReader(raw)
			if stage == "body" {
				body = &revokingBody{Reader: body, revoke: func() { revoked.Store(true) }}
			}
			request := httptest.NewRequest(http.MethodPost, "https://example.test/enroll", body)
			request.TLS = &tls.ConnectionState{}
			response := httptest.NewRecorder()
			if stage == "receipt-lock" {
				lock, err := os.OpenFile(filepath.Join(store.directory, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() { handler.ServeHTTP(response, request); close(done) }()
				select {
				case <-authenticated:
				case <-time.After(time.Second):
					t.Fatal("initial authorization missing")
				}
				revoked.Store(true)
				if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
					t.Fatal(err)
				}
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("enrollment remained blocked")
				}
			} else {
				handler.ServeHTTP(response, request)
			}
			if response.Code == http.StatusOK {
				t.Fatal("revoked request acknowledged")
			}
			if _, err := store.Load(context.Background(), expected.OperationUID); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("revoked identity persisted: %v", err)
			}
		})
	}
}
