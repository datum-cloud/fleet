package dhcpsync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bootnet"
)

const token = "synthetic-dhcp-synchronizer-token-0123456789"

// fakeKea returns its server tag and records each config-set.
type fakeKea struct {
	mu      sync.Mutex
	running map[string]any // the configuration in effect
	noTag   bool           // answer server-tag-get as an unknown command
	fail    bool
	lose    bool // accept a config-set but close without an answer
	refuse  func(config string) bool
	drop    int // refuse this many config-sets, then accept
	configs []map[string]any
}

func (k *fakeKea) serve(t *testing.T) string {
	dir, err := os.MkdirTemp("", "kea")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "ctrl")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var q struct {
				Command   string         `json:"command"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.NewDecoder(c).Decode(&q)
			k.mu.Lock()
			resp := map[string]any{"result": 0}
			switch {
			case q.Command == "server-tag-get" && k.noTag:
				resp = map[string]any{"result": 2, "text": "synthetic: not supported"}
			case q.Command == "server-tag-get":
				dhcp, _ := k.running["Dhcp4"].(map[string]any)
				tag, _ := dhcp["server-tag"].(string)
				resp["arguments"] = map[string]any{"server-tag": tag}
			case q.Command == "config-set" && k.fail:
				resp = map[string]any{"result": 1, "text": "synthetic rejection"}
			case q.Command == "config-set" && k.drop > 0:
				k.drop--
				resp = map[string]any{"result": 1, "text": "synthetic passing failure"}
			case q.Command == "config-set" && k.refuse != nil && k.refuse(fmt.Sprint(q.Arguments)):
				resp = map[string]any{"result": 1, "text": "synthetic refusal"}
			case q.Command == "config-set":
				k.configs = append(k.configs, q.Arguments)
				k.running = q.Arguments
				if k.lose {
					resp = nil
				}
			}
			k.mu.Unlock()
			if resp != nil {
				_ = json.NewEncoder(c).Encode(resp)
			}
			c.Close()
		}
	}()
	return path
}

func (k *fakeKea) applied() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.configs)
}

// reload makes Kea run a configuration without reservations or revision, as
// its own file has it, in the same process as before.
func (k *fakeKea) reload() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.running = map[string]any{"Dhcp4": map[string]any{"subnet4": []any{}}}
}

// serving is the addresses the configuration in effect reserves.
func (k *fakeKea) serving() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := []string{}
	if k.running == nil {
		return "no configuration"
	}
	for _, v := range k.running["Dhcp4"].(map[string]any)["subnet4"].([]any) {
		hosts, _ := v.(map[string]any)["reservations"].([]any)
		for _, h := range hosts {
			out = append(out, h.(map[string]any)["ip-address"].(string))
		}
	}
	return strings.Join(out, " ")
}

// fakeSite serves a feed, stamped with a later issue time on each request,
// only to an instance that names itself, and records applied reports.
type fakeSite struct {
	mu      sync.Mutex
	feed    bootnet.Feed
	served  int
	refuse  bool
	down    bool      // answer no feed request
	issued  time.Time // when set, the issue time of every feed
	reports []bootnet.Applied
}

var issuedBase = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

func (f *fakeSite) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch q.URL.Path {
		case "/dhcp/v1/reservations":
			if q.Header.Get(bootnet.InstanceHeader) != "kea-0" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if f.down {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			f.served++
			feed := f.feed
			feed.Issued = issuedBase.Add(time.Duration(f.served) * time.Second)
			if !f.issued.IsZero() {
				feed.Issued = f.issued
			}
			_ = json.NewEncoder(w).Encode(feed)
		case "/dhcp/v1/applied":
			var a bootnet.Applied
			b, _ := io.ReadAll(q.Body)
			if json.Unmarshal(b, &a) != nil || a.Verify() != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if f.refuse {
				w.WriteHeader(http.StatusConflict)
				return
			}
			f.reports = append(f.reports, a)
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func (f *fakeSite) set(t *testing.T, rs ...bootnet.Reservation) {
	feed, err := bootnet.NewFeed(rs)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.feed = feed
	f.mu.Unlock()
}

func (f *fakeSite) reported() []bootnet.Applied {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bootnet.Applied(nil), f.reports...)
}

func newSyncer(t *testing.T) (*Syncer, *fakeKea, *fakeSite) {
	kea := &fakeKea{}
	site := &fakeSite{}
	site.set(t)
	srv := httptest.NewTLSServer(site.handler(t))
	t.Cleanup(srv.Close)
	base := filepath.Join(t.TempDir(), "kea-dhcp4.conf")
	os.WriteFile(base, []byte(`{"Dhcp4":{"subnet4":[{"id":1,"subnet":"192.0.2.0/24","relay":{"ip-addresses":["192.0.2.1"]},"user-context":{"fleet-reservation-ranges":["192.0.2.10-192.0.2.19"]}},{"id":2,"subnet":"198.51.100.0/24"}]}}`), 0600)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte(token+"\n"), 0600)
	return &Syncer{Feed: srv.URL, TokenFile: tokenFile, Instance: "kea-0", Socket: kea.serve(t), Base: base, HTTP: srv.Client()}, kea, site
}

var reservation = bootnet.Reservation{MAC: "52:54:00:77:01:0a", Address: "192.0.2.10", Expires: issuedBase.Add(time.Hour)}

func TestAppliesReservationIntoItsContainingSubnetThenReports(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	if err := s.Cycle(ctx); err != nil || kea.applied() != 1 || len(site.reported()) != 1 {
		t.Fatalf("empty feed not applied and reported: %v", err)
	}
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	kea.mu.Lock()
	subnets := kea.configs[1]["Dhcp4"].(map[string]any)["subnet4"].([]any)
	kea.mu.Unlock()
	hosts, _ := json.Marshal(subnets[0].(map[string]any)["reservations"])
	if string(hosts) != `[{"hw-address":"52:54:00:77:01:0a","ip-address":"192.0.2.10"}]` || subnets[1].(map[string]any)["reservations"] != nil {
		t.Fatalf("reservation not placed in exactly its subnet: %s", hosts)
	}
	reports := site.reported()
	if len(reports) != 2 || !reports[1].Feed.Has(reservation.MAC, reservation.Address) || reports[1].Instance != "kea-0" {
		t.Fatalf("applied revision not reported: %+v", reports)
	}
	// The report echoes the feed as served, issue time included.
	if !reports[1].Feed.Issued.Equal(issuedBase.Add(2*time.Second)) || !reports[0].Feed.Issued.Equal(issuedBase.Add(time.Second)) {
		t.Fatalf("report did not echo the served feed's issue time: %+v", reports)
	}
	// An unchanged feed, though issued later, is neither re-applied nor
	// re-reported before the refresh interval; a restarted Kea
	// lost its reservations and is re-applied without a report.
	if err := s.Cycle(ctx); err != nil || kea.applied() != 2 || len(site.reported()) != 2 {
		t.Fatalf("unchanged feed churned: %v", err)
	}
	kea.reload()
	if err := s.Cycle(ctx); err != nil || kea.applied() != 3 || len(site.reported()) != 2 {
		t.Fatalf("restarted Kea not re-applied: %v", err)
	}
	site.set(t)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 3 || site.reported()[2].Feed.Serves(reservation.MAC, reservation.Address) {
		t.Fatalf("withdrawal not applied and reported: %v", err)
	}
}

// TestAnUnchangedFeedIsReportedAgainAfterTheRefreshInterval: an instance
// whose applied revision never changes still reports, once per refresh
// interval, the feed with the issue time of its latest fetch, without
// applying it again. A refused report is sent again on the next cycle.
func TestAnUnchangedFeedIsReportedAgainAfterTheRefreshInterval(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 1 {
		t.Fatalf("first report: %v", err)
	}
	now = now.Add(DefaultRefresh - time.Second)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 1 {
		t.Fatalf("re-reported before the refresh interval: %v, %d", err, len(site.reported()))
	}
	now = now.Add(time.Second)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 2 || kea.applied() != 1 {
		t.Fatalf("not re-reported after the refresh interval, or re-applied: %v, %d reports, %d applies", err, len(site.reported()), kea.applied())
	}
	if r := site.reported(); r[1].Feed.Revision != r[0].Feed.Revision || !r[1].Feed.Issued.Equal(issuedBase.Add(3*time.Second)) {
		t.Fatalf("refreshed report = %+v, want the latest fetch's issue time", r[1].Feed)
	}
	// The site refuses a report: it is not believed sent.
	site.mu.Lock()
	site.refuse = true
	site.mu.Unlock()
	now = now.Add(DefaultRefresh)
	if err := s.Cycle(ctx); err == nil {
		t.Fatal("a refused report was not an error")
	}
	site.mu.Lock()
	site.refuse = false
	site.mu.Unlock()
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 3 || !site.reported()[2].Feed.Issued.Equal(issuedBase.Add(5*time.Second)) {
		t.Fatalf("refused report not sent again with the next fetch: %v, %+v", err, site.reported())
	}
	// A changed revision is reported at once, inside the interval.
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 4 || !site.reported()[3].Feed.Has(reservation.MAC, reservation.Address) {
		t.Fatalf("changed revision not reported at once: %v", err)
	}
}

func TestNothingIsReportedThatKeaDidNotAccept(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	kea.mu.Lock()
	kea.fail = true
	kea.mu.Unlock()
	site.set(t, reservation)
	if err := s.Cycle(ctx); err == nil || len(site.reported()) != 0 {
		t.Fatal("a rejected configuration was reported as applied")
	}
	kea.mu.Lock()
	kea.fail = false
	kea.mu.Unlock()
	site.set(t, bootnet.Reservation{MAC: reservation.MAC, Address: "203.0.113.10", Expires: reservation.Expires})
	if err := s.Cycle(ctx); err == nil || kea.serving() != "" || len(site.reported()) != 0 {
		t.Fatal("a reservation without a base subnet was dropped or applied")
	}
	// Two base subnets containing one address are ambiguous: refused.
	overlap := filepath.Join(t.TempDir(), "overlap.conf")
	os.WriteFile(overlap, []byte(`{"Dhcp4":{"subnet4":[{"id":1,"subnet":"192.0.2.0/24"},{"id":2,"subnet":"192.0.2.0/25"}]}}`), 0600)
	s.Base = overlap
	site.set(t, reservation)
	if err := s.Cycle(ctx); err == nil || kea.serving() != "" || len(site.reported()) != 0 {
		t.Fatal("a reservation in two base subnets was applied")
	}
	os.WriteFile(s.TokenFile, []byte("wrong-token-wrong-token-wrong-token-0000"), 0600)
	if err := s.Cycle(ctx); err == nil {
		t.Fatal("an unauthenticated feed was accepted")
	}
}

// TestTheSynchronizerNamesItselfOnTheFeedRequest: the site serves its feed
// only to an expected instance, so the request carries the instance name.
func TestTheSynchronizerNamesItselfOnTheFeedRequest(t *testing.T) {
	s, kea, site := newSyncer(t)
	s.Instance = "kea-9"
	if err := s.Cycle(context.Background()); err == nil || kea.serving() != "" || len(site.reported()) != 0 {
		t.Fatal("a feed refused to this instance was applied")
	}
	s.Instance = "kea-0"
	if err := s.Cycle(context.Background()); err != nil || len(site.reported()) != 1 {
		t.Fatalf("the named instance was not served: %v", err)
	}
}

func TestForgedFeedIsRejectedBeforeKea(t *testing.T) {
	s, kea, site := newSyncer(t)
	site.set(t, reservation)
	site.mu.Lock()
	site.feed.Reservations[0].Address = "192.0.2.99"
	site.mu.Unlock()
	if err := s.Cycle(context.Background()); err == nil || kea.serving() != "" {
		t.Fatal("a feed whose revision does not match its reservations was applied")
	}
}

// TestAnExpiredReservationIsDroppedWhileTheFeedIsUnreachable: each
// reservation leaves Kea at its own expiry without a fetch, nothing is
// reported meanwhile, and the next served feed is reported at once although
// Kea already holds exactly its reservations.
func TestAnExpiredReservationIsDroppedWhileTheFeedIsUnreachable(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	// The two clocks disagree by decades; only the time left counts. The first
	// feed is issued one second after issuedBase.
	start := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	s.Now = func() time.Time { return now }
	first := bootnet.Reservation{MAC: reservation.MAC, Address: "192.0.2.10", Expires: issuedBase.Add(time.Second + time.Minute)}
	second := bootnet.Reservation{MAC: "52:54:00:77:01:0b", Address: "192.0.2.11", Expires: issuedBase.Add(time.Hour)}
	site.set(t, first, second)
	if err := s.Cycle(ctx); err != nil || kea.serving() != "192.0.2.10 192.0.2.11" || len(site.reported()) != 1 {
		t.Fatalf("not applied and reported: %v, %q", err, kea.serving())
	}
	site.mu.Lock()
	site.down = true
	site.mu.Unlock()
	now = start.Add(time.Minute - time.Second)
	if err := s.Cycle(ctx); err == nil || kea.applied() != 1 {
		t.Fatalf("an unreachable feed changed Kea before any expiry: %v", err)
	}
	now = start.Add(time.Minute)
	if err := s.Cycle(ctx); err == nil || kea.serving() != "192.0.2.11" || len(site.reported()) != 1 {
		t.Fatalf("expired reservation: %v, Kea serves %q, %d reports", err, kea.serving(), len(site.reported()))
	}
	// A Kea restarted meanwhile gets back only what has not expired.
	kea.reload()
	if err := s.Cycle(ctx); err == nil || kea.applied() != 3 || kea.serving() != "192.0.2.11" {
		t.Fatalf("restarted Kea: %v, serves %q", err, kea.serving())
	}
	site.set(t, second)
	site.mu.Lock()
	site.down = false
	site.mu.Unlock()
	if err := s.Cycle(ctx); err != nil || kea.applied() != 3 || len(site.reported()) != 2 || site.reported()[1].Feed.Serves(first.MAC, first.Address) {
		t.Fatalf("withdrawal not reported once the feed served it: %v, %d reports", err, len(site.reported()))
	}
}

// TestAFeedWithAnExpiredReservationIsNotReported: the feed still carries a
// reservation with no time left. It is not served, and no report claims that
// it is, or that it was withdrawn.
func TestAFeedWithAnExpiredReservationIsNotReported(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	other := bootnet.Reservation{MAC: "52:54:00:77:01:0b", Address: "192.0.2.11", Expires: reservation.Expires}
	site.set(t, bootnet.Reservation{MAC: reservation.MAC, Address: reservation.Address, Expires: issuedBase.Add(time.Second)}, other)
	if err := s.Cycle(ctx); err == nil || kea.serving() != "192.0.2.11" || len(site.reported()) != 0 {
		t.Fatalf("expired reservation in the feed: %v, Kea serves %q, %d reports", err, kea.serving(), len(site.reported()))
	}
	site.set(t, other)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 1 {
		t.Fatalf("the feed without it was not reported: %v", err)
	}
}

// TestAnOldFeedNeverExtendsAReservation: a reservation ends when the first
// feed that carried it said, whatever a late or repeated feed seems to leave.
func TestAnOldFeedNeverExtendsAReservation(t *testing.T) {
	s, kea, site := newSyncer(t)
	start := time.Now()
	site.set(t, bootnet.Reservation{MAC: reservation.MAC, Address: reservation.Address, Expires: issuedBase.Add(time.Minute)})
	for _, step := range []struct {
		name          string
		after, issued time.Duration
		serving       string
		err           string
	}{
		{"first feed", 0, 0, reservation.Address, ""},
		{"issued before the last", 30 * time.Second, -time.Second, reservation.Address, "before the last one"},
		{"issued later but delivered late", 30 * time.Second, time.Second, reservation.Address, ""},
		{"at the end", time.Minute, time.Second, "", "has expired"},
		{"repeated after the end", 2 * time.Minute, time.Second, "", "has expired"},
	} {
		s.Now = func() time.Time { return start.Add(step.after) }
		site.mu.Lock()
		site.issued = issuedBase.Add(step.issued)
		site.mu.Unlock()
		err := s.Cycle(context.Background())
		if kea.serving() != step.serving || (err == nil) != (step.err == "") || (err != nil && !strings.Contains(err.Error(), step.err)) {
			t.Fatalf("%s: Kea serves %q, error %v", step.name, kea.serving(), err)
		}
	}
	feed, _ := bootnet.NewFeed(nil)
	if err := s.setEnds(feed, start); err == nil {
		t.Fatal("a feed without an issue time was accepted")
	}
}

// TestNothingIsReportedThatKeaNoLongerHolds: Kea lost its reservations in a
// restart or an outside reload, and cannot take them back. A report is due,
// but the reservations are not served, so none is sent until they are again.
func TestNothingIsReportedThatKeaNoLongerHolds(t *testing.T) {
	s, kea, site := newSyncer(t)
	s.Refresh = time.Nanosecond
	ctx := context.Background()
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 1 {
		t.Fatal(err)
	}
	kea.reload()
	kea.mu.Lock()
	kea.fail = true
	kea.mu.Unlock()
	if err := s.Cycle(ctx); err == nil || kea.serving() != "" || len(site.reported()) != 1 {
		t.Fatalf("Kea serves %q, yet %d reports: %v", kea.serving(), len(site.reported()), err)
	}
	kea.mu.Lock()
	kea.fail = false
	kea.mu.Unlock()
	if err := s.Cycle(ctx); err != nil || kea.serving() != reservation.Address || len(site.reported()) != 2 {
		t.Fatalf("not applied and reported again: Kea serves %q, %d reports, %v", kea.serving(), len(site.reported()), err)
	}
}

// TestAFailedConfigSetIsNeverTakenAsTheOldState: Kea fails a config-set and
// still names the old revision, but may no longer listen. When the feed returns
// to the old set, that is applied again before it is reported.
func TestAFailedConfigSetIsNeverTakenAsTheOldState(t *testing.T) {
	s, kea, site := newSyncer(t)
	s.Refresh = time.Nanosecond
	ctx := context.Background()
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil || kea.applied() != 1 {
		t.Fatal(err)
	}
	fail := func(n int) {
		kea.mu.Lock()
		kea.drop = n
		kea.mu.Unlock()
	}
	// Every config-set of the cycle fails: the new set and all of retain's.
	site.set(t)
	fail(100)
	if err := s.Cycle(ctx); err == nil || kea.applied() != 1 || len(site.reported()) != 1 {
		t.Fatalf("failed config-set: %v, %d applies, %d reports", err, kea.applied(), len(site.reported()))
	}
	site.set(t, reservation)
	if err := s.Cycle(ctx); err == nil || len(site.reported()) != 1 {
		t.Fatalf("reported while Kea still fails: %v", err)
	}
	fail(0)
	if err := s.Cycle(ctx); err != nil || kea.applied() != 2 || len(site.reported()) != 2 {
		t.Fatalf("not applied again before the report: %v, %d applies, %d reports", err, kea.applied(), len(site.reported()))
	}
	// Only the new set fails: retain applies the old one in the same cycle,
	// although Kea named its revision when the cycle began.
	site.set(t)
	fail(1)
	if err := s.Cycle(ctx); err == nil || kea.applied() != 3 || kea.serving() != reservation.Address || len(site.reported()) != 2 {
		t.Fatalf("the old set was not restored in the same cycle: %v, %d applies, Kea serves %q", err, kea.applied(), kea.serving())
	}
}

// TestABaseKeaRefusesKeepsTheReservations: Kea refuses an edited base when the
// feed changes. The reservations stay on the last base Kea accepted, except
// one that the edited base refuses or that has expired. Nothing is reported.
// The corrected base is then applied, even for the same reservations.
func TestABaseKeaRefusesKeepsTheReservations(t *testing.T) {
	const edited = `{"Dhcp4":{%s"subnet4":[{"id":1,"subnet":"192.0.2.0/24","user-context":{"fleet-reservation-ranges":["192.0.2.10-192.0.2.12"]}}]}}`
	s, kea, site := newSyncer(t)
	s.Refresh = time.Nanosecond
	ctx := context.Background()
	start := time.Now()
	s.Now = func() time.Time { return start }
	add := func(last string, expires time.Time) bootnet.Reservation {
		return bootnet.Reservation{MAC: "52:54:00:77:01:" + last, Address: "192.0.2." + last, Expires: expires}
	}
	soon, stays, outside := add("10", issuedBase.Add(time.Minute)), add("11", reservation.Expires), add("13", reservation.Expires)
	site.set(t, soon, stays, outside)
	if err := s.Cycle(ctx); err != nil || len(site.reported()) != 1 {
		t.Fatal(err)
	}
	kea.mu.Lock()
	kea.refuse = func(config string) bool { return strings.Contains(config, "synthetic") }
	kea.mu.Unlock()
	os.WriteFile(s.Base, []byte(fmt.Sprintf(edited, `"synthetic":"bad",`)), 0600)
	site.set(t, soon, stays, add("12", reservation.Expires))
	if err := s.Cycle(ctx); err == nil || kea.serving() != "192.0.2.10 192.0.2.11" || len(site.reported()) != 1 {
		t.Fatalf("refused base: Kea serves %q, %d reports, %v", kea.serving(), len(site.reported()), err)
	}
	s.Now = func() time.Time { return start.Add(time.Minute) }
	if err := s.Cycle(ctx); err == nil || kea.serving() != "192.0.2.11" || len(site.reported()) != 1 {
		t.Fatalf("expired under a refused base: Kea serves %q, %d reports, %v", kea.serving(), len(site.reported()), err)
	}
	// The feed now carries exactly what Kea serves. That is reported, and the
	// refused base is not tried again until it changes, but every cycle says
	// that it waits.
	site.set(t, stays)
	applied := kea.applied()
	for range 2 { // the first cycle reports, the second has none due
		if err := s.Cycle(ctx); err == nil || !strings.Contains(err.Error(), "older base configuration") || kea.applied() != applied || len(site.reported()) != 2 {
			t.Fatalf("the same reservations: %v, %d applies, %d reports", err, kea.applied()-applied, len(site.reported()))
		}
	}
	// An edit that cannot be parsed, or no file, corrects nothing and drops
	// nothing.
	os.WriteFile(s.Base, []byte(`{"Dhcp4":`), 0600)
	if err := s.Cycle(ctx); err == nil || kea.applied() != applied || kea.serving() != "192.0.2.11" {
		t.Fatalf("broken base: %v, %d applies, Kea serves %q", err, kea.applied()-applied, kea.serving())
	}
	os.Remove(s.Base)
	if err := s.Cycle(ctx); err == nil || kea.applied() != applied || kea.serving() != "192.0.2.11" {
		t.Fatalf("missing base: %v, %d applies, Kea serves %q", err, kea.applied()-applied, kea.serving())
	}
	os.WriteFile(s.Base, []byte(fmt.Sprintf(edited, `"comment":"corrected",`)), 0600)
	for range 2 {
		if err := s.Cycle(ctx); err != nil || kea.applied() != applied+1 || kea.running["Dhcp4"].(map[string]any)["comment"] != "corrected" || kea.serving() != "192.0.2.11" {
			t.Fatalf("corrected base: %v, %d applies, Kea serves %q", err, kea.applied()-applied, kea.serving())
		}
	}
}

// TestAPassingFailureAtAnExpiryKeepsTheOthers: one failed config-set does not
// drop the reservations that have time left.
func TestAPassingFailureAtAnExpiryKeepsTheOthers(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	other := bootnet.Reservation{MAC: "52:54:00:77:01:0b", Address: "192.0.2.11", Expires: reservation.Expires.Add(time.Hour)}
	site.set(t, reservation, other)
	if err := s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	site.mu.Lock()
	site.down = true
	site.mu.Unlock()
	kea.mu.Lock()
	kea.drop = 1
	kea.mu.Unlock()
	s.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if err := s.Cycle(ctx); err == nil || kea.serving() != other.Address {
		t.Fatalf("Kea serves %q: %v", kea.serving(), err)
	}
}

// TestAKeaThatReturnsNoRevisionIsAppliedAgainAndNotReported: without the
// revision nothing shows what Kea serves.
func TestAKeaThatReturnsNoRevisionIsAppliedAgainAndNotReported(t *testing.T) {
	s, kea, site := newSyncer(t)
	kea.noTag = true
	site.set(t, reservation)
	for applies := 1; applies <= 2; applies++ {
		if err := s.Cycle(context.Background()); err == nil || kea.applied() != applies || kea.serving() != reservation.Address || len(site.reported()) != 0 {
			t.Fatalf("cycle %d: %d applies, Kea serves %q, %d reports, %v", applies, kea.applied(), kea.serving(), len(site.reported()), err)
		}
	}
}

func TestABaseWithItsOwnServerTagIsRefused(t *testing.T) {
	s, kea, site := newSyncer(t)
	os.WriteFile(s.Base, []byte(`{"Dhcp4":{"server-tag":"synthetic","subnet4":[]}}`), 0600)
	if err := s.Cycle(context.Background()); err == nil || !strings.Contains(err.Error(), "server-tag") || kea.applied() != 0 || len(site.reported()) != 0 {
		t.Fatalf("a server-tag of the base configuration was replaced: %v", err)
	}
}

// TestANewSynchronizerWithoutAFeedClearsKea: reservations left by an earlier
// synchronizer have no known expiry, so they go, and nothing is reported.
func TestANewSynchronizerWithoutAFeedClearsKea(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil || kea.serving() != reservation.Address {
		t.Fatal(err)
	}
	site.mu.Lock()
	site.down = true
	site.mu.Unlock()
	restarted := &Syncer{Feed: s.Feed, TokenFile: s.TokenFile, Instance: s.Instance, Socket: s.Socket, Base: s.Base, HTTP: s.HTTP}
	if err := restarted.Cycle(ctx); err == nil || kea.serving() != "" || len(site.reported()) != 1 {
		t.Fatalf("restart without a feed: %v, Kea serves %q, %d reports", err, kea.serving(), len(site.reported()))
	}
}

// TestALostConfigSetAnswerIsNotTakenAsUnchanged: after a config-set without an
// answer, the next feed is applied before it is reported.
func TestALostConfigSetAnswerIsNotTakenAsUnchanged(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	if err := s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	set := func(lose bool) {
		kea.mu.Lock()
		kea.lose = lose
		kea.mu.Unlock()
	}
	set(true)
	// Without a fallback in the same cycle, Kea is left with the reservation.
	feed, _ := bootnet.NewFeed([]bootnet.Reservation{reservation})
	feed.Issued = issuedBase.Add(time.Second)
	if err := s.setEnds(feed, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.apply(feed, ""); err == nil || kea.serving() != reservation.Address {
		t.Fatalf("lost answer: %v, Kea serves %q", err, kea.serving())
	}
	set(false)
	s.Refresh = time.Nanosecond
	if err := s.Cycle(ctx); err != nil || kea.serving() != "" || len(site.reported()) != 2 {
		t.Fatalf("Kea serves %q when the withdrawal is reported: %v", kea.serving(), err)
	}
}

// TestARefusedFeedStillLetsTheLastOneExpire: a feed the base configuration
// refuses does not keep an expired reservation in Kea.
func TestARefusedFeedStillLetsTheLastOneExpire(t *testing.T) {
	s, kea, site := newSyncer(t)
	ctx := context.Background()
	site.set(t, reservation)
	if err := s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	site.set(t, bootnet.Reservation{MAC: "52:54:00:77:01:0b", Address: "192.0.2.99", Expires: reservation.Expires.Add(time.Hour)})
	if err := s.Cycle(ctx); err == nil || kea.serving() != reservation.Address {
		t.Fatalf("refused feed: %v, Kea serves %q", err, kea.serving())
	}
	s.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if err := s.Cycle(ctx); err == nil || kea.serving() != "" || len(site.reported()) != 1 {
		t.Fatalf("expired under a refused feed: %v, Kea serves %q", err, kea.serving())
	}
}

// TestAnExpiryIsAppliedOverAChangedBase: the base configuration changes while
// the feed is unreachable. At the first expiry the expired reservation goes
// whatever became of the base. A survivor stays unless the new base refuses it,
// if need be on the last base Kea accepted.
func TestAnExpiryIsAppliedOverAChangedBase(t *testing.T) {
	const usable = `{"Dhcp4":{"subnet4":[{"id":1,"subnet":"192.0.2.0/24","user-context":{"fleet-reservation-ranges":[%s]}%s}]}}`
	for name, c := range map[string]struct {
		base, serving string
		keaRefuses    string
	}{
		"both still allowed":           {fmt.Sprintf(usable, `"192.0.2.10-192.0.2.12"`, ""), "192.0.2.11 192.0.2.12", ""},
		"one outside a narrowed range": {fmt.Sprintf(usable, `"192.0.2.10-192.0.2.11"`, ""), "192.0.2.11", ""},
		"one now a fixed host":         {fmt.Sprintf(usable, `"192.0.2.10-192.0.2.12"`, `,"option-data":[{"name":"routers","data":"192.0.2.12"}]`), "192.0.2.11", ""},
		"broken range":                 {fmt.Sprintf(usable, `"192.0.2.10"`, ""), "", ""},
		"broken JSON":                  {`{"Dhcp4":`, "192.0.2.11 192.0.2.12", ""},
		"missing file":                 {"", "192.0.2.11 192.0.2.12", ""},
		"Kea refuses the survivors":    {fmt.Sprintf(usable, `"192.0.2.10-192.0.2.12"`, ""), "", "192.0.2.11"},
		"Kea refuses the new base":     {fmt.Sprintf(usable, `"192.0.2.10-192.0.2.12"`, `,"synthetic":"bad"`), "192.0.2.11 192.0.2.12", "synthetic"},
	} {
		t.Run(name, func(t *testing.T) {
			s, kea, site := newSyncer(t)
			ctx := context.Background()
			later := reservation.Expires.Add(time.Hour)
			site.set(t, reservation,
				bootnet.Reservation{MAC: "52:54:00:77:01:0b", Address: "192.0.2.11", Expires: later},
				bootnet.Reservation{MAC: "52:54:00:77:01:0c", Address: "192.0.2.12", Expires: later})
			if err := s.Cycle(ctx); err != nil || kea.serving() != "192.0.2.10 192.0.2.11 192.0.2.12" {
				t.Fatalf("not applied: %v", err)
			}
			os.Remove(s.Base)
			if c.base != "" {
				os.WriteFile(s.Base, []byte(c.base), 0600)
			}
			site.mu.Lock()
			site.down = true
			site.mu.Unlock()
			if c.keaRefuses != "" {
				kea.mu.Lock()
				kea.refuse = func(config string) bool { return strings.Contains(config, c.keaRefuses) }
				kea.mu.Unlock()
			}
			s.Now = func() time.Time { return time.Now().Add(time.Hour) }
			if err := s.Cycle(ctx); err == nil || kea.serving() != c.serving || len(site.reported()) != 1 {
				t.Fatalf("Kea serves %q, want %q; %d reports; %v", kea.serving(), c.serving, len(site.reported()), err)
			}
		})
	}
}

func TestAReservationMustBeFreeInADeclaredRange(t *testing.T) {
	const ranges = `"user-context":{"fleet-reservation-ranges":["192.0.2.10 - 192.0.2.19","192.0.2.30-192.0.2.39"]}`
	for name, c := range map[string]struct{ base, address, want string }{
		"in the first range":    {`{"subnet":"192.0.2.0/24",` + ranges + `}`, "192.0.2.19", ""},
		"in the second range":   {`{"subnet":"192.0.2.0/24",` + ranges + `}`, "192.0.2.30", ""},
		"between the ranges":    {`{"subnet":"192.0.2.0/24",` + ranges + `}`, "192.0.2.20", "outside"},
		"no declaration":        {`{"subnet":"192.0.2.0/24"}`, "192.0.2.10", "accepts no reservation"},
		"Kea pool only":         {`{"subnet":"192.0.2.0/24","pools":[{"pool":"192.0.2.10-192.0.2.19"}]}`, "192.0.2.10", "accepts no reservation"},
		"unreadable range":      {`{"subnet":"192.0.2.0/24","user-context":{"fleet-reservation-ranges":["192.0.2.0/24"]}}`, "192.0.2.10", "is not an IPv4 range"},
		"network address":       {`{"subnet":"192.0.2.0/24","user-context":{"fleet-reservation-ranges":["192.0.2.0-192.0.2.255"]}}`, "192.0.2.0", "network or broadcast"},
		"broadcast address":     {`{"subnet":"192.0.2.0/25","user-context":{"fleet-reservation-ranges":["192.0.2.0-192.0.2.255"]}}`, "192.0.2.127", "network or broadcast"},
		"last host address":     {`{"subnet":"192.0.2.0/25","user-context":{"fleet-reservation-ranges":["192.0.2.0-192.0.2.255"]}}`, "192.0.2.126", ""},
		"point to point":        {`{"subnet":"192.0.2.10/31","user-context":{"fleet-reservation-ranges":["192.0.2.10-192.0.2.11"]}}`, "192.0.2.11", ""},
		"fixed host":            {`{"subnet":"192.0.2.0/24",` + ranges + `,"reservations":[{"hw-address":"52:54:00:77:01:ff","ip-address":"192.0.2.10"}]}`, "192.0.2.10", "fixed host"},
		"gateway":               {`{"subnet":"192.0.2.0/24",` + ranges + `,"option-data":[{"name":"routers","data":"192.0.2.1, 192.0.2.10"}]}`, "192.0.2.10", "gateway"},
		"gateway by code":       {`{"subnet":"192.0.2.0/24",` + ranges + `,"option-data":[{"code":3,"data":"192.0.2.10"}]}`, "192.0.2.10", "gateway"},
		"unreadable gateway":    {`{"subnet":"192.0.2.0/24",` + ranges + `,"option-data":[{"name":"routers","csv-format":false,"data":"C000020A"}]}`, "192.0.2.10", "cannot read"},
		"relay":                 {`{"subnet":"192.0.2.0/24",` + ranges + `,"relay":{"ip-addresses":["192.0.2.10"]}}`, "192.0.2.10", "relay"},
		"boot server":           {`{"subnet":"192.0.2.0/24",` + ranges + `,"next-server":"192.0.2.10"}`, "192.0.2.10", "a server"},
		"server identifier":     {`{"subnet":"192.0.2.0/24",` + ranges + `,"option-data":[{"name":"dhcp-server-identifier","data":"192.0.2.10"}]}`, "192.0.2.10", "this server"},
		"address Kea listens":   {`{"subnet":"192.0.2.0/24",` + ranges + `}],"interfaces-config":{"interfaces":["eth0/192.0.2.10"]},"option-data":[{"name":"domain-name","data":"example.test"}`, "192.0.2.10", "this server"},
		"own interface address": {`{"subnet":"127.0.0.0/8","user-context":{"fleet-reservation-ranges":["127.0.0.1-127.0.0.9"]}}`, "127.0.0.1", "this server"},
	} {
		t.Run(name, func(t *testing.T) {
			s, kea, site := newSyncer(t)
			os.WriteFile(s.Base, []byte(`{"Dhcp4":{"subnet4":[`+c.base+`]}}`), 0600)
			site.set(t, bootnet.Reservation{MAC: reservation.MAC, Address: c.address, Expires: reservation.Expires})
			err := s.Cycle(context.Background())
			if c.want == "" {
				if err != nil || kea.serving() != c.address || len(site.reported()) != 1 {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || len(site.reported()) != 0 || strings.Contains(kea.serving(), c.address) && name != "fixed host" {
				t.Fatalf("error %v, want one with %q; Kea serves %q", err, c.want, kea.serving())
			}
		})
	}
}

// TestAChangedTokenFileIsUsedWithoutARestart: the next cycle uses it.
func TestAChangedTokenFileIsUsedWithoutARestart(t *testing.T) {
	s, _, site := newSyncer(t)
	os.WriteFile(s.TokenFile, []byte("wrong-token-wrong-token-wrong-token-0000"), 0600)
	if err := s.Cycle(context.Background()); err == nil {
		t.Fatal("the site accepted another token")
	}
	os.WriteFile(s.TokenFile, []byte(token+"\n"), 0600)
	if err := s.Cycle(context.Background()); err != nil || len(site.reported()) != 1 {
		t.Fatalf("the changed token was not used: %v", err)
	}
}
