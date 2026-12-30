package redfish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

// MaxInventoryDrives bounds a System's drives and its RAID volumes. Unlike the
// other bounds, storage is never truncated: a System that reports more fails
// the whole inventory, so a partial drive list can never look complete.
const MaxInventoryDrives = 32

// Inventory bounds. A BMC that reports more is read only up to these limits.
const (
	maxInventoryMembers    = 16
	maxInventoryInterfaces = 32
	maxInventoryStorage    = 8
	maxCollectionPages     = 8
)

// Inventory is a read-only observation of what a BMC reports about itself and
// the Systems it manages.
type Inventory struct {
	Managers []Manager
	Systems  []InventorySystem
	Unread   []UnreadDocument
}

type UnreadDocument struct {
	Section string
	Storage bool
	Err     error
}

const (
	KindManager = "Manager"
	KindSystem  = "ComputerSystem"
)

// Manager is one Redfish Manager: the BMC itself.
type Manager struct {
	ID                string
	Model             string
	FirmwareVersion   string
	NetworkInterfaces []NetworkInterface
}

// InventorySystem is one ComputerSystem's identity and observed power state.
type InventorySystem struct {
	ID           string
	UUID         string
	Manufacturer string
	Model        string
	SerialNumber string
	SKU          string
	PowerState   string
	// BootOverride is the System's boot source override, or nil when it
	// reports none.
	BootOverride *BootOverride
	// NetworkInterfaces are the System's EthernetInterfaces.
	NetworkInterfaces []NetworkInterface
	// ResetTypes are the ComputerSystem.Reset types the System advertises.
	// Discovery reads them and never invokes the action.
	ResetTypes []string
	// ResetTypesAdvertised reports whether the System advertised a list of
	// reset types, which may be empty.
	ResetTypesAdvertised bool
	// ResetTypesUnread is why the reset types could not be read, with
	// ResetTypes nil. The rest of the System is still read.
	ResetTypesUnread error
	// Drives are the System's Storage drives or, when its Storage links
	// none, the drives its Chassis list. StorageReported is false when the
	// System links no Storage collection, or when its Storage lists no drive
	// and no Chassis lists a Drives collection.
	Drives          []Drive
	StorageReported bool
	// Processors is the System's ProcessorSummary, nil when the BMC reports
	// none or reports it off-schema.
	Processors *ProcessorSummary
	// MemoryGiB is the System's MemorySummary.TotalSystemMemoryGiB, nil when
	// the BMC reports none or reports it off-schema.
	MemoryGiB *float64
}

// ProcessorSummary is a System's Redfish ProcessorSummary. A count the BMC
// omits is nil, so a reader can tell unknown from zero.
type ProcessorSummary struct {
	Model                 string
	Count                 *int
	CoreCount             *int
	LogicalProcessorCount *int
}

// Drive is one Redfish Drive under a System's Storage or its Chassis.
type Drive struct {
	ID               string
	SerialNumber     string
	Model            string
	Revision         string
	Protocol         string
	MediaType        string
	CapacityBytes    int64
	EncryptionStatus string
	// InVolume means a Volume with a RAID type links the drive.
	InVolume bool
	Absent   bool
	// BehindRAIDController means discovery reads the drive as hidden from
	// the host: a Storage whose controller reports a RAID type it supports,
	// or that offers an OEM CreateVolume action under itself, and that holds
	// no volume, lists it under a HA-RAID storage enclosure, the layout Fleet
	// erases through the BMC. The controller's passthrough mode is not read.
	// A drive at any other path, or under a controller with a volume, is one
	// the host addresses.
	BehindRAIDController bool
}

// NetworkInterface is one Redfish EthernetInterface.
type NetworkInterface struct {
	ID         string
	MACAddress string
	LinkStatus string
	SpeedMbps  int64
}

type readFailure struct {
	stage    string
	kind     string
	resource string
	err      error
}

func (failure readFailure) Error() string { return failure.stage + ": " + failure.err.Error() }
func (failure readFailure) Unwrap() error { return failure.err }

func readAt(stage string, err error) error {
	if err == nil {
		return nil
	}
	return readFailure{stage: stage, err: err}
}

func ReadResource(err error) string {
	var failure readFailure
	if errors.As(err, &failure) {
		return failure.resource
	}
	return ""
}

func ReadKind(err error) string {
	var failure readFailure
	if errors.As(err, &failure) {
		return failure.kind
	}
	return ""
}

func memberName(path string) string {
	name := path[strings.LastIndex(path, "/")+1:]
	if name == "" || len(name) > 63 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._:-") != "" {
		return ""
	}
	return name
}

func resourceName(kind, path string) string {
	if name := memberName(path); name != "" {
		return kind + " " + name
	}
	return kind
}

func omittable(err error) bool {
	var status Status
	if errors.As(err, &status) {
		return status.Code != http.StatusUnauthorized && status.Code != http.StatusForbidden
	}
	return errors.Is(err, ErrMalformed) || errors.Is(err, errTransport)
}

func malformed(err error) bool {
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	return errors.As(err, &syntax) || errors.As(err, &typed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func decodeRaw(raw json.RawMessage, out any, kind, path string) error {
	if len(raw) == 0 || json.Unmarshal(raw, out) == nil {
		return nil
	}
	return readFailure{stage: "member", kind: kind, resource: resourceName(kind, path), err: ErrMalformed}
}

// ReadStage returns a fixed operation label, never a BMC-supplied resource path.
func ReadStage(err error) string {
	var failure readFailure
	if errors.As(err, &failure) {
		return failure.stage
	}
	return ""
}

// Inventory reads the service root, every Manager and every ComputerSystem
// with their EthernetInterfaces. It issues GETs only and never follows an
// action, so it cannot change power, boot or any setting. Documents are
// decoded leniently: only the named properties are read, and a vendor
// property with an off-schema type elsewhere in a document is ignored. A
// failed read of the service root, a collection or a ComputerSystem fails
// the whole observation. A Manager, or a System's EthernetInterfaces or
// storage, that answers an HTTP error other than 401 or 403, or a malformed
// or unreadable document, is left out and named in Unread; storage left out
// is unknown, never partial. The optional reset types are recorded per
// System. HTTP 401, a pin or identity failure always fails the read.
func (c *Client) Inventory(ctx context.Context) (Inventory, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return Inventory{}, readAt("authenticated-root", err)
	}
	var root struct {
		Systems, Managers, Chassis link
	}
	if err := getJSONAt(api, schemas.DefaultServiceRoot, &root, "authenticated-root"); err != nil {
		return Inventory{}, err
	}
	var inv Inventory
	omit := func(section string, err error) bool {
		if ctx.Err() != nil || !omittable(err) {
			return false
		}
		inv.Unread = append(inv.Unread, UnreadDocument{Section: section, Err: err})
		return true
	}
	if root.Managers.ID != "" {
		paths, err := members(api, root.Managers.ID, maxInventoryMembers)
		if err != nil {
			return Inventory{}, err
		}
		for _, p := range paths {
			var doc struct {
				ID                 string `json:"Id"`
				Model              string
				FirmwareVersion    string
				EthernetInterfaces link
			}
			if err := readDoc(api, p, &doc, KindManager); err != nil {
				if omit("", err) {
					continue
				}
				return Inventory{}, err
			}
			nics, err := interfaces(api, p, doc.EthernetInterfaces.ID)
			if err != nil && !omit(section("Manager", doc.ID, "EthernetInterfaces"), err) {
				return Inventory{}, err
			}
			inv.Managers = append(inv.Managers, Manager{ID: doc.ID, Model: doc.Model, FirmwareVersion: doc.FirmwareVersion, NetworkInterfaces: nics})
		}
	}
	if root.Systems.ID != "" {
		paths, err := members(api, root.Systems.ID, maxInventoryMembers)
		if err != nil {
			return Inventory{}, err
		}
		for _, p := range paths {
			var doc struct {
				ID           string `json:"Id"`
				UUID         string
				Manufacturer string
				Model        string
				SerialNumber string
				SKU          string
				PowerState   string
				// Decoded on its own, so an off-schema Boot object cannot
				// fail the rest of the System.
				Boot               json.RawMessage
				EthernetInterfaces json.RawMessage
				Storage            json.RawMessage
				Links              json.RawMessage
				// Decoded on its own below, so an off-schema action
				// annotation cannot fail the rest of the System.
				Actions json.RawMessage
				// Decoded on their own for the same reason.
				ProcessorSummary json.RawMessage
				MemorySummary    json.RawMessage
			}
			if err := readDoc(api, p, &doc, KindSystem); err != nil {
				return Inventory{}, err
			}
			var nicLink link
			err := decodeRaw(doc.EthernetInterfaces, &nicLink, KindSystem, p)
			var nics []NetworkInterface
			if err == nil {
				nics, err = interfaces(api, p, nicLink.ID)
			}
			if err != nil && !omit(section("System", doc.ID, "EthernetInterfaces"), err) {
				return Inventory{}, err
			}
			drives, reported, err := systemDrives(api, p, doc.Storage, doc.Links, root.Chassis.ID)
			if err != nil {
				if !omit(section("System", doc.ID, "storage"), err) {
					return Inventory{}, err
				}
				inv.Unread[len(inv.Unread)-1].Storage = true
				drives, reported = nil, false
			}
			system := InventorySystem{ID: doc.ID, UUID: canonicalUUID(doc.UUID), Manufacturer: doc.Manufacturer,
				Model: doc.Model, SerialNumber: doc.SerialNumber, SKU: doc.SKU, PowerState: doc.PowerState, NetworkInterfaces: nics, Drives: drives, StorageReported: reported,
				Processors: processorSummary(doc.ProcessorSummary), MemoryGiB: memoryGiB(doc.MemorySummary), BootOverride: bootOverride(doc.Boot)}
			if system.ResetTypes, system.ResetTypesAdvertised, system.ResetTypesUnread, err = systemResetTypes(api, p, doc.Actions); err != nil {
				return Inventory{}, err
			}
			inv.Systems = append(inv.Systems, system)
		}
	}
	return inv, nil
}

// BootOverride is a System's BootSourceOverrideEnabled and
// BootSourceOverrideTarget.
type BootOverride struct {
	Enabled string
	Target  string
}

// bootOverride decodes a System's Boot object. An absent or off-schema one,
// or one without BootSourceOverrideEnabled, reports none.
func bootOverride(raw json.RawMessage) *BootOverride {
	var boot struct {
		Enabled string `json:"BootSourceOverrideEnabled"`
		Target  string `json:"BootSourceOverrideTarget"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &boot) != nil || boot.Enabled == "" {
		return nil
	}
	return &BootOverride{Enabled: boot.Enabled, Target: boot.Target}
}

// PowerReading is one power-only read of a System.
type PowerReading struct {
	SystemID     string
	PowerState   string
	BootOverride *BootOverride
}

// PowerRead reads the power state and boot override of the one System whose
// UUID is systemUUID, with GETs only. A BMC that reports no such System, or
// more than one, returns ErrIdentity.
func (c *Client) PowerRead(ctx context.Context, systemUUID string) (PowerReading, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return PowerReading{}, readAt("authenticated-root", err)
	}
	var root struct{ Systems link }
	if err := getJSONAt(api, schemas.DefaultServiceRoot, &root, "authenticated-root"); err != nil {
		return PowerReading{}, err
	}
	if root.Systems.ID == "" {
		return PowerReading{}, fmt.Errorf("%w: the BMC lists no Systems", ErrIdentity)
	}
	paths, err := members(api, root.Systems.ID, maxInventoryMembers)
	if err != nil {
		return PowerReading{}, err
	}
	var found []PowerReading
	for _, p := range paths {
		var doc struct {
			ID         string `json:"Id"`
			UUID       string
			PowerState string
			Boot       json.RawMessage
		}
		if err := readDoc(api, p, &doc, KindSystem); err != nil {
			return PowerReading{}, err
		}
		if canonicalUUID(doc.UUID) != "" && strings.EqualFold(canonicalUUID(doc.UUID), systemUUID) {
			found = append(found, PowerReading{SystemID: doc.ID, PowerState: doc.PowerState, BootOverride: bootOverride(doc.Boot)})
		}
	}
	if len(found) != 1 {
		return PowerReading{}, fmt.Errorf("%w: %d Systems carry the recorded UUID", ErrIdentity, len(found))
	}
	return found[0], nil
}

func section(kind, id, part string) string {
	if name := memberName(id); name != "" {
		return kind + " " + name + " " + part
	}
	return kind + " " + part
}

func systemDrives(api *gofish.APIClient, system string, storageLink, links json.RawMessage, chassis string) ([]Drive, bool, error) {
	var storage link
	if err := decodeRaw(storageLink, &storage, KindSystem, system); err != nil {
		return nil, false, err
	}
	drives, err := storageDrives(api, system, storage.ID)
	if err != nil {
		return nil, false, err
	}
	if storage.ID == "" || len(drives) != 0 {
		return drives, storage.ID != "", nil
	}
	var linked struct{ Chassis []link }
	if err := decodeRaw(links, &linked, KindSystem, system); err != nil {
		return nil, false, err
	}
	return chassisDrives(api, system, linked.Chassis, chassis)
}

type link struct {
	ID string `json:"@odata.id"`
}

func getJSON(api *gofish.APIClient, path string, out any) error {
	return getJSONAt(api, path, out, "member")
}

func getJSONAt(api *gofish.APIClient, path string, out any, stage string) error {
	return getDocument(api, path, out, stage, "", false)
}

func readDoc(api *gofish.APIClient, path string, out any, kind string) error {
	return getDocument(api, path, out, "member", kind, true)
}

func getDocument(api *gofish.APIClient, path string, out any, stage, kind string, strict bool) error {
	if _, err := cleanPath(path); err != nil {
		return err
	}
	resp, err := api.Get(path)
	if err == nil {
		if err = json.NewDecoder(resp.Body).Decode(out); strict && malformed(err) {
			err = ErrMalformed
		}
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if !errors.Is(err, ErrMalformed) {
		err = classify(err)
	}
	if err == nil {
		return nil
	}
	failure := readFailure{stage: stage, kind: kind, err: err}
	if kind != "" {
		failure.resource = resourceName(kind, path)
	}
	return failure
}

// members returns up to limit member paths of a collection, following
// Members@odata.nextLink pages. Every member must sit under the collection.
// Discovery reads only up to its bounds.
func members(api *gofish.APIClient, collection string, limit int) ([]string, error) {
	out, _, err := walkMembers(api, collection, limit, maxCollectionPages)
	return out, err
}

// errOutsideCollection is a collection that links outside itself.
var errOutsideCollection = errors.New("redfish: collection link outside the collection")

// walkMembers reads at most pages pages and keeps at most limit members. more
// reports whether the collection has members or pages past those bounds.
func walkMembers(api *gofish.APIClient, collection string, limit, pages int) ([]string, bool, error) {
	out, more, err := readableMembers(api, collection, limit, pages)
	if err != nil {
		return nil, false, err
	}
	return out, more, nil
}

// readableMembers is walkMembers, but an error comes with the members it
// could read, those after a link outside the collection included.
func readableMembers(api *gofish.APIClient, collection string, limit, pages int) (out []string, more bool, err error) {
	base, err := cleanPath(collection)
	if err != nil {
		return nil, false, err
	}
	var outside error
	next := base
	for page := 0; next != ""; page++ {
		if page >= pages || len(out) >= limit {
			return out, true, outside
		}
		var doc struct {
			Members  []link
			NextLink string `json:"Members@odata.nextLink"`
		}
		path, query, _ := strings.Cut(next, "?")
		if _, err := cleanPath(path); err != nil || (path != base && !strings.HasPrefix(path, base+"/")) {
			return out, false, errOutsideCollection
		}
		if query != "" {
			path += "?" + query
		}
		resp, err := api.Get(path)
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&doc)
		}
		schemas.DeferredCleanupHTTPResponse(resp)
		if err != nil {
			if outside != nil {
				return out, false, outside
			}
			return out, false, readFailure{stage: "collection", kind: "collection", resource: collectionName(base), err: classify(err)}
		}
		for _, m := range doc.Members {
			p, err := cleanPath(m.ID)
			if err != nil || !strings.HasPrefix(p, base+"/") {
				outside = errOutsideCollection
				continue
			}
			if len(out) < limit {
				out = append(out, p)
			} else {
				more = true
			}
		}
		next = doc.NextLink
	}
	return out, more, outside
}

// interfaces reads an EthernetInterfaces collection that must belong to
// owner, up to discovery's bounds.
func interfaces(api *gofish.APIClient, owner, collection string) ([]NetworkInterface, error) {
	return interfacesFrom(api, owner, collection, func(api *gofish.APIClient, collection string) ([]string, error) {
		return members(api, collection, maxInventoryInterfaces)
	})
}

// interfacesFrom reads the interfaces at the member paths list returns.
func interfacesFrom(api *gofish.APIClient, owner, collection string, list func(*gofish.APIClient, string) ([]string, error)) ([]NetworkInterface, error) {
	if collection == "" {
		return nil, nil
	}
	if p, err := cleanPath(collection); err != nil || !strings.HasPrefix(p, owner+"/") {
		return nil, errors.New("redfish: EthernetInterfaces outside its owner")
	}
	paths, err := list(api, collection)
	if err != nil {
		return nil, err
	}
	var out []NetworkInterface
	for _, p := range paths {
		var doc struct {
			ID                   string `json:"Id"`
			MACAddress           string
			PermanentMACAddress  string
			LinkStatus           string
			SpeedMbps            *json.Number
			InterfaceEnabledFlag *bool `json:"InterfaceEnabled"`
		}
		if err := getDocument(api, p, &doc, "member", "EthernetInterface", false); err != nil {
			return nil, err
		}
		mac := canonicalMAC(doc.PermanentMACAddress)
		if mac == "" {
			mac = canonicalMAC(doc.MACAddress)
		}
		nic := NetworkInterface{ID: doc.ID, MACAddress: mac, LinkStatus: doc.LinkStatus}
		if doc.SpeedMbps != nil {
			if v, err := doc.SpeedMbps.Int64(); err == nil && v >= 0 {
				nic.SpeedMbps = v
			}
		}
		out = append(out, nic)
	}
	return out, nil
}

// storageDrives reads every Drive of every Storage in a collection that must
// belong to owner, then marks drives that a RAID Volume links. Volumes are read
// after every drive, because a Volume can link a drive under another Storage.
// A drive linked from two Storage resources is read once. A drive must sit
// under the System or under a Chassis its Storage names as an enclosure, as
// some BMCs, Supermicro's among them, place a Storage's drives. The enclosure
// must link back to the System. Its ID is its
// path under the System, or under the service root for an enclosure's drive,
// which is unique and the form a Chassis drive takes; a document Id is not. Any
// storage beyond the bounds fails the read rather than being dropped.
func storageDrives(api *gofish.APIClient, owner, collection string) ([]Drive, error) {
	if collection == "" {
		return nil, nil
	}
	if p, err := cleanPath(collection); err != nil || !strings.HasPrefix(p, owner+"/") {
		return nil, errors.New("redfish: Storage outside its owner")
	}
	storages, err := exactMembers(api, collection, maxInventoryStorage)
	if err != nil {
		return nil, err
	}
	out := []Drive{}
	index := map[string]int{}
	held := map[string]bool{}
	var volumes []string
	for _, storage := range storages {
		var doc struct {
			Drives  []link
			Volumes link
			Links   struct{ Enclosures []link }
			// Decoded on their own, so an off-schema controller list fails
			// nothing: it reads as no RAID controller.
			StorageControllers json.RawMessage
			Controllers        json.RawMessage
			Actions            json.RawMessage
		}
		if err := readDoc(api, storage, &doc, "Storage"); err != nil {
			return nil, err
		}
		// The RAID answer decides only how a drive Fleet erases through the
		// BMC is marked, so a Storage that lists none does not depend on its
		// controllers being readable. One that lists any fails on that read.
		raid := false
		if listsSecureErasable(doc.Drives) {
			if raid, err = raidController(api, storage, doc.StorageControllers, doc.Controllers); err != nil {
				return nil, err
			}
			raid = raid || createsVolumes(storage, doc.Volumes, doc.Actions)
		}
		var members []string
		if doc.Volumes.ID != "" {
			if p, err := cleanPath(doc.Volumes.ID); err != nil || !strings.HasPrefix(p, storage+"/") {
				return nil, errors.New("redfish: Volumes outside its Storage")
			}
			if members, err = exactMembers(api, doc.Volumes.ID, MaxInventoryDrives); err != nil {
				return nil, err
			}
			volumes = append(volumes, members...)
		}
		// A RAID controller with no volume shows the host nothing, so the
		// drives it lists are hidden. Fleet says so only for the layout it
		// knows: a drive under a HA-RAID storage enclosure, the drives it
		// erases through the BMC. A controller in passthrough, or with a
		// volume, or a drive anywhere else, leaves the drive one the host
		// addresses, which the installer erases or refuses as before.
		hides := raid && len(members) == 0
		for _, d := range doc.Drives {
			p, err := cleanPath(d.ID)
			if err != nil {
				return nil, errors.New("redfish: Drive outside its System")
			}
			hidden := hides && SecureErasable(p)
			id, ok := strings.CutPrefix(p, owner+"/")
			if !ok {
				if err := enclosed(api, owner, doc.Links.Enclosures, p, held); err != nil {
					return nil, err
				}
				id = strings.TrimPrefix(p, "/redfish/v1/")
			}
			if i, seen := index[p]; seen {
				out[i].BehindRAIDController = out[i].BehindRAIDController || hidden
				continue
			}
			if len(out) == MaxInventoryDrives {
				return nil, errors.New("redfish: the System reports more drives than Fleet reads")
			}
			found, err := readDrive(api, p, id)
			if err != nil {
				return nil, err
			}
			found.BehindRAIDController = hidden
			index[p] = len(out)
			out = append(out, found)
		}
	}
	for _, v := range volumes {
		var volume struct {
			RAIDType string
			Links    struct{ Drives []link }
		}
		if err := readDoc(api, v, &volume, "Volume"); err != nil {
			return nil, err
		}
		if volume.RAIDType == "" || volume.RAIDType == "None" {
			continue
		}
		for _, d := range volume.Links.Drives {
			p, err := cleanPath(d.ID)
			if err != nil {
				return nil, errors.New("redfish: a Volume links an invalid Drive")
			}
			if i, ok := index[p]; ok {
				out[i].InVolume = true
			}
		}
	}
	return out, nil
}

// raidController reports whether a Storage's controllers build RAID volumes:
// one of them lists a supported RAID type other than None, inline in
// StorageControllers or, when the Storage lists none inline, in its
// Controllers collection, which must sit under the Storage. A controller
// list that does not decode reads as none, so the drive is planned as one the
// host addresses and the installer refuses it if the host cannot find it.
func raidController(api *gofish.APIClient, storage string, inline, collection json.RawMessage) (bool, error) {
	var controllers []struct{ SupportedRAIDTypes []string }
	if json.Unmarshal(inline, &controllers) == nil && len(controllers) > 0 {
		return slices.ContainsFunc(controllers, func(c struct{ SupportedRAIDTypes []string }) bool { return buildsRAID(c.SupportedRAIDTypes) }), nil
	}
	var linked link
	if json.Unmarshal(collection, &linked) != nil || linked.ID == "" {
		return false, nil
	}
	if p, err := cleanPath(linked.ID); err != nil || !strings.HasPrefix(p, storage+"/") {
		return false, errors.New("redfish: Controllers outside its Storage")
	}
	members, err := exactMembers(api, linked.ID, maxInventoryStorage)
	if err != nil {
		return false, err
	}
	for _, member := range members {
		var controller struct{ SupportedRAIDTypes json.RawMessage }
		if err := readDoc(api, member, &controller, "StorageController"); err != nil {
			return false, err
		}
		var types []string
		if json.Unmarshal(controller.SupportedRAIDTypes, &types) == nil && buildsRAID(types) {
			return true, nil
		}
	}
	return false, nil
}

// createsVolumes reports whether a Storage offers an action that creates a
// RAID volume, targeted under the Storage itself: the standard
// Volume collection's create is not an action, so this reads the OEM actions
// a BMC adds, such as Supermicro's SmcStorage.CreateVolume. A Supermicro
// HA-RAID controller lists no SupportedRAIDTypes and offers only this action.
// A Storage with no Volumes collection, or Actions that do not decode, reads
// as none.
func createsVolumes(storage string, volumes link, actions json.RawMessage) bool {
	if volumes.ID == "" {
		return false
	}
	var doc struct {
		Oem map[string]json.RawMessage
	}
	if json.Unmarshal(actions, &doc) != nil {
		return false
	}
	for name, raw := range doc.Oem {
		if !strings.HasSuffix(name, ".CreateVolume") {
			continue
		}
		var action struct {
			Target string `json:"target"`
		}
		if json.Unmarshal(raw, &action) != nil {
			continue
		}
		if p, err := cleanPath(action.Target); err == nil && strings.HasPrefix(p, storage+"/") {
			return true
		}
	}
	return false
}

func buildsRAID(types []string) bool {
	return slices.ContainsFunc(types, func(t string) bool { return t != "" && t != "None" })
}

// enclosed checks that drive sits under one of the Chassis a Storage names
// in Links.Enclosures, and that the Chassis links back to owner, so a shared
// enclosure or another node's adds no drive to this System. Only the
// enclosure that holds the drive is read, once for the System, and held
// caches whether it links back. The other enclosures a Storage names are
// not read.
func enclosed(api *gofish.APIClient, owner string, linked []link, drive string, held map[string]bool) error {
	if len(linked) > maxInventoryStorage {
		return errors.New("redfish: a Storage names more enclosures than Fleet reads")
	}
	for _, e := range linked {
		p, err := cleanPath(e.ID)
		name := strings.TrimPrefix(p, "/redfish/v1/Chassis/")
		if err != nil || name == p || name == "" || strings.Contains(name, "/") || !strings.HasPrefix(drive, p+"/") {
			continue
		}
		ok, seen := held[p]
		if !seen {
			var doc struct {
				Links struct{ ComputerSystems []link }
			}
			if err := readDoc(api, p, &doc, "Chassis"); err != nil {
				return err
			}
			ok = slices.ContainsFunc(doc.Links.ComputerSystems, func(s link) bool {
				q, err := cleanPath(s.ID)
				return err == nil && q == owner
			})
			held[p] = ok
		}
		if !ok {
			return errors.New("redfish: a Storage names an enclosure that does not hold its System")
		}
		return nil
	}
	return errors.New("redfish: Drive outside its System")
}

// readDrive reads one Drive and records it under id.
func readDrive(api *gofish.APIClient, path, id string) (found Drive, err error) {
	var drive struct {
		SerialNumber     string
		Model            string
		Revision         string
		Protocol         string
		MediaType        string
		CapacityBytes    *json.Number
		EncryptionStatus string
		Status           struct{ State string }
	}
	if err := readDoc(api, path, &drive, "Drive"); err != nil {
		return Drive{}, err
	}
	found = Drive{ID: id, SerialNumber: strings.TrimSpace(drive.SerialNumber), Model: strings.TrimSpace(drive.Model), Revision: strings.TrimSpace(drive.Revision),
		Protocol: drive.Protocol, MediaType: drive.MediaType, EncryptionStatus: drive.EncryptionStatus, Absent: drive.Status.State == "Absent"}
	if drive.CapacityBytes != nil {
		if v, err := drive.CapacityBytes.Int64(); err == nil && v > 0 {
			found.CapacityBytes = v
		}
	}
	return found, nil
}

// chassisDrives reads the Drives collection of each Chassis that holds a
// System, for a BMC whose Storage resources link none of the drives it lists
// under the Chassis. The Chassis are those the System links or, when it links
// none, those whose ComputerSystems link names it. A drive's ID is its path
// under the service root, so it cannot collide with a Storage drive's ID. A
// drive two Chassis list is read once, and an absent bay is skipped. As with
// Storage, any read past the bounds fails rather than being dropped.
func chassisDrives(api *gofish.APIClient, system string, linked []link, collection string) (out []Drive, listed bool, err error) {
	paths, listed, err := chassisDrivePaths(api, system, linked, collection)
	if err != nil {
		return nil, false, err
	}
	out = []Drive{}
	for _, p := range paths {
		found, err := readDrive(api, p, strings.TrimPrefix(p, "/redfish/v1/"))
		if err != nil {
			return nil, false, err
		}
		if found.Absent {
			continue
		}
		if len(out) == MaxInventoryDrives {
			return nil, false, errors.New("redfish: the System reports more drives than Fleet reads")
		}
		out = append(out, found)
	}
	return out, listed, nil
}

func chassisDrivePaths(api *gofish.APIClient, system string, linked []link, collection string) (out []string, listed bool, err error) {
	chassis, err := systemChassis(api, system, linked, collection)
	if err != nil {
		return nil, false, err
	}
	for _, c := range chassis {
		var doc struct{ Drives link }
		if err := readDoc(api, c, &doc, "Chassis"); err != nil {
			return nil, false, err
		}
		if doc.Drives.ID == "" {
			continue
		}
		listed = true
		if p, err := cleanPath(doc.Drives.ID); err != nil || !strings.HasPrefix(p, c+"/") {
			return nil, false, errors.New("redfish: Drives outside its Chassis")
		}
		paths, err := exactMembers(api, doc.Drives.ID, MaxInventoryDrives)
		if err != nil {
			return nil, false, err
		}
		for _, p := range paths {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out, listed, nil
}

// systemChassis returns the Chassis paths a System links or, when it links
// none, the members of the Chassis collection that link back to it.
func systemChassis(api *gofish.APIClient, system string, linked []link, collection string) ([]string, error) {
	if len(linked) > maxInventoryStorage {
		return nil, errors.New("redfish: the System links more Chassis than Fleet reads")
	}
	var out []string
	for _, c := range linked {
		p, err := cleanPath(c.ID)
		if err != nil || !strings.HasPrefix(p, "/redfish/v1/Chassis/") {
			return nil, errors.New("redfish: a System links an invalid Chassis")
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) != 0 || collection == "" {
		return out, nil
	}
	if p, err := cleanPath(collection); err != nil || p != "/redfish/v1/Chassis" {
		return nil, errors.New("redfish: the Chassis collection is outside the service root")
	}
	members, err := exactMembers(api, collection, maxInventoryMembers)
	if err != nil {
		return nil, err
	}
	for _, c := range members {
		var doc struct {
			Links struct{ ComputerSystems []link }
		}
		if err := readDoc(api, c, &doc, "Chassis"); err != nil {
			return nil, err
		}
		for _, s := range doc.Links.ComputerSystems {
			if p, err := cleanPath(s.ID); err == nil && p == system {
				out = append(out, c)
				break
			}
		}
	}
	return out, nil
}

// exactMembers is members that fails, instead of truncating, when the
// collection holds members it did not read.
func exactMembers(api *gofish.APIClient, collection string, limit int) ([]string, error) {
	paths, more, err := walkMembers(api, collection, limit, maxCollectionPages)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, errors.New("redfish: a storage collection holds more members than Fleet reads")
	}
	return paths, nil
}

// canonicalMAC returns a 48-bit MAC in lowercase colon form, or "" when the
// value is not one (including the all-zero placeholder some BMCs report).
func canonicalMAC(s string) string {
	hw, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || len(hw) != 6 || hw.String() == "00:00:00:00:00:00" {
		return ""
	}
	return hw.String()
}

// canonicalUUID returns the SMBIOS UUID in lowercase canonical form, or "".
func canonicalUUID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 36 {
		return ""
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return ""
			}
		default:
			if !strings.ContainsRune("0123456789abcdef", r) {
				return ""
			}
		}
	}
	return s
}

func collectionName(path string) string {
	if name := memberName(path); name != "" {
		return name + " collection"
	}
	return "collection"
}

// processorSummary decodes a ProcessorSummary, returning nil when it is
// absent, off-schema, or carries nothing.
func processorSummary(raw json.RawMessage) *ProcessorSummary {
	var doc struct {
		Model                 *string
		Count                 *int
		CoreCount             *int
		LogicalProcessorCount *int
	}
	if len(raw) == 0 || json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	out := &ProcessorSummary{Count: doc.Count, CoreCount: doc.CoreCount, LogicalProcessorCount: doc.LogicalProcessorCount}
	if doc.Model != nil {
		out.Model = *doc.Model
	}
	if out.Model == "" && out.Count == nil && out.CoreCount == nil && out.LogicalProcessorCount == nil {
		return nil
	}
	return out
}

// memoryGiB decodes MemorySummary.TotalSystemMemoryGiB, returning nil when it
// is absent or off-schema.
func memoryGiB(raw json.RawMessage) *float64 {
	var doc struct{ TotalSystemMemoryGiB *float64 }
	if len(raw) == 0 || json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	return doc.TotalSystemMemoryGiB
}
