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

	// held is the reservation set Kea last accepted. It is known to be what
	// Kea serves only while Kea still returns its revision; see marker. Its
	// revision is empty from a config-set until one succeeds.
	held bootnet.Feed
	// goodBase is the base configuration Kea last accepted.
	goodBase []byte
	// behind means that Kea runs goodBase because the base configuration was
	// unusable when it read refused.
	behind  bool
	refused []byte
	issued  time.Time // the latest issue time fetched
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
// changed or Kea no longer holds them, and reports it: at once when the applied revision
// changed, and otherwise again with the issue time of this fetch once Refresh
// has passed since the last report. The site proves withdrawal only from a
// report of a feed issued after the admission was published, so an instance
// whose applied revision never changed, because it never fetched the
// reservation, must still report a fresh issue. Any failure leaves the last
// report as the site's evidence, and a refused report is sent again on a
// later cycle; nothing is reported that Kea did not accept, or whose revision
// Kea did not return in the same cycle.
//
// When there is no feed to apply, because the fetch failed or Kea or the base
// configuration refused the feed, the last accepted reservations stay until
// each expires; see retain. A new synchronizer has none, and cannot tell when those an
// earlier one left in Kea expire, so it then removes them all.
//
// A feed that still carries an expired reservation is applied without it and
// not reported: the report would claim that Kea serves the reservation, and a
// report of the smaller set would echo no feed the site served.
//
// While Kea runs an older base configuration, every cycle ends in an error
// that says so, after any report: the report is true, but an edit is waiting.
func (s *Syncer) Cycle(ctx context.Context) (err error) {
	defer func() {
		if s.behind {
			err = errors.Join(err, errors.New("kea runs an older base configuration, because the current one was refused or cannot be read"))
		}
	}()
	feed, fetchErr := s.fetch(ctx)
	serves, err := s.marker()
	if err != nil {
		return errors.Join(fetchErr, err)
	}
	if fetchErr != nil {
		return errors.Join(fetchErr, s.retain(serves))
	}
	applied, err := s.apply(feed, serves)
	if err != nil {
		return errors.Join(err, s.retain(serves))
	}
	if applied {
		if serves, err = s.marker(); err != nil {
			return err
		}
	}
	if serves != s.held.Revision {
		return fmt.Errorf("kea does not return revision %s, which it just accepted, as its server-tag but %q; the feed is not reported", s.held.Revision, serves)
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

// tag is the Kea parameter that carries the revision of the reservations in a
// configuration. Kea uses it only to pick what it loads from a configuration
// database, and server-tag-get returns it alone.
const tag = "server-tag"

// marker is the revision of the reservations Kea serves now, by its own
// answer. It is empty when Kea runs a configuration that is not from here: it
// restarted, or something else reloaded its file. The process ID can't tell,
// because Kea as the main process of a container always has the same one.
func (s *Syncer) marker() (string, error) {
	answer, err := s.command("server-tag-get", nil)
	if refused := (*refusal)(nil); errors.As(err, &refused) {
		return "", nil // no marker, so nothing is known: apply again
	}
	revision, _ := answer[tag].(string)
	return revision, err
}

// unchanged says that Kea serves want already. It does not while Kea runs an
// older base configuration and the current one has been edited since it was
// refused, so that a corrected base is applied even for the same reservations.
// An edit that cannot be read or parsed corrects nothing.
func (s *Syncer) unchanged(want bootnet.Feed, serves string) bool {
	if s.behind {
		if base, err := os.ReadFile(s.Base); err == nil && !bytes.Equal(base, s.refused) && s.usable(base) {
			return false
		}
	}
	return want.Revision == s.held.Revision && want.Revision == serves
}

// usable says that base can be parsed and extended at all.
func (s *Syncer) usable(base []byte) bool {
	_, err := s.config(base, bootnet.Feed{})
	return err == nil
}

// apply makes Kea serve the feed's unexpired reservations, unless it already
// does, and says whether it had to.
func (s *Syncer) apply(feed bootnet.Feed, serves string) (bool, error) {
	want, err := s.unexpired(feed)
	if err != nil || s.unchanged(want, serves) {
		return false, err
	}
	base, err := os.ReadFile(s.Base)
	if err != nil {
		return false, err
	}
	return true, s.set(base, want)
}

// retain drops what expired from the last accepted reservations, when there is
// no feed to apply. The base configuration may have changed since Kea accepted
// them, and an expired reservation must go even so. A reservation the base now
// refuses goes too, but the others stay, so that one refusal does not cut off
// another server's boot. A base that cannot be read or parsed refuses none of
// them: they stay on the last base Kea accepted, as they do before any is due.
//
// The allowed ones are tried twice, since a failure may pass, and then on the
// last base Kea accepted, in case Kea refuses the current one. Only when that
// fails too do they all go.
func (s *Syncer) retain(serves string) error {
	want, err := s.unexpired(s.held)
	if err != nil || s.unchanged(want, serves) {
		return err
	}
	good := s.goodBase
	base, err := os.ReadFile(s.Base)
	failed := []error{err}
	rules := base
	if !s.usable(base) {
		rules = good
	}
	var allowed []bootnet.Reservation
	for _, r := range want.Reservations {
		if _, err := s.config(rules, bootnet.Feed{Reservations: []bootnet.Reservation{r}}); err != nil {
			failed = append(failed, err)
		} else {
			allowed = append(allowed, r)
		}
	}
	for _, try := range []struct {
		base         []byte
		reservations []bootnet.Reservation
	}{{base, allowed}, {base, allowed}, {good, allowed}, {base, nil}, {good, nil}} {
		if want, err = bootnet.NewFeed(try.reservations); err == nil {
			err = s.set(try.base, want)
		}
		if err == nil {
			s.behind, s.refused = !bytes.Equal(try.base, base), base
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
func (s *Syncer) set(base []byte, want bootnet.Feed) error {
	cfg, err := s.config(base, want)
	if err != nil {
		return err
	}
	// A failed config-set may have taken effect, for example when only its
	// answer was lost, or have left Kea with the old configuration and marker
	// but no open socket. Neither is known to serve anything, so without a
	// revision the next apply is never skipped.
	s.held.Revision = ""
	if _, err := s.command("config-set", cfg); err != nil {
		return err
	}
	s.held, s.goodBase, s.behind = want, base, false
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
	if own, set := dhcp[tag]; set && own != "" {
		return nil, fmt.Errorf("base Kea configuration sets %s, which must be left to the synchronizer", tag)
	}
	dhcp[tag] = feed.Revision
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

// refusal is Kea's answer to a command it did not carry out.
type refusal struct{ command, text string }

func (r *refusal) Error() string { return fmt.Sprintf("kea %s failed: %s", r.command, r.text) }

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
		return nil, &refusal{name, resp.Text}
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
