package redfish

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
}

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
}

// NetworkInterface is one Redfish EthernetInterface.
type NetworkInterface struct {
	ID         string
	MACAddress string
	LinkStatus string
	SpeedMbps  int64
}

type readFailure struct {
	stage string
	err   error
}

func (failure readFailure) Error() string { return failure.stage + ": " + failure.err.Error() }
func (failure readFailure) Unwrap() error { return failure.err }

func readAt(stage string, err error) error {
	if err == nil {
		return nil
	}
	return readFailure{stage, err}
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
// property with an off-schema type elsewhere in a document is ignored. Any
// failed read fails the whole observation; nothing partial is returned. The
// optional reset types are the exception: an unreadable reset action is
// recorded per System, and only HTTP 401, a pin or identity failure fails
// the read.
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
			if err := getJSON(api, p, &doc); err != nil {
				return Inventory{}, err
			}
			nics, err := interfaces(api, p, doc.EthernetInterfaces.ID)
			if err != nil {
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
				ID                 string `json:"Id"`
				UUID               string
				Manufacturer       string
				Model              string
				SerialNumber       string
				SKU                string
				PowerState         string
				EthernetInterfaces link
				Storage            link
				Links              struct{ Chassis []link }
				// Decoded on its own below, so an off-schema action
				// annotation cannot fail the rest of the System.
				Actions json.RawMessage
				// Decoded on their own for the same reason.
				ProcessorSummary json.RawMessage
				MemorySummary    json.RawMessage
			}
			if err := getJSON(api, p, &doc); err != nil {
				return Inventory{}, err
			}
			nics, err := interfaces(api, p, doc.EthernetInterfaces.ID)
			if err != nil {
				return Inventory{}, err
			}
			drives, err := storageDrives(api, p, doc.Storage.ID)
			if err != nil {
				return Inventory{}, err
			}
			reported := doc.Storage.ID != ""
			if reported && len(drives) == 0 {
				if drives, reported, err = chassisDrives(api, p, doc.Links.Chassis, root.Chassis.ID); err != nil {
					return Inventory{}, err
				}
			}
			system := InventorySystem{ID: doc.ID, UUID: canonicalUUID(doc.UUID), Manufacturer: doc.Manufacturer,
				Model: doc.Model, SerialNumber: doc.SerialNumber, SKU: doc.SKU, PowerState: doc.PowerState, NetworkInterfaces: nics, Drives: drives, StorageReported: reported,
				Processors: processorSummary(doc.ProcessorSummary), MemoryGiB: memoryGiB(doc.MemorySummary)}
			if system.ResetTypes, system.ResetTypesAdvertised, system.ResetTypesUnread, err = systemResetTypes(api, p, doc.Actions); err != nil {
				return Inventory{}, err
			}
			inv.Systems = append(inv.Systems, system)
		}
	}
	return inv, nil
}

type link struct {
	ID string `json:"@odata.id"`
}

func getJSON(api *gofish.APIClient, path string, out any) error {
	return getJSONAt(api, path, out, "member")
}

func getJSONAt(api *gofish.APIClient, path string, out any, stage string) error {
	if _, err := cleanPath(path); err != nil {
		return err
	}
	resp, err := api.Get(path)
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(out)
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	return readAt(stage, classify(err))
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
func walkMembers(api *gofish.APIClient, collection string, limit, pages int) (out []string, more bool, err error) {
	base, err := cleanPath(collection)
	if err != nil {
		return nil, false, err
	}
	next := base
	for page := 0; next != ""; page++ {
		if page >= pages || len(out) >= limit {
			return out, true, nil
		}
		var doc struct {
			Members  []link
			NextLink string `json:"Members@odata.nextLink"`
		}
		path, query, _ := strings.Cut(next, "?")
		if _, err := cleanPath(path); err != nil || (path != base && !strings.HasPrefix(path, base+"/")) {
			return nil, false, errOutsideCollection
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
			return nil, false, readAt("collection", classify(err))
		}
		for _, m := range doc.Members {
			p, err := cleanPath(m.ID)
			if err != nil || !strings.HasPrefix(p, base+"/") {
				return nil, false, errOutsideCollection
			}
			if len(out) < limit {
				out = append(out, p)
			} else {
				more = true
			}
		}
		next = doc.NextLink
	}
	return out, more, nil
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
		if err := getJSON(api, p, &doc); err != nil {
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
// A drive linked from two Storage resources is read once. Its ID is its path
// under the System, which is unique; a document Id is not. Any storage beyond
// the bounds fails the read rather than being dropped.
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
	var volumeCollections []string
	for _, storage := range storages {
		var doc struct {
			Drives  []link
			Volumes link
		}
		if err := getJSON(api, storage, &doc); err != nil {
			return nil, err
		}
		for _, d := range doc.Drives {
			p, err := cleanPath(d.ID)
			if err != nil || !strings.HasPrefix(p, owner+"/") {
				return nil, errors.New("redfish: Drive outside its System")
			}
			if _, seen := index[p]; seen {
				continue
			}
			if len(out) == MaxInventoryDrives {
				return nil, errors.New("redfish: the System reports more drives than Fleet reads")
			}
			found, err := readDrive(api, p, strings.TrimPrefix(p, owner+"/"))
			if err != nil {
				return nil, err
			}
			index[p] = len(out)
			out = append(out, found)
		}
		if doc.Volumes.ID != "" {
			if p, err := cleanPath(doc.Volumes.ID); err != nil || !strings.HasPrefix(p, storage+"/") {
				return nil, errors.New("redfish: Volumes outside its Storage")
			}
			volumeCollections = append(volumeCollections, doc.Volumes.ID)
		}
	}
	for _, collection := range volumeCollections {
		volumes, err := exactMembers(api, collection, MaxInventoryDrives)
		if err != nil {
			return nil, err
		}
		for _, v := range volumes {
			var volume struct {
				RAIDType string
				Links    struct{ Drives []link }
			}
			if err := getJSON(api, v, &volume); err != nil {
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
	}
	return out, nil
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
	if err := getJSON(api, path, &drive); err != nil {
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
		if err := getJSON(api, c, &doc); err != nil {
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
		if err := getJSON(api, c, &doc); err != nil {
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
