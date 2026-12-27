// Package dhcpsync applies a site's boot-reservation feed to a Kea DHCPv4
// server and reports each applied revision back to the site. It runs beside
// one Kea instance, owned with DHCP by the network owner; Fleet only decides
// which reservations exist. A report is sent only after Kea accepted the
// configuration that serves exactly the reported feed. A reservation is
// dropped at its expiry, whether or not the feed can be reached.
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
	"os"
	"strings"
	"time"

	"go.datum.net/fleet/internal/bootnet"
)

// Syncer is one synchronizer for one Kea instance.
type Syncer struct {
	Feed      string // the site's https DHCP feed origin
	TokenFile string // holds the bearer token; read for every request
	Instance  string
	Socket    string // Kea's unix control socket
	Base      string // Kea configuration without Fleet reservations
	HTTP      *http.Client
	// Refresh is the least time between two reports of one unchanged
	// revision. It defaults to DefaultRefresh.
	Refresh time.Duration
	Now     func() time.Time

	// held is the reservation set Kea last accepted, from the Kea process
	// pid. A zero pid means that what Kea serves is not known: nothing was
	// applied yet, or a config-set did not succeed.
	held bootnet.Feed
	pid  float64
	// goodBase is the base configuration Kea last accepted.
	goodBase []byte
	issued   time.Time // the latest issue time fetched
	// ends is when each reservation held or last fetched ends, by this host's
	// monotonic clock.
	ends           map[bootnet.Reservation]time.Time
	reported       string
	reportedIssued time.Time
	reportedAt     time.Time
}

// DefaultRefresh is how often an unchanged applied feed is reported again.
const DefaultRefresh = 30 * time.Second

// Cycle fetches the feed, applies its unexpired reservations when they
// changed or Kea restarted, and reports it: at once when the applied revision
// changed, and otherwise again with the issue time of this fetch once Refresh
// has passed since the last report. The site proves withdrawal only from a
// report of a feed issued after the admission was published, so an instance
// whose applied revision never changed, because it never fetched the
// reservation, must still report a fresh issue. Any failure leaves the last
// report as the site's evidence, and a refused report is sent again on a
// later cycle; nothing is reported that Kea did not accept.
//
// When there is no feed to apply, because the fetch failed or Kea or the base
// configuration refused the feed, the last accepted reservations stay until
// each expires; see retain. A new synchronizer has none, and cannot tell when those an
// earlier one left in Kea expire, so it then removes them all.
//
// A feed that still carries an expired reservation is applied without it and
// not reported: the report would claim that Kea serves the reservation, and a
// report of the smaller set would echo no feed the site served.
func (s *Syncer) Cycle(ctx context.Context) error {
	feed, fetchErr := s.fetch(ctx)
	status, err := s.command("status-get", nil)
	if err != nil {
		return errors.Join(fetchErr, err)
	}
	pid, _ := status["pid"].(float64)
	if pid == 0 {
		return errors.Join(fetchErr, errors.New("kea status has no pid"))
	}
	if fetchErr != nil {
		return errors.Join(fetchErr, s.retain(pid))
	}
	if err := s.apply(feed, pid); err != nil {
		return errors.Join(err, s.retain(pid))
	}
	if s.held.Revision != feed.Revision {
		return errors.New("the feed still carries a reservation that has expired; it is not served, and the feed is not reported")
	}
	now := s.now()
	refresh := s.Refresh
	if refresh <= 0 {
		refresh = DefaultRefresh
	}
	if s.reported == feed.Revision && (!feed.Issued.After(s.reportedIssued) || now.Sub(s.reportedAt) < refresh) {
		return nil
	}
	if err := s.report(ctx, feed); err != nil {
		return err
	}
	s.reported, s.reportedIssued, s.reportedAt = feed.Revision, feed.Issued, now
	return nil
}

// apply makes Kea serve the feed's unexpired reservations, unless this Kea
// process already does.
func (s *Syncer) apply(feed bootnet.Feed, pid float64) error {
	want, err := s.unexpired(feed)
	if err != nil || (want.Revision == s.held.Revision && pid == s.pid) {
		return err
	}
	base, err := os.ReadFile(s.Base)
	if err != nil {
		return err
	}
	return s.set(base, want, pid)
}

// retain drops what expired from the last accepted reservations, when there is
// no feed to apply. The base configuration may have changed since Kea accepted
// them, and an expired reservation must go even so. A reservation the base now
// refuses goes too, but the others stay, so that one refusal does not cut off
// another server's boot. If that still can't be applied, because the base is
// unreadable or Kea refuses it, nothing says which are still allowed, and all
// go: from the base as it is now, or else from the last one Kea accepted.
func (s *Syncer) retain(pid float64) error {
	want, err := s.unexpired(s.held)
	if err != nil || (want.Revision == s.held.Revision && pid == s.pid) {
		return err
	}
	base, err := os.ReadFile(s.Base)
	failed := []error{err}
	var allowed []bootnet.Reservation
	for _, r := range want.Reservations {
		if _, err := s.config(base, bootnet.Feed{Reservations: []bootnet.Reservation{r}}); err != nil {
			failed = append(failed, err)
		} else {
			allowed = append(allowed, r)
		}
	}
	for _, try := range []struct {
		base         []byte
		reservations []bootnet.Reservation
	}{{base, allowed}, {base, nil}, {s.goodBase, nil}} {
		if want, err = bootnet.NewFeed(try.reservations); err == nil {
			err = s.set(try.base, want, pid)
		}
		if err == nil {
			break
		}
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// setEnds sets when each reservation of a fetched feed ends. The feed carries the
// site's clock, so the time left is Expires less Issued, counted from when the
// fetch began, before the site issued the feed. This host's own idea of the
// date never matters.
//
// An old feed seems to leave more time than there is. So one issued before the
// latest is refused, and an unchanged reservation never ends later than before.
func (s *Syncer) setEnds(feed bootnet.Feed, began time.Time) error {
	if feed.Issued.IsZero() {
		return errors.New("the reservation feed has no issue time")
	}
	if feed.Issued.Before(s.issued) {
		return fmt.Errorf("the reservation feed was issued at %s, before the last one at %s", feed.Issued.Format(time.RFC3339), s.issued.Format(time.RFC3339))
	}
	s.issued = feed.Issued
	ends := map[bootnet.Reservation]time.Time{}
	for _, r := range s.held.Reservations {
		ends[r] = s.ends[r]
	}
	for _, r := range feed.Reservations {
		ends[r] = began.Add(r.Expires.Sub(feed.Issued))
		if before, ok := s.ends[r]; ok && before.Before(ends[r]) {
			ends[r] = before
		}
	}
	s.ends = ends
	return nil
}

// unexpired is the feed without its expired reservations.
func (s *Syncer) unexpired(feed bootnet.Feed) (bootnet.Feed, error) {
	now := s.now()
	var live []bootnet.Reservation
	for _, r := range feed.Reservations {
		if now.Before(s.ends[r]) {
			live = append(live, r)
		}
	}
	return bootnet.NewFeed(live)
}

// set makes Kea serve exactly want, added to base.
func (s *Syncer) set(base []byte, want bootnet.Feed, pid float64) error {
	cfg, err := s.config(base, want)
	if err != nil {
		return err
	}
	// A failed config-set may still have taken effect, for example when only
	// its answer was lost, so until one succeeds nothing is known.
	s.pid = 0
	if _, err := s.command("config-set", cfg); err != nil {
		return err
	}
	s.held, s.pid, s.goodBase = want, pid, base
	return nil
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	token, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	q, err := http.NewRequestWithContext(ctx, method, s.Feed+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	q.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	// The site serves its feed only to an instance it expects.
	q.Header.Set(bootnet.InstanceHeader, s.Instance)
	if body != nil {
		q.Header.Set("Content-Type", "application/json")
	}
	return s.HTTP.Do(q)
}

func (s *Syncer) fetch(ctx context.Context) (bootnet.Feed, error) {
	began := s.now()
	resp, err := s.request(ctx, http.MethodGet, "/dhcp/v1/reservations", nil)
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
	if err := s.setEnds(feed, began); err != nil {
		return bootnet.Feed{}, err
	}
	return feed, nil
}

// report echoes the applied feed exactly as the site served it, issue time
// included: the site proves withdrawal from when each reported feed was
// issued.
func (s *Syncer) report(ctx context.Context, feed bootnet.Feed) error {
	b, _ := json.Marshal(bootnet.Applied{Instance: s.Instance, Feed: feed})
	resp, err := s.request(ctx, http.MethodPost, "/dhcp/v1/applied", b)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("applied report rejected (HTTP %d)", resp.StatusCode)
	}
	return nil
}

// config adds each reservation to the one base subnet that contains its
// address. The base subnet supplies the prefix, gateway and boot options. A
// reservation with no such subnet, or with two, is an error: it is never
// dropped silently. So is one outside the ranges that subnet declares for Fleet,
// or at an address the base configuration or this server already uses.
func (s *Syncer) config(base []byte, feed bootnet.Feed) (map[string]any, error) {
	var cfg map[string]any
	if err := json.Unmarshal(base, &cfg); err != nil {
		return nil, fmt.Errorf("base Kea configuration: %w", err)
	}
	dhcp, _ := cfg["Dhcp4"].(map[string]any)
	subnets, _ := dhcp["subnet4"].([]any)
	if subnets == nil {
		return nil, errors.New("base Kea configuration has no Dhcp4 subnet4 list")
	}
	used := map[netip.Addr]string{}
	if len(feed.Reservations) > 0 {
		if err := usedAddresses(cfg, used); err != nil {
			return nil, err
		}
		own, err := net.InterfaceAddrs()
		if err != nil {
			return nil, err
		}
		for _, a := range own {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				used[p.Addr().Unmap()] = "this server"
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
		if err := inRange(subnet, address); err != nil {
			return nil, fmt.Errorf("reservation %s: %w", r.MAC, err)
		}
		if p := netip.MustParsePrefix(subnet["subnet"].(string)); p.Bits() < 31 && (address == p.Masked().Addr() || !p.Contains(address.Next())) {
			return nil, fmt.Errorf("reservation %s: %s is the network or broadcast address of base subnet %s", r.MAC, address, p)
		}
		if by := used[address]; by != "" {
			return nil, fmt.Errorf("reservation %s: %s already belongs to %s", r.MAC, address, by)
		}
		hosts, _ := subnet["reservations"].([]any)
		subnet["reservations"] = append(hosts, map[string]any{"hw-address": r.MAC, "ip-address": address.String()})
	}
	return cfg, nil
}

// RangesKey is the member of a base subnet's user-context that lists the
// address ranges its reservations may use, each "first-last". They are not
// Kea pools: Kea gives an address from its own pools to any client.
const RangesKey = "fleet-reservation-ranges"

// inRange refuses an address outside every range the subnet declares.
func inRange(subnet map[string]any, address netip.Addr) error {
	declared, _ := subnet["user-context"].(map[string]any)
	ranges, _ := declared[RangesKey].([]any)
	if len(ranges) == 0 {
		return fmt.Errorf("base subnet %v accepts no reservation: its user-context has no %s list", subnet["subnet"], RangesKey)
	}
	inside := false
	for _, v := range ranges {
		text, _ := v.(string)
		from, to, _ := strings.Cut(text, "-")
		first, err1 := netip.ParseAddr(strings.TrimSpace(from))
		last, err2 := netip.ParseAddr(strings.TrimSpace(to))
		if err1 != nil || err2 != nil || !first.Is4() || !last.Is4() || last.Less(first) {
			return fmt.Errorf("base subnet %v: %s entry %v is not an IPv4 range \"first-last\"", subnet["subnet"], RangesKey, v)
		}
		if !address.Less(first) && !last.Less(address) {
			inside = true
		}
	}
	if !inside {
		return fmt.Errorf("%s is outside the %s of base subnet %v", address, RangesKey, subnet["subnet"])
	}
	return nil
}

// usedAddresses collects, at every level of the base configuration, the
// addresses it gives to fixed hosts, gateways, relays and servers. A gateway
// or server identifier it cannot read is an error, so it is never missed.
func usedAddresses(v any, used map[netip.Addr]string) error {
	add := func(v any, by string) {
		text, _ := v.(string)
		if a, err := netip.ParseAddr(strings.TrimSpace(text)); err == nil && !a.IsUnspecified() {
			used[a] = by
		}
	}
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			if err := usedAddresses(item, used); err != nil {
				return err
			}
		}
	case map[string]any:
		hosts, _ := v["reservations"].([]any)
		for _, h := range hosts {
			host, _ := h.(map[string]any)
			add(host["ip-address"], "a fixed host of the base configuration")
		}
		if relay, _ := v["relay"].(map[string]any); relay != nil {
			add(relay["ip-address"], "a relay of the base configuration")
			addresses, _ := relay["ip-addresses"].([]any)
			for _, a := range addresses {
				add(a, "a relay of the base configuration")
			}
		}
		add(v["next-server"], "a server of the base configuration")
		interfaces, _ := v["interfaces"].([]any)
		for _, i := range interfaces {
			// "name/address" makes Kea listen on that address.
			text, _ := i.(string)
			_, address, _ := strings.Cut(text, "/")
			add(address, "this server")
		}
		options, _ := v["option-data"].([]any)
		for _, o := range options {
			option, _ := o.(map[string]any)
			if space, set := option["space"]; set && space != "dhcp4" {
				continue
			}
			by := ""
			switch {
			case option["name"] == "routers" || option["code"] == 3.0:
				by = "a gateway of the base configuration"
			case option["name"] == "dhcp-server-identifier" || option["code"] == 54.0:
				by = "this server"
			}
			data, _ := option["data"].(string)
			if by == "" || data == "" {
				continue
			}
			for _, text := range strings.Split(data, ",") {
				if _, err := netip.ParseAddr(strings.TrimSpace(text)); err != nil {
					return fmt.Errorf("base Kea configuration: cannot read an address from option %v data %q", option["name"], data)
				}
				add(text, by)
			}
		}
		for _, item := range v {
			if err := usedAddresses(item, used); err != nil {
				return err
			}
		}
	}
	return nil
}

// command sends one Kea control command and requires result 0.
func (s *Syncer) command(name string, arguments map[string]any) (map[string]any, error) {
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
