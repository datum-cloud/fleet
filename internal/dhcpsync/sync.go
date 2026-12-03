// Package dhcpsync applies a site's boot-reservation feed to a Kea DHCPv4
// server and reports each applied revision back to the site. It runs beside
// one Kea instance, owned with DHCP by the network owner; Fleet only decides
// which reservations exist. A report is sent only after Kea accepted the
// configuration that serves exactly the reported feed.
package dhcpsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"

	"go.datum.net/fleet/internal/bootnet"
)

// Syncer is one synchronizer for one Kea instance.
type Syncer struct {
	Version    int
	Feed       string // the site's https DHCP feed origin
	Token      string
	Instance   string
	Socket     string // Kea's unix control socket
	ControlURL string
	Base       string // Kea configuration without Fleet reservations
	HTTP       *http.Client
	// Refresh is the least time between two reports of one unchanged
	// revision. It defaults to DefaultRefresh.
	Refresh time.Duration
	Now     func() time.Time

	applied, reported string
	reportedIssued    time.Time
	reportedAt        time.Time
	pid               float64
}

// DefaultRefresh is how often an unchanged applied feed is reported again.
const DefaultRefresh = 30 * time.Second

// Cycle fetches the feed, applies it when it changed or Kea restarted, and
// reports it: at once when the applied revision changed, and otherwise again
// with the issue time of this fetch once Refresh has passed since the last
// report. The site proves withdrawal only from a report of a feed issued
// after the admission was published, so an instance whose applied revision
// never changed, because it never fetched the reservation, must still report
// a fresh issue. Any failure leaves the last report as the site's evidence,
// and a refused report is sent again on a later cycle; nothing is reported
// that Kea did not accept.
func (s *Syncer) Cycle(ctx context.Context) error {
	if s.ControlURL != "" {
		if s.Socket != "" {
			return errors.New("select only one Kea control transport")
		}
		if err := validateControlURL(s.ControlURL); err != nil {
			return err
		}
	}
	if s.Version != 0 && s.Version != 1 && s.Version != 2 {
		return errors.New("unsupported DHCP feed version")
	}
	feed, err := s.fetch(ctx)
	if err != nil {
		return err
	}
	status, err := s.command(ctx, "status-get", nil)
	if err != nil {
		return err
	}
	pid, _ := status["pid"].(float64)
	if pid == 0 {
		return errors.New("kea status has no pid")
	}
	cfg, err := s.config(feed)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(encoded)
	effective := feed.Revision + ":" + hex.EncodeToString(digest[:])
	if effective != s.applied || pid != s.pid {
		if _, err := s.command(ctx, "config-set", cfg); err != nil {
			return err
		}
		s.applied, s.pid = effective, pid
	}
	now := s.now()
	refresh := s.Refresh
	if refresh <= 0 {
		refresh = DefaultRefresh
	}
	if s.reported == s.applied && (!feed.Issued.After(s.reportedIssued) || now.Sub(s.reportedAt) < refresh) {
		return nil
	}
	if err := s.report(ctx, feed); err != nil {
		return err
	}
	s.reported, s.reportedIssued, s.reportedAt = effective, feed.Issued, now
	return nil
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	q, err := http.NewRequestWithContext(ctx, method, s.Feed+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	q.Header.Set("Authorization", "Bearer "+s.Token)
	// The site serves its feed only to an instance it expects.
	q.Header.Set(bootnet.InstanceHeader, s.Instance)
	if body != nil {
		q.Header.Set("Content-Type", "application/json")
	}
	return s.HTTP.Do(q)
}

func (s *Syncer) fetch(ctx context.Context) (bootnet.Feed, error) {
	resp, err := s.request(ctx, http.MethodGet, s.path("reservations"), nil)
	if err != nil {
		return bootnet.Feed{}, err
	}
	defer resp.Body.Close()
	var feed bootnet.Feed
	d := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	d.DisallowUnknownFields()
	if resp.StatusCode != http.StatusOK || d.Decode(&feed) != nil || feed.Verify() != nil {
		return bootnet.Feed{}, fmt.Errorf("invalid reservation feed (HTTP %d)", resp.StatusCode)
	}
	if (s.Version == 2) != (feed.Version == 2) {
		return bootnet.Feed{}, errors.New("DHCP protocol version mismatch")
	}
	return feed, nil
}

// report echoes the applied feed exactly as the site served it, issue time
// included: the site proves withdrawal from when each reported feed was
// issued.
func (s *Syncer) report(ctx context.Context, feed bootnet.Feed) error {
	b, _ := json.Marshal(bootnet.Applied{Instance: s.Instance, Feed: feed})
	resp, err := s.request(ctx, http.MethodPost, s.path("applied"), b)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("applied report rejected (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func (s *Syncer) path(resource string) string {
	if s.Version == 2 {
		return "/dhcp/v2/" + resource
	}
	return "/dhcp/v1/" + resource
}

// config adds each reservation to the one base subnet that contains its
// address. The base subnet supplies the prefix, gateway and boot options. A
// reservation with no such subnet, or with two, is an error: it is never
// dropped silently.
func (s *Syncer) config(feed bootnet.Feed) (map[string]any, error) {
	b, err := os.ReadFile(s.Base)
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("base Kea configuration: %w", err)
	}
	dhcp, _ := cfg["Dhcp4"].(map[string]any)
	if feed.Version == 2 {
		for _, key := range []string{"hosts-database", "hosts-databases", "hooks-libraries"} {
			if _, exists := dhcp[key]; exists {
				return nil, errors.New("scoped composer does not allow external reservation providers")
			}
		}
		if bootOptions(dhcp) {
			return nil, errors.New("scoped base must keep boot options in the boot subnet only")
		}
		encoded, _ := json.Marshal(cfg)
		digest := sha256.Sum256(encoded)
		if hex.EncodeToString(digest[:]) != feed.BaseRevision {
			return nil, errors.New("base Kea configuration differs from the admitted revision")
		}
	}
	subnets, _ := dhcp["subnet4"].([]any)
	if subnets == nil {
		return nil, errors.New("base Kea configuration has no Dhcp4 subnet4 list")
	}
	if feed.Version == 2 {
		if _, exists := dhcp["reservations"]; exists {
			return nil, errors.New("scoped composer owns all reservations")
		}
		if _, exists := dhcp["shared-networks"]; exists {
			return nil, errors.New("scoped composer supports only direct subnet4 entries")
		}
		seen := map[float64]bool{}
		for _, entry := range subnets {
			subnet, ok := entry.(map[string]any)
			identifier, valid := subnet["id"].(float64)
			if !ok || !valid || identifier < 1 || identifier > 4294967295 || identifier != float64(uint32(identifier)) || seen[identifier] {
				return nil, errors.New("base subnet IDs must be unique positive integers")
			}
			seen[identifier] = true
			if _, exists := subnet["reservations"]; exists {
				return nil, errors.New("scoped composer owns all reservations")
			}
		}
	}
	for _, r := range feed.Reservations {
		address := netip.MustParseAddr(r.Address)
		if !address.Is4() {
			return nil, fmt.Errorf("reservation %s is not IPv4", r.MAC)
		}
		var subnet map[string]any
		for _, v := range subnets {
			m, _ := v.(map[string]any)
			if feed.Version == 2 && m["id"] != float64(r.SubnetID) {
				continue
			}
			text, _ := m["subnet"].(string)
			sp, err := netip.ParsePrefix(text)
			if err != nil || !sp.Contains(address) {
				continue
			}
			if subnet != nil {
				return nil, fmt.Errorf("two base subnets contain reservation %s", r.MAC)
			}
			subnet = m
		}
		if subnet == nil {
			return nil, fmt.Errorf("no base subnet contains reservation %s", r.MAC)
		}
		if feed.Version == 2 && r.Purpose == "runtime" && bootOptions(subnet) {
			return nil, errors.New("runtime subnet must not inherit boot options")
		}
		hosts, _ := subnet["reservations"].([]any)
		subnet["reservations"] = append(hosts, map[string]any{"hw-address": r.MAC, "ip-address": address.String()})
	}
	return cfg, nil
}

func bootOptions(config map[string]any) bool {
	for _, key := range []string{"boot-file-name", "next-server", "server-hostname"} {
		if _, exists := config[key]; exists {
			return true
		}
	}
	options, _ := config["option-data"].([]any)
	for _, entry := range options {
		option, _ := entry.(map[string]any)
		if option["code"] == float64(66) || option["code"] == float64(67) || option["name"] == "boot-file-name" || option["name"] == "tftp-server-name" {
			return true
		}
	}
	return false
}

// command sends one Kea control command and requires result 0.
func (s *Syncer) command(ctx context.Context, name string, arguments map[string]any) (map[string]any, error) {
	if s.ControlURL != "" {
		if s.Socket != "" {
			return nil, errors.New("select only one Kea control transport")
		}
		return httpCommand(ctx, s.ControlURL, name, arguments)
	}
	c, err := net.DialTimeout("unix", s.Socket, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	q := map[string]any{"command": name}
	if arguments != nil {
		q["arguments"] = arguments
	}
	if err := json.NewEncoder(c).Encode(q); err != nil {
		return nil, err
	}
	var resp struct {
		Result    int            `json:"result"`
		Text      string         `json:"text"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.NewDecoder(io.LimitReader(c, 4<<20)).Decode(&resp); err != nil {
		return nil, fmt.Errorf("kea %s: %w", name, err)
	}
	if resp.Result != 0 {
		return nil, fmt.Errorf("kea %s failed: %s", name, resp.Text)
	}
	return resp.Arguments, nil
}

// Run cycles until the context ends, reporting each failed cycle.
func (s *Syncer) Run(ctx context.Context, interval time.Duration, failed func(error)) error {
	for {
		if err := s.Cycle(ctx); err != nil {
			failed(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
