// Package hostnetwork implements a pure, static host-network compiler. It does
// not allocate addresses, authorize use, persist inputs, or perform effects.
// Callers must obtain evidence from trusted readers and recheck current grants
// and source identities before effects. A compiled document is not authority.
package hostnetwork

const SchemaVersion = "fleet.hostnetwork/v1"

type Ref struct {
	Name string `json:"name"`
}
type LinkRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}
type Identity struct {
	Authority string `json:"authority"`
	Project   string `json:"project"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
	Revision  string `json:"revision"`
}
type Port struct {
	Name         string `json:"name"`
	PermanentMAC string `json:"permanentMAC"`
}
type PhysicalLink struct {
	Name               string `json:"name"`
	InventoryInterface string `json:"inventoryInterface"`
	MTU                int    `json:"mtu"`
}
type Bond struct {
	Name               string   `json:"name"`
	Members            []string `json:"members"`
	StableMAC          string   `json:"stableMAC"`
	MTU                int      `json:"mtu"`
	Mode               string   `json:"mode"`
	LACPRate           string   `json:"lacpRate"`
	TransmitHashPolicy string   `json:"transmitHashPolicy"`
}
type VLAN struct {
	Name      string  `json:"name"`
	Parent    LinkRef `json:"parent"`
	Tag       int     `json:"tag"`
	MTU       int     `json:"mtu"`
	MACPolicy string  `json:"macPolicy"`
}
type AddressPolicy struct {
	Mode     string `json:"mode"`
	ClaimRef *Ref   `json:"claimRef,omitempty"`
}

// The bounded initial compiler supports static-only IPv6. Dynamic policy is
// explicit in the model but rejected until a renderer is qualified for it.
type RAPolicy struct {
	UseRoutes   bool `json:"useRoutes"`
	UseDNS      bool `json:"useDNS"`
	RouteMetric int  `json:"routeMetric"`
}

type IPv6Policy struct {
	RA                   *RAPolicy       `json:"ra,omitempty"`
	Mode                 string          `json:"mode"`
	DHCP                 bool            `json:"dhcp"`
	SLAAC                bool            `json:"slaac"`
	RouterAdvertisements string          `json:"routerAdvertisements"`
	LinkLocal            string          `json:"linkLocal"`
	Addresses            []AddressPolicy `json:"addresses"`
}
type BindingNetwork struct {
	PhysicalNetworkRef Ref            `json:"physicalNetworkRef"`
	IPv4               *AddressPolicy `json:"ipv4,omitempty"`
	IPv6               *IPv6Policy    `json:"ipv6,omitempty"`
}
type Binding struct {
	Name    string          `json:"name"`
	Scope   string          `json:"scope"`
	Link    LinkRef         `json:"link"`
	Network *BindingNetwork `json:"network,omitempty"`
}
type DeviceNetwork struct {
	SchemaVersion string         `json:"schemaVersion"`
	PhysicalLinks []PhysicalLink `json:"physicalLinks"`
	Bonds         []Bond         `json:"bonds"`
	VLANs         []VLAN         `json:"vlans"`
	Bindings      []Binding      `json:"bindings"`
}
type IPAM struct {
	ClassName string            `json:"className"`
	Scope     map[string]string `json:"scope"`
}
type Family struct {
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway,omitempty"`
	IPAM    IPAM   `json:"ipam"`
}
type DNS struct {
	Servers       []string `json:"servers"`
	SearchDomains []string `json:"searchDomains"`
}
type Route struct {
	Destination string `json:"destination"`
	Gateway     string `json:"gateway"`
	OnLink      bool   `json:"onLink"`
	Metric      int    `json:"metric"`
}
type PhysicalNetwork struct {
	Identity Identity `json:"identity"`
	SiteRef  Ref      `json:"siteRef"`
	IPv4     *Family  `json:"ipv4,omitempty"`
	IPv6     *Family  `json:"ipv6,omitempty"`
	DNS      DNS      `json:"dns"`
	Routes   []Route  `json:"routes"`
}

// Assignment contains already-read claim/allocation evidence, not a request to
// allocate. Grant and owner evidence are retained opaque references; their
// authenticity and revocation must be checked by the integration layer.
type Assignment struct {
	Binding            string            `json:"binding"`
	Family             string            `json:"family"`
	Index              int               `json:"index"`
	Claim              Identity          `json:"claim"`
	Allocation         Identity          `json:"allocation"`
	BoundAllocationUID string            `json:"boundAllocationUID"`
	Phase              string            `json:"phase"`
	Ready              bool              `json:"ready"`
	Address            string            `json:"address"`
	NetworkUID         string            `json:"networkUID"`
	ClassName          string            `json:"className"`
	Scope              map[string]string `json:"scope"`
	OwnerUID           string            `json:"ownerUID"`
	GrantRef           string            `json:"grantRef"`
}
type Input struct {
	Device                  Identity          `json:"device"`
	Site                    string            `json:"site"`
	BootInterface           string            `json:"bootInterface"`
	AllocationBootInterface string            `json:"allocationBootInterface"`
	Ports                   []Port            `json:"ports"`
	Network                 DeviceNetwork     `json:"network"`
	Networks                []PhysicalNetwork `json:"networks"`
	Assignments             []Assignment      `json:"assignments"`
	// ExpectedNetworks pins the identities approved by the caller, separately
	// from mutable resources read during resolution.
	ExpectedNetworks []Identity `json:"expectedNetworks"`
}
type ResolvedPhysicalLink struct {
	PhysicalLink
	PermanentMAC string `json:"permanentMAC"`
}
type ResolvedBinding struct {
	Name      string     `json:"name"`
	Link      LinkRef    `json:"link"`
	Addresses []string   `json:"addresses"`
	Routes    []Route    `json:"routes"`
	DNS       DNS        `json:"dns"`
	IPv6      IPv6Policy `json:"ipv6"`
}
type Resolved struct {
	SchemaVersion string                 `json:"schemaVersion"`
	PhysicalLinks []ResolvedPhysicalLink `json:"physicalLinks"`
	Bonds         []Bond                 `json:"bonds"`
	VLANs         []VLAN                 `json:"vlans"`
	Bindings      []ResolvedBinding      `json:"bindings"`
}
type Retained struct {
	SchemaVersion string            `json:"schemaVersion"`
	Device        Identity          `json:"device"`
	BootInterface string            `json:"bootInterface"`
	Networks      []PhysicalNetwork `json:"networks"`
	Assignments   []Assignment      `json:"assignments"`
	Configuration Resolved          `json:"configuration"`
}
