package osinstall

import (
	"encoding/binary"
	"fmt"
)

// NVMe admin opcodes the installer sends.
const (
	nvmeOpcodeGetLogPage = 0x02
	nvmeOpcodeIdentify   = 0x06
	nvmeOpcodeSanitize   = 0x84
)

// IdentifyNamespace is CNS 00h, the Identify Namespace data structure of
// the namespace the command names.
const IdentifyNamespace uint8 = 0x00

// NVMeStatusError is a command the controller completed with an error
// status: the Status Code Type in bits 10:8 and the Status Code in bits 7:0.
type NVMeStatusError struct{ Status uint32 }

func (e *NVMeStatusError) Error() string {
	return fmt.Sprintf("the controller answered NVMe status %#x", e.Status)
}

// identify reads one Identify page from the controller.
func identify(host Host, controller string, cns uint8, nsid uint32) ([]byte, error) {
	page, err := host.NVMeAdmin(controller, AdminCommand{Opcode: nvmeOpcodeIdentify, NSID: nsid, CDW10: uint32(cns), DataLen: identifyPageBytes})
	if err == nil && len(page) != identifyPageBytes {
		err = fmt.Errorf("the controller answered %d bytes of Identify, not %d", len(page), identifyPageBytes)
	}
	return page, err
}

// Sanitize, as the Sanitize command and its status log page define it.
const (
	// logSanitizeStatus is log identifier 81h, Sanitize Status.
	logSanitizeStatus = 0x81
	// sanitizeLogBytes is the part of the log the installer reads: SPROG,
	// SSTAT and SCDW10.
	sanitizeLogBytes = 8
	// sanitizeBlockErase is SANACT 010b. The command's other fields stay
	// zero: AUSE 0, so a failed sanitize leaves the drive in restricted
	// failure mode, which only another sanitize leaves, and NDAS 0, so the
	// controller deallocates every block once the erase is done.
	sanitizeBlockErase = 0x2
	sanitizeActionMask = 0x7
	// sanicapBlockErase is BES, bit 1 of SANICAP at bytes 331:328 of the
	// Identify Controller page.
	sanicapBlockErase = 1 << 1
)

// Sanitize states, SSTAT bits 2:0.
const (
	sanitizeNever      = 0
	sanitizeDone       = 1
	sanitizeRunning    = 2
	sanitizeFailed     = 3
	sanitizeDoneNoDeal = 4
)

// sanitizeStatus is the Sanitize Status log page.
type sanitizeStatus struct {
	// Progress is SPROG, the fraction of a running sanitize that is done,
	// in units of 1/65536.
	Progress uint16
	// State is SSTAT bits 2:0.
	State uint8
	// Action is the SANACT of the most recent sanitize, from SCDW10.
	Action uint8
}

func readSanitizeStatus(host Host, controller string) (sanitizeStatus, error) {
	// NUMDL, bits 31:16, is the number of dwords to read minus one. The
	// log is global, so the command names every namespace.
	page, err := host.NVMeAdmin(controller, AdminCommand{Opcode: nvmeOpcodeGetLogPage, NSID: 0xFFFFFFFF, CDW10: logSanitizeStatus | (sanitizeLogBytes/4-1)<<16, DataLen: sanitizeLogBytes})
	if err != nil {
		return sanitizeStatus{}, err
	}
	if len(page) != sanitizeLogBytes {
		return sanitizeStatus{}, fmt.Errorf("the sanitize status log holds %d bytes, not %d", len(page), sanitizeLogBytes)
	}
	return sanitizeStatus{
		Progress: binary.LittleEndian.Uint16(page[0:2]),
		State:    uint8(binary.LittleEndian.Uint16(page[2:4]) & 0x7),
		Action:   uint8(binary.LittleEndian.Uint32(page[4:8]) & sanitizeActionMask),
	}, nil
}

// supportsBlockErase reads BES from the Identify Controller page.
func supportsBlockErase(page []byte) bool {
	return binary.LittleEndian.Uint32(page[328:332])&sanicapBlockErase != 0
}

// erasedValue reads DLFEAT, byte 33 of the Identify Namespace page: the
// value every byte of a deallocated block reads as. ok is false when the
// drive does not say, so a read back cannot tell an erased block from one
// that was not.
func erasedValue(page []byte) (value byte, ok bool) {
	switch page[33] & 0x7 {
	case 0x1:
		return 0x00, true
	case 0x2:
		return 0xFF, true
	}
	return 0, false
}
