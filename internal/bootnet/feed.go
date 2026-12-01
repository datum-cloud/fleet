// Package bootnet is the boot-reservation contract between a site's boot
// service and the DHCP synchronizer. A reservation maps one boot NIC, as
// Device inventory records it, to the provisioning address IPAM assigned to
// one operation, and exists only while that operation's network boot is
// admitted. The DHCP base configuration supplies each subnet's prefix and
// gateway. The synchronizer reports what each DHCP instance applied; those
// reports are the evidence that a reservation was served and later withdrawn.
package bootnet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"time"
)

// Reservation is one boot NIC's provisioning address: one host address,
// without a prefix length.
type Reservation struct {
	Scope    string    `json:"scope,omitempty"`
	SubnetID uint32    `json:"subnetID,omitempty"`
	Purpose  string    `json:"purpose,omitempty"`
	OwnerUID string    `json:"ownerUID,omitempty"`
	MAC      string    `json:"mac"`
	Address  string    `json:"address"`
	Expires  time.Time `json:"expires"`
}

// Feed is the complete desired reservation set. Revision is derived from the
// reservations, so a report of an applied Feed is self-verifying. Issued is
// when the site's feed server took its clock, in UTC to the second, before it
// read the reservations it served; it is not part of the revision, so the
// same reservations served at different times are the same revision. A feed
// built here, or a report retained before feeds carried it, has the zero
// time.
type Feed struct {
	Version      int           `json:"version,omitempty"`
	BaseRevision string        `json:"baseRevision,omitempty"`
	Revision     string        `json:"revision"`
	Reservations []Reservation `json:"reservations"`
	Issued       time.Time     `json:"issued"`
}

// InstanceHeader names, on a feed request, the DHCP instance fetching it.
const InstanceHeader = "X-Fleet-DHCP-Instance"

// Applied reports that one DHCP instance now serves exactly Feed.
type Applied struct {
	Instance string `json:"instance"`
	Feed     Feed   `json:"feed"`
}

var instanceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// ValidInstance reports whether name can be a DHCP instance name: a
// StatefulSet Pod name or another DNS label-like name.
func ValidInstance(name string) bool { return instanceName.MatchString(name) }

// NormalizeMAC returns the canonical lower-case colon form of a 48-bit MAC.
func NormalizeMAC(v string) (string, bool) {
	hw, err := net.ParseMAC(v)
	if err != nil || len(hw) != 6 {
		return "", false
	}
	return hw.String(), true
}

// HostAddress returns the canonical form of one IP host address, refusing a
// prefix, a zone, and the unspecified address.
func HostAddress(v string) (string, error) {
	address, err := netip.ParseAddr(v)
	if err != nil || address.Zone() != "" || address.IsUnspecified() || address.Is4In6() {
		return "", errors.New("a provisioning address must be one IP host address")
	}
	return address.String(), nil
}

func canonical(r Reservation) (Reservation, error) {
	if r.Scope != "" || r.SubnetID != 0 || r.Purpose != "" || r.OwnerUID != "" {
		return Reservation{}, errors.New("scoped reservations require protocol v2")
	}
	mac, ok := NormalizeMAC(r.MAC)
	if !ok || r.Expires.IsZero() {
		return Reservation{}, errors.New("invalid reservation")
	}
	address, err := HostAddress(r.Address)
	if err != nil {
		return Reservation{}, err
	}
	return Reservation{MAC: mac, Address: address, Expires: r.Expires.UTC().Truncate(time.Second)}, nil
}

func revision(rs []Reservation) string {
	b, _ := json.Marshal(rs)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// NewFeed canonicalizes, orders and checks reservations, and derives the
// revision. A MAC or an address may appear only once.
func NewFeed(rs []Reservation) (Feed, error) {
	out := make([]Reservation, 0, len(rs))
	for _, r := range rs {
		c, err := canonical(r)
		if err != nil {
			return Feed{}, err
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MAC < out[j].MAC })
	addresses := map[string]bool{}
	for i, r := range out {
		if (i > 0 && out[i-1].MAC == r.MAC) || addresses[r.Address] {
			return Feed{}, errors.New("duplicate reservation")
		}
		addresses[r.Address] = true
	}
	return Feed{Revision: revision(out), Reservations: out}, nil
}

// Verify accepts only a feed already in canonical form whose revision
// matches, with Issued in UTC to the second. Issued is outside the revision.
func (f Feed) Verify() error {
	want, err := NewFeed(f.Reservations)
	if f.Version == 2 {
		want, err = NewScopedFeed(f.Reservations, f.BaseRevision)
	}
	if err != nil {
		return err
	}
	want.Issued = f.Issued.UTC().Truncate(time.Second)
	got, _ := json.Marshal(f)
	exact, _ := json.Marshal(want)
	if string(got) != string(exact) {
		return errors.New("feed is not canonical or its revision does not match")
	}
	return nil
}

// Verify checks the instance name and the applied feed.
func (a Applied) Verify() error {
	if !ValidInstance(a.Instance) {
		return errors.New("invalid DHCP instance name")
	}
	return a.Feed.Verify()
}

// Has reports whether the feed serves mac at exactly address.
func (f Feed) Has(mac, address string) bool {
	for _, r := range f.Reservations {
		if r.MAC == mac && r.Address == address {
			return true
		}
	}
	return false
}

// Serves reports whether the feed serves mac at any address, or address to
// any MAC.
func (f Feed) Serves(mac, address string) bool {
	for _, r := range f.Reservations {
		if r.MAC == mac || r.Address == address {
			return true
		}
	}
	return false
}

func NewScopedFeed(reservations []Reservation, baseRevision string) (Feed, error) {
	if decoded, err := hex.DecodeString(baseRevision); err != nil || len(decoded) != sha256.Size || hex.EncodeToString(decoded) != baseRevision {
		return Feed{}, errors.New("scoped feed requires a canonical base configuration digest")
	}
	out := make([]Reservation, 0, len(reservations))
	for _, reservation := range reservations {
		mac, ok := NormalizeMAC(reservation.MAC)
		address, err := netip.ParseAddr(reservation.Address)
		if !ok || err != nil || !address.Is4() || address.IsUnspecified() || !ValidInstance(reservation.Scope) || reservation.SubnetID == 0 || reservation.OwnerUID == "" {
			return Feed{}, errors.New("invalid scoped IPv4 reservation")
		}
		if reservation.Purpose != "boot" && reservation.Purpose != "runtime" || reservation.Purpose == "boot" && reservation.Expires.IsZero() || reservation.Purpose == "runtime" && !reservation.Expires.IsZero() {
			return Feed{}, errors.New("boot reservations need expiry; runtime reservations persist with their owner")
		}
		reservation.MAC, reservation.Address = mac, address.String()
		reservation.Expires = reservation.Expires.UTC().Truncate(time.Second)
		out = append(out, reservation)
	}
	sort.Slice(out, func(left, right int) bool {
		if out[left].Scope != out[right].Scope {
			return out[left].Scope < out[right].Scope
		}
		return out[left].MAC < out[right].MAC
	})
	macs, addresses := map[string]bool{}, map[string]bool{}
	scopes, subnets := map[string]uint32{}, map[uint32]string{}
	for _, reservation := range out {
		macKey, addressKey := reservation.Scope+"/"+reservation.MAC, reservation.Scope+"/"+reservation.Address
		if macs[macKey] || addresses[addressKey] || scopes[reservation.Scope] != 0 && scopes[reservation.Scope] != reservation.SubnetID || subnets[reservation.SubnetID] != "" && subnets[reservation.SubnetID] != reservation.Scope {
			return Feed{}, errors.New("duplicate reservation or inconsistent scope mapping")
		}
		macs[macKey], addresses[addressKey] = true, true
		scopes[reservation.Scope], subnets[reservation.SubnetID] = reservation.SubnetID, reservation.Scope
	}
	feed := Feed{Version: 2, BaseRevision: baseRevision, Reservations: out}
	encoded, _ := json.Marshal(feed)
	digest := sha256.Sum256(encoded)
	feed.Revision = hex.EncodeToString(digest[:])
	return feed, nil
}

func (f Feed) HasScoped(scope, purpose, owner, mac, address string) bool {
	for _, reservation := range f.Reservations {
		if reservation.Scope == scope && reservation.Purpose == purpose && reservation.OwnerUID == owner && reservation.MAC == mac && reservation.Address == address {
			return true
		}
	}
	return false
}

func (f Feed) ServesScope(scope, mac, address string) bool {
	for _, reservation := range f.Reservations {
		if reservation.Scope == scope && (reservation.MAC == mac || reservation.Address == address) {
			return true
		}
	}
	return false
}
