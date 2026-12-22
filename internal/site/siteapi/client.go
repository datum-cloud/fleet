package siteapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// Client is the coordinator's client for one site's API. It implements
// delivery.Site.
type Client struct {
	Base  *url.URL
	Token func() (string, error)
	HTTP  *http.Client
}

// NewClient parses the site's base URL.
func NewClient(base string, token func() (string, error), httpClient *http.Client) (*Client, error) {
	parsed, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("siteapi: the site URL must be http or https with a host")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{Base: parsed, Token: token, HTTP: httpClient}, nil
}

// StatusError is the site API's refusal: a response that was not a success.
type StatusError struct {
	Method, Path, Status string
	Code                 int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("siteapi: %s %s: %s", e.Method, e.Path, e.Status)
}

func (c *Client) do(ctx context.Context, method, path string, body, into any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.Base.String()+path, reader)
	if err != nil {
		return err
	}
	token, err := c.Token()
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return &StatusError{Method: method, Path: path, Status: response.Status, Code: response.StatusCode}
	}
	if into == nil {
		return nil
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 4<<20))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// CarriesPayloads is true: the site API receives a payload beside its
// assignment.
func (c *Client) CarriesPayloads() bool { return true }

func (c *Client) Deliver(ctx context.Context, assignment site.Assignment, payload *site.Payload) error {
	return c.do(ctx, http.MethodPut, "/v1/assignments", Delivery{Assignment: assignment, Payload: payload}, nil)
}

func (c *Client) Fence(ctx context.Context, device string) (custody.SiteFence, bool, error) {
	namespace, name, ok := strings.Cut(device, "/")
	if !ok {
		return custody.SiteFence{}, false, errors.New("siteapi: a Device is namespace/name")
	}
	var report FenceReport
	if err := c.do(ctx, http.MethodGet, "/v1/fences/"+url.PathEscape(namespace)+"/"+url.PathEscape(name), nil, &report); err != nil {
		return custody.SiteFence{}, false, err
	}
	return custody.SiteFence{Seen: report.Seen}, true, nil
}

// DeliveryMethods reads the site's declared delivery methods. The simulator
// site declares one set for every Device it serves.
func (c *Client) DeliveryMethods(ctx context.Context, _ string) ([]custody.OfferedMethod, bool, error) {
	var declared struct {
		Methods []custody.OfferedMethod `json:"methods"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/delivery-methods", nil, &declared); err != nil {
		return nil, false, err
	}
	return declared.Methods, true, nil
}

// RelayEndpoint reads the site's relay endpoint. The simulator site reports
// one endpoint, or none, for every Device it serves. A site built before the
// endpoint existed answers 404, which reports none. An endpoint that is not
// a valid one is an error, never a report.
func (c *Client) RelayEndpoint(ctx context.Context, _ string) (string, bool, error) {
	var report RelayReport
	if err := c.do(ctx, http.MethodGet, "/v1/relay-endpoint", nil, &report); err != nil {
		var refused *StatusError
		if errors.As(err, &refused) && refused.Code == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, err
	}
	if report.Endpoint == "" {
		return "", false, nil
	}
	if err := site.ValidRelayEndpoint(report.Endpoint); err != nil {
		return "", false, err
	}
	return report.Endpoint, true, nil
}

// ReleaseWipe reads what the site's release wipe erases. The simulator site
// reports one answer for every Device it serves. A site built before the
// report answers 404, which says it erases nothing.
func (c *Client) ReleaseWipe(ctx context.Context, _ string) (custody.WipeCapability, error) {
	var report WipeReport
	if err := c.do(ctx, http.MethodGet, "/v1/release-wipe", nil, &report); err != nil {
		var refused *StatusError
		if errors.As(err, &refused) && refused.Code == http.StatusNotFound {
			return custody.WipeCapability{}, nil
		}
		return custody.WipeCapability{}, err
	}
	if report.ReleaseWipe == nil {
		return custody.WipeCapability{}, nil
	}
	return *report.ReleaseWipe, nil
}

// BurnInDigest reports none: the simulator site boots no burn-in image, so it
// has no digest that a plan could pin.
func (c *Client) BurnInDigest(context.Context, string) (string, error) { return "", nil }

// PublicUserData reads whether the site's installs carry public user-data. A
// site built before the report answers 404, which says they do not.
func (c *Client) PublicUserData(ctx context.Context, _ string) (bool, error) {
	var report UserDataReport
	if err := c.do(ctx, http.MethodGet, "/v1/public-user-data", nil, &report); err != nil {
		var refused *StatusError
		if errors.As(err, &refused) && refused.Code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return report.PublicUserData, nil
}

// InternetSSH reads whether SSH from the internet to the site's servers was
// tested. A site built before the report answers 404, which says it was not.
func (c *Client) InternetSSH(ctx context.Context, _ string) (bool, error) {
	var report InternetSSHReport
	if err := c.do(ctx, http.MethodGet, "/v1/internet-ssh", nil, &report); err != nil {
		var refused *StatusError
		if errors.As(err, &refused) && refused.Code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return report.InternetSSH, nil
}

func (c *Client) Results(ctx context.Context) ([]site.Stored, error) {
	var held []site.Stored
	return held, c.do(ctx, http.MethodGet, "/v1/results", nil, &held)
}

func (c *Client) Forget(ctx context.Context, stored site.Stored) error {
	return c.do(ctx, http.MethodDelete, "/v1/results", stored, nil)
}
