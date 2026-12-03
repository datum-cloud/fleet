package dhcpsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

func validateControlURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid Kea control URL")
	}
	address, addressErr := netip.ParseAddr(parsed.Hostname())
	port, portErr := strconv.Atoi(parsed.Port())
	if parsed.Scheme != "http" || addressErr != nil || !address.IsLoopback() || address.Is4In6() || address.Zone() != "" || portErr != nil || port < 1 || port > 65535 || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || parsed.Opaque != "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" {
		return errors.New("Kea control URL must be a literal loopback HTTP origin with an explicit port")
	}
	return nil
}

func httpCommand(ctx context.Context, endpoint, name string, arguments map[string]any) (map[string]any, error) {
	if err := validateControlURL(endpoint); err != nil {
		return nil, err
	}
	command := map[string]any{"command": name}
	if arguments != nil {
		command["arguments"] = arguments
	}
	body, err := json.Marshal(command)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Kea control HTTP status %d", response.StatusCode)
	}
	const limit = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(raw) > limit {
		return nil, errors.New("invalid or oversized Kea control response")
	}
	var replies []struct {
		Result    *int           `json:"result"`
		Text      string         `json:"text"`
		Arguments map[string]any `json:"arguments"`
	}
	if json.Unmarshal(raw, &replies) != nil || len(replies) != 1 || replies[0].Result == nil {
		return nil, errors.New("expected one Kea control result")
	}
	if *replies[0].Result != 0 {
		return nil, fmt.Errorf("kea %s failed: %s", name, replies[0].Text)
	}
	return replies[0].Arguments, nil
}
