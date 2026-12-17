package redfish

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
)

// ErrNoReply means the BMC did not answer a request in time.
var ErrNoReply = errors.New("redfish: no reply in time")

// Response is what a BMC answered to one GET, whatever its status. Body is
// as the BMC sent it, so it can carry addresses, serial numbers and secrets.
type Response struct {
	Status      int
	ContentType string
	Body        []byte
}

type anonymousRead struct{}

// Read sends one GET of a path in the Redfish service and returns the answer
// undecoded. An anonymous read carries no credential. Both go through the
// same pinned and bounded connection as every other request.
func (c *Client) Read(ctx context.Context, path string, anonymous bool) (Response, error) {
	bare, _, _ := strings.Cut(path, "?")
	if _, err := cleanPath(bare); err != nil {
		return Response{}, err
	}
	if anonymous {
		ctx = context.WithValue(ctx, anonymousRead{}, true)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.config.Endpoint+path, nil)
	if err != nil {
		return Response{}, ErrIdentity
	}
	request.Header.Set("Accept", "application/json")
	if !anonymous {
		request.SetBasicAuth(c.config.Username, c.config.Password)
	}
	answer, err := c.config.HTTPClient.Do(request)
	if err != nil {
		return Response{}, readError(err)
	}
	defer answer.Body.Close()
	response := Response{Status: answer.StatusCode, ContentType: answer.Header.Get("Content-Type")}
	if response.Body, err = io.ReadAll(answer.Body); err != nil {
		response.Body = nil
		return response, readError(err)
	}
	return response, nil
}

func readError(err error) error {
	var timeout net.Error
	switch {
	case errors.Is(err, ErrPinMismatch):
		return ErrPinMismatch
	case errors.Is(err, ErrIdentity):
		return ErrIdentity
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return ErrNoReply
	}
	return errTransport
}
