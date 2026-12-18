package osinstall

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	typeLVM = "LVM2_member"
	typeMD  = "linux_raid_member"
)

func traceable(kind string) bool {
	return strings.EqualFold(kind, typeLVM) || strings.EqualFold(kind, typeMD)
}

type span struct {
	offset int64
	length int64
}

type staleMember struct {
	httpsboot.OverwrittenMember
	erase []span
}

type lvmVG struct {
	name string
	id   string
	pvs  []string
}

type lvmPV struct {
	id       string
	base     int64
	label    int64
	mdas     int
	orphaned int
	vgs      []lvmVG
}

type mdMember struct {
	uuid      string
	raidDisks int
	role      int
	events    uint64
	offset    int64
	data      int64
}

type traced struct {
	name  string
	lvm   *lvmPV
	md    *mdMember
	layer string
}

var (
	lvmLabel    = []byte("LABELONE")
	lvmType     = []byte("LVM2 001")
	lvmMDAMagic = []byte(" LVM2 x[5A%r0N*>")
	luksMagics  = [][]byte{[]byte("LUKS\xba\xbe"), []byte("SKUL\xba\xbe")}
)

const typeLUKS = "crypto_LUKS"

const (
	mdMagic      = 0xa92b4efc
	mdSuperBytes = 4096
)

func readDevice(sys fs.FS, name string) ([]byte, int64, func(int64, int) ([]byte, error), func() error, error) {
	f, err := sys.Open("dev/" + name)
	if err != nil {
		return nil, 0, nil, nil, err
	}
	reader, ok := f.(io.ReaderAt)
	seeker, seekable := f.(io.Seeker)
	if !ok || !seekable {
		f.Close()
		return nil, 0, nil, nil, fmt.Errorf("/dev/%s cannot be read at an offset", name)
	}
	size, err := seeker.Seek(0, io.SeekEnd)
	if err != nil {
		f.Close()
		return nil, 0, nil, nil, err
	}
	read := func(offset int64, n int) ([]byte, error) {
		if offset < 0 || offset >= size {
			return nil, nil
		}
		n = int(min(int64(n), size-offset))
		buf := make([]byte, n)
		got, err := reader.ReadAt(buf, offset)
		if got == n {
			return buf, nil
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read /dev/%s at %d: %w", name, offset, err)
	}
	head, err := read(0, 8192)
	if err != nil {
		f.Close()
		return nil, 0, nil, nil, err
	}
	return head, size, read, f.Close, nil
}

func traceDevice(sys fs.FS, name string) (traced, error) {
	head, size, read, closeDevice, err := readDevice(sys, name)
	if err != nil {
		return traced{}, err
	}
	defer closeDevice()
	found := traced{name: name}
	if slices.ContainsFunc(luksMagics, func(magic []byte) bool { return bytes.HasPrefix(head, magic) }) {
		found.layer = typeLUKS
	}
	if found.lvm, err = parseLVM(head, read); err != nil {
		return traced{}, fmt.Errorf("/dev/%s: %w", name, err)
	}
	if found.md, err = parseMD(size, read); err != nil {
		return traced{}, fmt.Errorf("/dev/%s: %w", name, err)
	}
	if found.lvm == nil && found.md != nil && found.md.data > 0 {
		base := found.md.data
		inner := func(offset int64, n int) ([]byte, error) { return read(base+offset, n) }
		head, err := inner(0, 8192)
		if err != nil {
			return traced{}, err
		}
		if found.lvm, err = parseLVM(head, inner); err != nil {
			return traced{}, fmt.Errorf("/dev/%s, in its md array: %w", name, err)
		}
		if found.lvm != nil {
			found.lvm.base = base
		}
	}
	return found, nil
}

func parseLVM(head []byte, read func(int64, int) ([]byte, error)) (*lvmPV, error) {
	for sector := 0; sector < 4; sector++ {
		if len(head) < (sector+1)*sectorBytes {
			return nil, nil
		}
		label := head[sector*sectorBytes : (sector+1)*sectorBytes]
		if !bytes.Equal(label[0:8], lvmLabel) || !bytes.Equal(label[24:32], lvmType) {
			continue
		}
		if binary.LittleEndian.Uint64(label[8:16]) != uint64(sector) {
			return nil, errors.New("an LVM label names another sector")
		}
		header := int(binary.LittleEndian.Uint32(label[20:24]))
		if header < 32 || header+40 > len(label) {
			return nil, errors.New("an LVM label's physical volume header is out of range")
		}
		pv := &lvmPV{id: string(label[header : header+32]), label: int64(sector * sectorBytes)}
		if !pvID.MatchString(pv.id) {
			return nil, errors.New("an LVM physical volume UUID is malformed")
		}
		locations := label[header+40:]
		list := 0
		for len(locations) >= 16 && list < 2 {
			offset := binary.LittleEndian.Uint64(locations[0:8])
			locations = locations[16:]
			if offset == 0 {
				list++
				continue
			}
			if list == 0 {
				continue
			}
			vg, err := readMetadataArea(read, int64(offset))
			pv.mdas++
			if errors.Is(err, errIgnoredArea) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if vg == nil {
				pv.orphaned++
				continue
			}
			pv.vgs = append(pv.vgs, *vg)
		}
		if list < 2 {
			return nil, errors.New("an LVM physical volume header's area lists are unterminated")
		}
		return pv, nil
	}
	return nil, nil
}

var (
	pvID           = regexp.MustCompile(`^[0-9A-Za-z]{32}$`)
	errIgnoredArea = errors.New("an LVM metadata area is ignored")
)

func readMetadataArea(read func(int64, int) ([]byte, error), start int64) (*lvmVG, error) {
	header, err := read(start, sectorBytes)
	if err != nil {
		return nil, err
	}
	if len(header) < sectorBytes || !bytes.Equal(header[4:20], lvmMDAMagic) {
		return nil, errors.New("an LVM metadata area has no header")
	}
	if binary.LittleEndian.Uint64(header[24:32]) != uint64(start) {
		return nil, errors.New("an LVM metadata area names another start")
	}
	areaSize := int64(binary.LittleEndian.Uint64(header[32:40]))
	offset := int64(binary.LittleEndian.Uint64(header[40:48]))
	length := int64(binary.LittleEndian.Uint64(header[48:56]))
	flags := binary.LittleEndian.Uint32(header[60:64])
	if flags&1 != 0 {
		return nil, errIgnoredArea
	}
	if offset == 0 || length == 0 {
		return nil, nil
	}
	if offset < sectorBytes || offset >= areaSize || length > areaSize-sectorBytes || length > 1<<20 {
		return nil, errors.New("an LVM metadata area's text is out of range")
	}
	first := min(length, areaSize-offset)
	text, err := read(start+offset, int(first))
	if err != nil {
		return nil, err
	}
	if rest := length - first; rest > 0 {
		wrapped, err := read(start+sectorBytes, int(rest))
		if err != nil {
			return nil, err
		}
		text = append(text, wrapped...)
	}
	if int64(len(text)) != length {
		return nil, errors.New("an LVM metadata area's text is cut short")
	}
	vg, err := parseVGText(string(bytes.TrimRight(text, "\x00")))
	if err != nil {
		return nil, err
	}
	return &vg, nil
}

var (
	quoted     = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	assignment = regexp.MustCompile(`^([A-Za-z0-9_]+)\s*=\s*(.*)$`)
)

func parseVGText(text string) (lvmVG, error) {
	var vg lvmVG
	var stack []string
	blocks := 0
	for _, line := range strings.Split(text, "\n") {
		bare := quoted.ReplaceAllString(line, `""`)
		if i := strings.IndexByte(bare, '#'); i >= 0 {
			bare = bare[:i]
		}
		bare = strings.TrimSpace(bare)
		value := strings.TrimSpace(line)
		switch {
		case bare == "":
		case strings.HasSuffix(bare, "{"):
			name := strings.TrimSpace(strings.TrimSuffix(bare, "{"))
			if len(stack) == 0 {
				blocks++
				vg.name = name
			}
			stack = append(stack, name)
		case bare == "}":
			if len(stack) == 0 {
				return lvmVG{}, errors.New("LVM metadata closes a section it never opened")
			}
			stack = stack[:len(stack)-1]
		default:
			match := assignment.FindStringSubmatch(value)
			if match == nil || match[1] != "id" {
				continue
			}
			id, err := strconv.Unquote(strings.TrimSpace(match[2]))
			if err != nil {
				return lvmVG{}, fmt.Errorf("LVM metadata id %q: %w", match[2], err)
			}
			switch {
			case len(stack) == 1:
				vg.id = id
			case len(stack) == 3 && stack[1] == "physical_volumes":
				vg.pvs = append(vg.pvs, strings.ReplaceAll(id, "-", ""))
			}
		}
	}
	switch {
	case len(stack) != 0:
		return lvmVG{}, errors.New("LVM metadata leaves a section open")
	case blocks != 1:
		return lvmVG{}, fmt.Errorf("LVM metadata holds %d volume groups", blocks)
	case vg.name == "" || vg.id == "" || len(vg.pvs) == 0:
		return lvmVG{}, errors.New("LVM metadata names no volume group, id or physical volume")
	}
	return vg, nil
}

func parseMD(size int64, read func(int64, int) ([]byte, error)) (*mdMember, error) {
	var found []*mdMember
	for _, offset := range []int64{0, 4096, (size - 8192) &^ 4095} {
		member, err := parseMDv1(read, offset)
		if err != nil {
			return nil, err
		}
		if member != nil && !slices.ContainsFunc(found, func(m *mdMember) bool { return m.offset == member.offset }) {
			found = append(found, member)
		}
	}
	if size >= 128<<10 {
		member, err := parseMD090(read, (size&^(64<<10-1))-64<<10)
		if err != nil {
			return nil, err
		}
		if member != nil {
			found = append(found, member)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("%d md superblocks", len(found))
}

func parseMDv1(read func(int64, int) ([]byte, error), offset int64) (*mdMember, error) {
	if offset < 0 {
		return nil, nil
	}
	sb, err := read(offset, mdSuperBytes)
	if err != nil {
		return nil, err
	}
	if len(sb) < 256 || binary.LittleEndian.Uint32(sb[0:4]) != mdMagic || binary.LittleEndian.Uint32(sb[4:8]) != 1 {
		return nil, nil
	}
	if binary.LittleEndian.Uint64(sb[144:152]) != uint64(offset/sectorBytes) {
		return nil, nil
	}
	member := &mdMember{uuid: formatUUID(sb[16:32]), raidDisks: int(binary.LittleEndian.Uint32(sb[92:96])), role: -1, events: binary.LittleEndian.Uint64(sb[200:208]), offset: offset, data: int64(binary.LittleEndian.Uint64(sb[128:136])) * sectorBytes}
	number := int(binary.LittleEndian.Uint32(sb[160:164]))
	maxDev := int(binary.LittleEndian.Uint32(sb[220:224]))
	if number < maxDev && 256+2*number+2 <= len(sb) {
		if role := int(binary.LittleEndian.Uint16(sb[256+2*number:])); role < member.raidDisks {
			member.role = role
		}
	}
	return member, nil
}

func parseMD090(read func(int64, int) ([]byte, error), offset int64) (*mdMember, error) {
	sb, err := read(offset, mdSuperBytes)
	if err != nil {
		return nil, err
	}
	if len(sb) < mdSuperBytes || binary.LittleEndian.Uint32(sb[0:4]) != mdMagic || binary.LittleEndian.Uint32(sb[4:8]) != 0 {
		return nil, nil
	}
	uuid := slices.Concat(sb[20:24], sb[52:64])
	member := &mdMember{uuid: formatUUID(uuid), raidDisks: int(binary.LittleEndian.Uint32(sb[40:44])), role: -1, events: binary.LittleEndian.Uint64(sb[156:164]), offset: offset}
	this := sb[3968:]
	role := int(binary.LittleEndian.Uint32(this[12:16]))
	state := binary.LittleEndian.Uint32(this[16:20])
	if state&1 == 0 && state&2 != 0 && role < member.raidDisks {
		member.role = role
	}
	return member, nil
}

func formatUUID(b []byte) string {
	s := hex.EncodeToString(b)
	return s[0:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:32]
}

func dashedPV(id string) string {
	if len(id) != 32 {
		return id
	}
	return id[0:6] + "-" + id[6:10] + "-" + id[10:14] + "-" + id[14:18] + "-" + id[18:22] + "-" + id[22:26] + "-" + id[26:32]
}

var (
	otherPartition = regexp.MustCompile(`^p?[0-9]+$`)
	hiddenNVMePath = regexp.MustCompile(`^nvme[0-9]+c[0-9]+n[0-9]+$`)
)

func otherDevices(sys fs.FS, target disk) ([]string, error) {
	entries, err := fs.ReadDir(sys, "sys/block")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if name == target.Name || hiddenNVMePath.MatchString(name) {
			continue
		}
		if size, err := readInt(sys, path.Join("sys/block", name, "size")); err != nil || size == 0 {
			continue
		}
		names = append(names, name)
		children, err := fs.ReadDir(sys, path.Join("sys/block", name))
		if err != nil {
			return nil, &deviceError{name: name, err: err}
		}
		for _, child := range children {
			if rest, ok := strings.CutPrefix(child.Name(), name); ok && child.IsDir() && otherPartition.MatchString(rest) {
				names = append(names, child.Name())
			}
		}
	}
	return names, nil
}

func partitionStart(sys fs.FS, target disk, name string) (int64, error) {
	if name == target.Name {
		return 0, nil
	}
	start, err := readInt(sys, path.Join("sys/block", target.Name, name, "start"))
	if err != nil {
		return 0, err
	}
	return start * sectorBytes, nil
}

type stalePlan struct {
	sys            fs.FS
	target         disk
	absentPartners bool
	disks          []disk
	mine           []traced
	otherNames     []string
	others         []traced
	members        []staleMember
	acceptedAbsent []httpsboot.OverwrittenMember
}

func traceStaleMembers(sys fs.FS, target disk, own []probedDevice, absentPartners bool) (*stalePlan, error) {
	plan := &stalePlan{sys: sys, target: target, absentPartners: absentPartners}
	for _, device := range own {
		if len(device.Members) == 0 {
			continue
		}
		found, err := traceDevice(sys, device.Name)
		if err != nil {
			return nil, untraceable(target, device.Name, device.Members[0], device.Values["UUID"], fmt.Errorf("its metadata cannot be read: %w", err))
		}
		for _, kind := range device.Members {
			if (strings.EqualFold(kind, typeLVM) && found.lvm == nil) || (strings.EqualFold(kind, typeMD) && found.md == nil) {
				return nil, untraceable(target, device.Name, kind, device.Values["UUID"], errors.New("its metadata cannot be found"))
			}
		}
		plan.mine = append(plan.mine, found)
	}
	if len(plan.mine) == 0 {
		return plan, nil
	}
	var err error
	if plan.disks, err = nvmeDisks(sys); err != nil {
		return nil, refuseProbe(target.Name, err)
	}
	if plan.otherNames, err = otherDevices(sys, target); err != nil {
		return nil, refuseProbe(target.Name, err)
	}
	for _, name := range plan.otherNames {
		found, err := traceDevice(sys, name)
		if err != nil {
			return nil, plan.unreadable(name, fmt.Errorf("trace the LVM and md members of %s: %w", name, err))
		}
		if found.lvm != nil || found.md != nil || found.layer != "" {
			plan.others = append(plan.others, found)
		}
	}
	if err := plan.traceMD(); err != nil {
		return nil, err
	}
	if err := plan.traceLVM(); err != nil {
		return nil, err
	}
	plan.markAccepted()
	if len(plan.members) > httpsboot.MaxOverwrittenMembers {
		first := plan.members[0]
		return nil, &Refusal{Code: CodeDiskMember,
			Conflict: validConflict(httpsboot.DiskConflict{Target: first.Device, Device: first.Device, Serial: target.Serial, UUID: first.UUID, Type: first.Type, Reason: httpsboot.ConflictTooManyMembers}),
			Err:      fmt.Errorf("the target holds %d stale LVM and md members; the installer records at most %d", len(plan.members), httpsboot.MaxOverwrittenMembers)}
	}
	status := httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Overwritten: overwritten(plan.members)}
	if err := status.Validate(); err != nil {
		return nil, untraceable(target, plan.members[0].Device, plan.members[0].Type, plan.members[0].UUID, fmt.Errorf("its record cannot be posted: %w", err))
	}
	return plan, nil
}

func untraceable(target disk, name, kind, uuid string, err error) error {
	return &Refusal{Code: CodeDiskMember, Conflict: validConflict(httpsboot.DiskConflict{Target: name, Device: name, Serial: target.Serial, UUID: uuid, Type: kind, Reason: httpsboot.ConflictUntraceable}),
		Err: fmt.Errorf("%s (disk serial %s) is a %s%s and %w, so the installer cannot tell whether every member of its volume is on the target; erasing it could damage the volume or array it belongs to", name, target.Serial, kind, withUUID(uuid), err)}
}

func (p *stalePlan) serial(name string) string {
	for _, d := range p.disks {
		if ownedBy(d, name) {
			return d.Serial
		}
	}
	return ""
}

func (p *stalePlan) unreadable(name string, err error) error {
	return refuseProbe(p.target.Name, &deviceError{name: name, serial: p.serial(name), err: err})
}

func (p *stalePlan) reaches(member, kind, uuid, volume, other, otherUUID string) error {
	serial := p.serial(other)
	where := other
	if serial != "" {
		where += " (NVMe serial " + serial + ")"
	}
	return &Refusal{Code: CodeDiskMember,
		Conflict: validConflict(httpsboot.DiskConflict{Target: member, Device: other, Serial: serial, UUID: otherUUID, Type: kind, Reason: httpsboot.ConflictPartnerVisible}),
		Err:      fmt.Errorf("%s is a %s with UUID %s of %s, which also has a member on %s; erasing it would damage %s", member, kind, uuid, volume, where, volume)}
}

func (p *stalePlan) incomplete(member, kind, uuid, volume, missing string) error {
	return &Refusal{Code: CodeDiskMember,
		Conflict: validConflict(httpsboot.DiskConflict{Target: member, Device: member, Serial: p.target.Serial, UUID: uuid, Type: kind, Reason: httpsboot.ConflictPartnerAbsent}),
		Err:      fmt.Errorf("%s (disk serial %s) is a %s with UUID %s of %s, and %s on no other disk the installer can see; it overwrites only volumes with every member on the target", member, p.target.Serial, kind, uuid, volume, missing)}
}

func (p *stalePlan) absent(member, kind, uuid, volume, missing string) error {
	refusal := p.incomplete(member, kind, uuid, volume, missing).(*Refusal)
	refusal.Err = fmt.Errorf("%w, unless a staff installation sets overwriteMembersWithAbsentPartners", refusal.Err)
	return refusal
}

func (p *stalePlan) accept(name, kind, uuid, volume string) {
	if !slices.ContainsFunc(p.acceptedAbsent, func(m httpsboot.OverwrittenMember) bool { return m.Device == name }) {
		p.acceptedAbsent = append(p.acceptedAbsent, httpsboot.OverwrittenMember{Device: name, Type: kind, UUID: uuid, Volume: volume, PartnerAbsent: true})
	}
}

// markAccepted makes each accepted device's record the member whose partner
// is absent. A whole array can hold a physical volume whose volume group is
// not whole, and a device has one record.
func (p *stalePlan) markAccepted() {
	for _, accepted := range p.acceptedAbsent {
		for i := range p.members {
			if p.members[i].Device == accepted.Device {
				p.members[i].OverwrittenMember = accepted
			}
		}
	}
}

func volumeOf(member httpsboot.OverwrittenMember) string {
	if member.Volume != "" {
		return "volume group " + member.Volume
	}
	return "md array " + member.UUID
}

func (p *stalePlan) onlyAbsentRolesMissing(uuid string, members []traced, events uint64, raidDisks int) error {
	for _, member := range members {
		if member.md.events == events && member.md.role >= 0 && member.md.role < raidDisks {
			continue
		}
		return &Refusal{Code: CodeDiskMember,
			Conflict: validConflict(httpsboot.DiskConflict{Target: member.name, Device: member.name, Serial: p.target.Serial, UUID: uuid, Type: typeMD, Reason: httpsboot.ConflictNotNewest}),
			Err: fmt.Errorf("%s (disk serial %s) is a %s with UUID %s of md array %s that holds no active role in the array's newest generation, event count %d, so a member the array is missing may be on the target; overwriteMembersWithAbsentPartners covers only members on no disk the installer can see",
				member.name, p.target.Serial, typeMD, uuid, uuid, events)}
	}
	return nil
}

var (
	partitionTables  = []string{"gpt", "dos", "pmbr"}
	plainFilesystems = []string{"ext2", "ext3", "ext4", "xfs", "vfat", "msdos", "exfat", "ntfs", "iso9660", "udf", "squashfs", "swap"}
)

func (p *stalePlan) checkHiddenPartners(ctx context.Context, run Runner, scanned []probedDevice) error {
	if len(p.acceptedAbsent) == 0 {
		return nil
	}
	if err := p.checkCapacity(); err != nil {
		return err
	}
	orphans := map[string]bool{}
	for _, other := range p.others {
		switch {
		case other.md != nil:
			return p.untracedLayer(other.name, typeMD, other.md.uuid)
		case other.layer != "":
			return p.untracedLayer(other.name, other.layer, "")
		case other.lvm.mdas == 0 || other.lvm.orphaned != other.lvm.mdas:
			return p.mayHide(other.name, typeLVM, dashedPV(other.lvm.id), httpsboot.ConflictMayHidePartner, "is a physical volume that is not known to be outside a volume group, and the installer cannot trace through logical volumes")
		}
		orphans[other.name] = true
	}
	for _, name := range p.otherNames {
		if err := p.checkPlain(ctx, run, name, orphans[name]); err != nil {
			return err
		}
	}
	for _, device := range scanned {
		if ownedBy(p.target, device.Name) {
			continue
		}
		for _, key := range []string{"TYPE", "SEC_TYPE"} {
			if kind := device.Values[key]; kind != "" && !plainContent(kind, orphans[device.Name]) {
				return p.untracedLayer(device.Name, kind, device.Values["UUID"])
			}
		}
	}
	return nil
}

var (
	emptyBlock = regexp.MustCompile(`^(loop|nbd|ram|zram|sr)[0-9]+$`)
	usbBus     = regexp.MustCompile(`/usb[0-9]+/`)
)

func (p *stalePlan) checkCapacity() error {
	entries, err := fs.ReadDir(p.sys, "sys/block")
	if err != nil {
		return refuse(CodeDiskProbe, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == p.target.Name || hiddenNVMePath.MatchString(name) || emptyBlock.MatchString(name) {
			continue
		}
		dir := path.Join("sys/block", name)
		size, err := readInt(p.sys, path.Join(dir, "size"))
		if err != nil {
			return p.mayHide(name, "", "", httpsboot.ConflictUnreadable, "has no readable size")
		}
		if size > 0 {
			continue
		}
		if removable, err := readTrimmed(p.sys, path.Join(dir, "removable")); err == nil && removable == "1" {
			continue
		}
		if device, err := fs.ReadLink(p.sys, dir); err == nil && usbBus.MatchString(device) {
			continue
		}
		return p.mayHide(name, "", "", httpsboot.ConflictNoCapacity, "reports no capacity, so the installer cannot read it")
	}
	return nil
}

func plainContent(kind string, orphan bool) bool {
	return slices.Contains(plainFilesystems, strings.ToLower(kind)) || (orphan && strings.EqualFold(kind, typeLVM))
}

func (p *stalePlan) checkPlain(ctx context.Context, run Runner, name string, orphan bool) error {
	dev := "/dev/" + name
	out, err := run.Run(ctx, "wipefs", "--no-act", "--noheadings", "--output", "TYPE", dev)
	if err != nil {
		return p.unreadable(name, fmt.Errorf("list the signatures of %s: %w", name, err))
	}
	kinds := strings.Fields(string(out))
	uuid := ""
	out, err = run.Run(ctx, "blkid", "-p", "-o", "export", dev)
	var exit *ExitError
	switch {
	case err == nil:
		records, err := parseExport(out)
		if err != nil || len(records) != 1 {
			return p.unreadable(name, fmt.Errorf("blkid -p %s printed %d records: %w", dev, len(records), errors.Join(err, errors.New("want exactly one"))))
		}
		uuid = records[0].Values["UUID"]
		for _, key := range []string{"TYPE", "SEC_TYPE", "PTTYPE"} {
			if kind := records[0].Values[key]; kind != "" {
				kinds = append(kinds, kind)
			}
		}
	case errors.As(err, &exit) && exit.Code == 2 && len(bytes.TrimSpace(out)) == 0 && strings.TrimSpace(exit.Stderr) == "":
	default:
		return p.unreadable(name, fmt.Errorf("blkid -p %s: %w", dev, err))
	}
	table := false
	for _, kind := range kinds {
		switch {
		case plainContent(kind, orphan):
		case slices.Contains(partitionTables, strings.ToLower(kind)):
			table = true
		default:
			return p.untracedLayer(name, kind, uuid)
		}
	}
	if table && !slices.ContainsFunc(p.otherNames, func(other string) bool {
		_, err := fs.Stat(p.sys, path.Join("sys/block", name, other))
		return err == nil
	}) {
		return p.mayHide(name, "", "", httpsboot.ConflictPartitionsHidden, "has a partition table but no partition the kernel shows")
	}
	return nil
}

func (p *stalePlan) untracedLayer(other, kind, uuid string) error {
	return p.mayHide(other, kind, uuid, httpsboot.ConflictMayHidePartner, "holds a "+kind+withUUID(uuid)+" the installer cannot trace through")
}

func (p *stalePlan) mayHide(other, kind, uuid, reason, why string) error {
	member := p.acceptedAbsent[0]
	serial := p.serial(other)
	where := other
	if serial != "" {
		where += " (NVMe serial " + serial + ")"
	}
	return &Refusal{Code: CodeDiskMember,
		Conflict: validConflict(httpsboot.DiskConflict{Target: member.Device, Device: other, Serial: serial, UUID: uuid, Type: kind, Reason: reason}),
		Err: fmt.Errorf("%s is a %s with UUID %s of %s whose missing members are on no disk the installer can see, but %s %s, so a missing member may sit inside it; overwriteMembersWithAbsentPartners applies only when every other disk holds nothing but partitions, plain filesystems and space without a signature",
			member.Device, member.Type, member.UUID, volumeOf(member), where, why)}
}

func (p *stalePlan) traceLVM() error {
	mine := map[string]traced{}
	for _, found := range p.mine {
		if found.lvm != nil {
			mine[found.lvm.id] = found
		}
	}
	if len(mine) == 0 {
		return nil
	}
	others := map[string]string{}
	vgs := map[string]*lvmVG{}
	for _, found := range slices.Concat(p.mine, p.others) {
		if found.lvm == nil {
			continue
		}
		if !ownedBy(p.target, found.name) {
			others[found.lvm.id] = found.name
		}
		for _, vg := range found.lvm.vgs {
			if known, ok := vgs[vg.id]; ok {
				for _, pv := range vg.pvs {
					if !slices.Contains(known.pvs, pv) {
						known.pvs = append(known.pvs, pv)
					}
				}
				continue
			}
			copied := vg
			copied.pvs = slices.Clone(vg.pvs)
			vgs[vg.id] = &copied
		}
	}
	for _, found := range p.mine {
		pv := found.lvm
		if pv == nil {
			continue
		}
		uuid := dashedPV(pv.id)
		if other, ok := others[pv.id]; ok {
			return p.reaches(found.name, typeLVM, uuid, "physical volume "+uuid, other, uuid)
		}
		var groups []*lvmVG
		for _, id := range slices.Sorted(maps.Keys(vgs)) {
			if slices.Contains(vgs[id].pvs, pv.id) {
				groups = append(groups, vgs[id])
			}
		}
		if len(groups) == 0 && (pv.mdas == 0 || pv.orphaned != pv.mdas) {
			return p.incomplete(found.name, typeLVM, uuid, "no volume group the installer can read", "its volume group's metadata is")
		}
		if len(groups) > 1 {
			return untraceable(p.target, found.name, typeLVM, uuid, fmt.Errorf("%d volume groups claim it", len(groups)))
		}
		volume := ""
		for _, vg := range groups {
			volume = vg.name
			for _, member := range vg.pvs {
				if _, ok := mine[member]; ok {
					continue
				}
				if other, ok := others[member]; ok {
					return p.reaches(found.name, typeLVM, uuid, "volume group "+vg.name, other, dashedPV(member))
				}
				if p.absentPartners {
					p.accept(found.name, typeLVM, uuid, vg.name)
					continue
				}
				return p.absent(found.name, typeLVM, uuid, "volume group "+vg.name, "physical volume "+dashedPV(member)+" is")
			}
		}
		start, err := partitionStart(p.sys, p.target, found.name)
		if err != nil {
			return p.unreadable(found.name, fmt.Errorf("the start of %s: %w", found.name, err))
		}
		p.add(found.name, typeLVM, uuid, volume, span{offset: start + pv.base + pv.label, length: sectorBytes})
	}
	return nil
}

func (p *stalePlan) traceMD() error {
	type array struct {
		raidDisks int
		events    uint64
		mixed     bool
		roles     map[int]bool
		members   []traced
	}
	arrays := map[string]*array{}
	for _, found := range p.mine {
		if found.md == nil {
			continue
		}
		a, ok := arrays[found.md.uuid]
		if !ok {
			a = &array{raidDisks: found.md.raidDisks, events: found.md.events}
			arrays[found.md.uuid] = a
		}
		a.raidDisks = max(a.raidDisks, found.md.raidDisks)
		a.mixed = a.mixed || found.md.events != a.events
		a.events = max(a.events, found.md.events)
		a.members = append(a.members, found)
	}
	for _, a := range arrays {
		a.roles = map[int]bool{}
		for _, member := range a.members {
			if member.md.role >= 0 && member.md.events == a.events {
				a.roles[member.md.role] = true
			}
		}
	}
	for _, uuid := range slices.Sorted(maps.Keys(arrays)) {
		a := arrays[uuid]
		first := a.members[0].name
		for _, other := range p.others {
			if other.md != nil && other.md.uuid == uuid {
				return p.reaches(first, typeMD, uuid, "md array "+uuid, other.name, uuid)
			}
		}
		active := 0
		for role := range a.roles {
			if role < a.raidDisks {
				active++
			}
		}
		if p.absentPartners && active < a.raidDisks && a.raidDisks > 0 {
			if err := p.onlyAbsentRolesMissing(uuid, a.members, a.events, a.raidDisks); err != nil {
				return err
			}
			for _, member := range a.members {
				p.accept(member.name, typeMD, uuid, "")
			}
		}
		if a.raidDisks <= 0 || (active < a.raidDisks && !p.absentPartners) {
			counted := fmt.Sprintf("%d of its %d members are on the target", active, a.raidDisks)
			if a.mixed {
				counted = fmt.Sprintf("only %d of its %d members on the target are from its newest generation, event count %d", active, a.raidDisks, a.events)
			}
			if a.raidDisks <= 0 {
				return p.incomplete(first, typeMD, uuid, "md array "+uuid, counted+", and the rest are")
			}
			return p.absent(first, typeMD, uuid, "md array "+uuid, counted+", and the rest are")
		}
		for _, member := range a.members {
			start, err := partitionStart(p.sys, p.target, member.name)
			if err != nil {
				return p.unreadable(member.name, fmt.Errorf("the start of %s: %w", member.name, err))
			}
			p.add(member.name, typeMD, uuid, "", span{offset: start + member.md.offset, length: mdSuperBytes})
		}
	}
	return nil
}

func (p *stalePlan) add(name, kind, uuid, volume string, erase span) {
	for i := range p.members {
		if p.members[i].Device == name {
			p.members[i].erase = append(p.members[i].erase, erase)
			return
		}
	}
	p.members = append(p.members, staleMember{OverwrittenMember: httpsboot.OverwrittenMember{Device: name, Type: kind, UUID: uuid, Volume: volume}, erase: []span{erase}})
}

func overwritten(members []staleMember) []httpsboot.OverwrittenMember {
	var out []httpsboot.OverwrittenMember
	for _, member := range members {
		out = append(out, member.OverwrittenMember)
	}
	return out
}

func ofVolume(volume string) string {
	if volume == "" {
		return ""
	}
	return ", of volume group " + volume
}
