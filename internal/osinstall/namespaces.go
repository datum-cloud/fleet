package osinstall

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"path"
	"slices"
	"strconv"
)

// The NVMe Identify data structures the erase reads. Each is one 4096-byte
// page.
const (
	// IdentifyController is CNS 01h, the Identify Controller data structure.
	IdentifyController uint8 = 0x01
	// IdentifyActiveNamespaces is CNS 02h, the namespace IDs attached to
	// the controller.
	IdentifyActiveNamespaces uint8 = 0x02
	// IdentifyAllocatedNamespaces is CNS 10h, every namespace ID allocated
	// in the subsystem, attached or not. Only a controller that supports
	// namespace management answers it.
	IdentifyAllocatedNamespaces uint8 = 0x10

	identifyPageBytes = 4096
	// oacsNamespaceManagement is bit 3 of OACS, Optional Admin Command
	// Support, at bytes 257:256 of the controller page.
	oacsNamespaceManagement = 1 << 3
)

// controllerCapacity is what the Identify Controller page says of the
// drive's NVM capacity.
type controllerCapacity struct {
	// Management is whether the controller can create and delete
	// namespaces.
	Management bool
	// Total and Unallocated are TNVMCAP and UNVMCAP, in bytes.
	Total, Unallocated *big.Int
}

func parseController(page []byte) (controllerCapacity, error) {
	if len(page) != identifyPageBytes {
		return controllerCapacity{}, fmt.Errorf("the Identify Controller page holds %d bytes, not %d", len(page), identifyPageBytes)
	}
	oacs := binary.LittleEndian.Uint16(page[256:258])
	return controllerCapacity{Management: oacs&oacsNamespaceManagement != 0, Total: uint128(page[280:296]), Unallocated: uint128(page[296:312])}, nil
}

// uint128 reads a little-endian 128-bit field.
func uint128(field []byte) *big.Int {
	value := slices.Clone(field)
	slices.Reverse(value)
	return new(big.Int).SetBytes(value)
}

// parseNamespaceList reads a namespace list: up to 1024 namespace IDs in
// increasing order, ended by the first zero.
func parseNamespaceList(page []byte) ([]uint32, error) {
	if len(page) != identifyPageBytes {
		return nil, fmt.Errorf("the namespace list holds %d bytes, not %d", len(page), identifyPageBytes)
	}
	var ids []uint32
	for offset := 0; offset < len(page); offset += 4 {
		id := binary.LittleEndian.Uint32(page[offset : offset+4])
		if id == 0 {
			break
		}
		if len(ids) > 0 && id <= ids[len(ids)-1] {
			return nil, fmt.Errorf("the namespace list is not in increasing order at %d", id)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// checkWholeDrive refuses a planned disk whose drive can hold data the
// erase does not reach: capacity outside every namespace, a namespace that
// is allocated and not attached, or a namespace attached to the controller
// other than the planned one. Each is where a customer's earlier namespace
// can still be, because deleting or detaching a namespace need not clear
// its flash.
func (in *Installer) checkWholeDrive(named disk) error {
	dir := path.Join("sys/block", named.Name)
	controller, err := readTrimmed(in.Sys, path.Join(dir, "device/dev"))
	if err != nil {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s names no readable NVMe controller: %w", named.Serial, err))
	}
	nsidText, err := readTrimmed(in.Sys, path.Join(dir, "nsid"))
	if err != nil {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s has no readable namespace ID: %w", named.Serial, err))
	}
	nsid, err := strconv.ParseUint(nsidText, 10, 32)
	if err != nil || nsid == 0 {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s has namespace ID %q", named.Serial, nsidText))
	}
	identify := func(cns uint8) ([]byte, error) {
		page, err := in.Host.NVMeIdentify(controller, cns)
		if err != nil {
			return nil, refuse(CodeEraseDriveUnread, fmt.Errorf("identify CNS %02xh of the controller of disk %s: %w", cns, named.Serial, err))
		}
		return page, nil
	}
	page, err := identify(IdentifyController)
	if err != nil {
		return err
	}
	capacity, err := parseController(page)
	if err != nil {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s: %w", named.Serial, err))
	}
	if page, err = identify(IdentifyActiveNamespaces); err != nil {
		return err
	}
	active, err := parseNamespaceList(page)
	if err != nil {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s: active namespaces: %w", named.Serial, err))
	}
	if !slices.Equal(active, []uint32{uint32(nsid)}) {
		return refuse(CodeEraseNamespaces, fmt.Errorf("the controller of disk %s has namespaces %v attached; the erase covers only namespace %d", named.Serial, active, nsid))
	}
	if !capacity.Management {
		// Without namespace management no namespace was ever created or
		// deleted, so the attached namespace is the whole drive.
		return nil
	}
	if capacity.Total.Sign() == 0 {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("the controller of disk %s manages namespaces and reports no total capacity, so its unallocated capacity is unknown", named.Serial))
	}
	if capacity.Unallocated.Sign() != 0 {
		return refuse(CodeEraseUnallocated, fmt.Errorf("disk %s has %s of its %s bytes outside every namespace", named.Serial, capacity.Unallocated, capacity.Total))
	}
	if page, err = identify(IdentifyAllocatedNamespaces); err != nil {
		return err
	}
	allocated, err := parseNamespaceList(page)
	if err != nil {
		return refuse(CodeEraseDriveUnread, fmt.Errorf("disk %s: allocated namespaces: %w", named.Serial, err))
	}
	if !slices.Equal(allocated, active) {
		return refuse(CodeEraseNamespaces, fmt.Errorf("the drive of disk %s has namespaces %v allocated and only %v attached", named.Serial, allocated, active))
	}
	return nil
}
