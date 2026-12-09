package osinstall

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"unicode/utf16"
)

const sectorBytes = 512

// GPT partition type GUIDs, lowercase.
const (
	typeESP        = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	typeRootX86_64 = "4f68bce3-e8cd-4db1-96e7-fbcaf984b709"
	typeLinuxData  = "0fc63daf-8483-4772-8e79-3d69d8477de4"
)

type gptPartition struct {
	Number   int
	Name     string
	Type     string
	Unique   string
	FirstLBA uint64
	LastLBA  uint64
}

type gptTable struct {
	DiskGUID   string
	Partitions []gptPartition
}

// mixedGUID formats a GPT on-disk GUID, whose first three fields are
// little-endian, in the lowercase form blkid prints.
func mixedGUID(b []byte) string {
	u := []byte{b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6]}
	u = append(u, b[8:16]...)
	h := hex.EncodeToString(u)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// readGPT parses and checks the primary GPT of a 512-byte-sector image.
func readGPT(r io.ReaderAt) (gptTable, error) {
	header := make([]byte, sectorBytes)
	if _, err := r.ReadAt(header, sectorBytes); err != nil {
		return gptTable{}, fmt.Errorf("read GPT header: %w", err)
	}
	if string(header[0:8]) != "EFI PART" {
		return gptTable{}, errors.New("no GPT signature at LBA 1")
	}
	size := binary.LittleEndian.Uint32(header[12:16])
	if size < 92 || size > sectorBytes {
		return gptTable{}, errors.New("GPT header size is out of range")
	}
	check := make([]byte, size)
	copy(check, header[:size])
	clear(check[16:20])
	if crc32.ChecksumIEEE(check) != binary.LittleEndian.Uint32(header[16:20]) {
		return gptTable{}, errors.New("GPT header CRC does not match")
	}
	entriesLBA := binary.LittleEndian.Uint64(header[72:80])
	count := binary.LittleEndian.Uint32(header[80:84])
	entrySize := binary.LittleEndian.Uint32(header[84:88])
	if count == 0 || count > 1024 || entrySize < 128 || entrySize > 1024 || entrySize%8 != 0 {
		return gptTable{}, errors.New("GPT partition array is out of range")
	}
	entries := make([]byte, int(count)*int(entrySize))
	if _, err := r.ReadAt(entries, int64(entriesLBA)*sectorBytes); err != nil {
		return gptTable{}, fmt.Errorf("read GPT entries: %w", err)
	}
	if crc32.ChecksumIEEE(entries) != binary.LittleEndian.Uint32(header[88:92]) {
		return gptTable{}, errors.New("GPT partition array CRC does not match")
	}
	table := gptTable{DiskGUID: mixedGUID(header[56:72])}
	for i := 0; i < int(count); i++ {
		e := entries[i*int(entrySize) : (i+1)*int(entrySize)]
		if allZero(e[0:16]) {
			continue
		}
		table.Partitions = append(table.Partitions, gptPartition{
			Number:   i + 1,
			Name:     partitionName(e[56:128]),
			Type:     mixedGUID(e[0:16]),
			Unique:   mixedGUID(e[16:32]),
			FirstLBA: binary.LittleEndian.Uint64(e[32:40]),
			LastLBA:  binary.LittleEndian.Uint64(e[40:48]),
		})
	}
	return table, nil
}

func partitionName(b []byte) string {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u := binary.LittleEndian.Uint16(b[i : i+2])
		if u == 0 {
			break
		}
		units = append(units, u)
	}
	return string(utf16.Decode(units))
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// onePartition returns the only partition of a type.
func (t gptTable) onePartition(kind string) (gptPartition, bool) {
	var found []gptPartition
	for _, p := range t.Partitions {
		if p.Type == kind {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return gptPartition{}, false
	}
	return found[0], true
}

type osFamily string

const (
	familyDebian osFamily = "debian"
	familyTalos  osFamily = "talos"
)

// imageLayout is what the installer needs to know about the OS image.
type imageLayout struct {
	Table  gptTable
	Family osFamily
	ESP    gptPartition
	Root   gptPartition
	// RootUUID is the root filesystem's UUID and ESPSerial the ESP's FAT
	// volume serial, both as blkid prints them. A Talos image's root is its
	// XFS BOOT partition.
	RootUUID  string
	ESPSerial string
}

// readLayout finds the one ESP and the one root partition by GPT type, the
// x86-64 root type first and a single Linux data partition otherwise, and
// reads their filesystem identifiers. An image with no such root that is
// laid out as Talos's metal image is read as Talos.
func readLayout(r io.ReaderAt, size int64) (imageLayout, error) {
	table, err := readGPT(r)
	if err != nil {
		return imageLayout{}, err
	}
	layout := imageLayout{Table: table, Family: familyDebian}
	var ok bool
	if layout.ESP, ok = table.onePartition(typeESP); !ok {
		return imageLayout{}, errors.New("the image has no single EFI system partition")
	}
	if layout.Root, ok = table.onePartition(typeRootX86_64); !ok {
		if layout.Root, ok = table.onePartition(typeLinuxData); !ok {
			if layout.Root, ok = table.talosBoot(); !ok {
				return imageLayout{}, errors.New("the image has no single root partition")
			}
			layout.Family = familyTalos
		}
	}
	for _, p := range []gptPartition{layout.ESP, layout.Root} {
		if p.FirstLBA > p.LastLBA || int64(p.LastLBA+1)*sectorBytes > size {
			return imageLayout{}, fmt.Errorf("partition %d lies outside the image", p.Number)
		}
	}
	read := ext4UUID
	if layout.Family == familyTalos {
		read = xfsUUID
	}
	if layout.RootUUID, err = read(r, int64(layout.Root.FirstLBA)*sectorBytes); err != nil {
		return imageLayout{}, err
	}
	if layout.ESPSerial, err = fatSerial(r, int64(layout.ESP.FirstLBA)*sectorBytes); err != nil {
		return imageLayout{}, err
	}
	return layout, nil
}

func (t gptTable) talosBoot() (gptPartition, bool) {
	labelled := map[string][]gptPartition{}
	for _, p := range t.Partitions {
		labelled[p.Name] = append(labelled[p.Name], p)
	}
	efi, boot, meta := labelled["EFI"], labelled["BOOT"], labelled["META"]
	if len(efi) != 1 || efi[0].Type != typeESP || len(boot) != 1 || boot[0].Type != typeLinuxData || len(meta) != 1 || meta[0].Type != typeLinuxData {
		return gptPartition{}, false
	}
	return boot[0], true
}

func ext4UUID(r io.ReaderAt, offset int64) (string, error) {
	super := make([]byte, 1024)
	if _, err := r.ReadAt(super, offset+1024); err != nil {
		return "", fmt.Errorf("read root superblock: %w", err)
	}
	if binary.LittleEndian.Uint16(super[0x38:0x3a]) != 0xef53 {
		return "", errors.New("the root partition is not ext4")
	}
	h := hex.EncodeToString(super[0x68:0x78])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

func xfsUUID(r io.ReaderAt, offset int64) (string, error) {
	super := make([]byte, 48)
	if _, err := r.ReadAt(super, offset); err != nil {
		return "", fmt.Errorf("read the XFS superblock: %w", err)
	}
	if string(super[0:4]) != "XFSB" {
		return "", errors.New("the Talos BOOT partition is not XFS")
	}
	h := hex.EncodeToString(super[32:48])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

func fatSerial(r io.ReaderAt, offset int64) (string, error) {
	boot := make([]byte, sectorBytes)
	if _, err := r.ReadAt(boot, offset); err != nil {
		return "", fmt.Errorf("read ESP boot sector: %w", err)
	}
	if boot[510] != 0x55 || boot[511] != 0xaa {
		return "", errors.New("the ESP has no FAT boot sector")
	}
	at := 0x27
	if strings.HasPrefix(string(boot[0x52:0x5a]), "FAT32") {
		at = 0x43
	} else if !strings.HasPrefix(string(boot[0x36:0x3e]), "FAT1") {
		return "", errors.New("the ESP is not FAT12, FAT16 or FAT32")
	}
	v := binary.LittleEndian.Uint32(boot[at : at+4])
	return fmt.Sprintf("%04X-%04X", v>>16, v&0xffff), nil
}
