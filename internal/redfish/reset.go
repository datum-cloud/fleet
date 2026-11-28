package redfish

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

// ErrMalformed means a document the BMC returned is not of the expected
// shape.
var ErrMalformed = errors.New("redfish: malformed document")

// resetTypes returns the ComputerSystem.Reset types a System advertises,
// inline or through its ActionInfo, and the action target. Both must belong to
// the System at sysPath, and the ActionInfo must not sit under its Actions. It
// issues at most one GET, of the ActionInfo, and never invokes the action.
// Types are nil when the BMC advertises no list, and empty but not nil when it
// advertises an empty one.
func resetTypes(api *gofish.APIClient, sysPath string, raw resetAction) (target string, types []string, err error) {
	reset := raw.Actions.Reset
	target, err = cleanPath(reset.Target)
	if err != nil || !strings.HasPrefix(target, sysPath+"/") {
		return "", nil, fmt.Errorf("%w: ComputerSystem.Reset target not on the System", ErrUnsupported)
	}
	if len(reset.Allowed) != 0 || reset.Info == "" {
		return target, reset.Allowed, nil
	}
	info, err := cleanPath(reset.Info)
	if err != nil || !strings.HasPrefix(info, sysPath+"/") || strings.Contains(info+"/", "/Actions/") {
		return "", nil, fmt.Errorf("%w: ActionInfo not on the System", ErrUnsupported)
	}
	// Not schemas.ActionInfo: its typed decode rejects the whole document
	// for one off-schema property, as the DMTF emulator's string
	// "Required": "true". Only the ResetType values are read.
	var ai struct {
		Parameters []struct {
			Name, DataType  string
			AllowableValues []string
		}
	}
	resp, err := api.Get(info)
	if err == nil {
		var syntax *json.SyntaxError
		var typed *json.UnmarshalTypeError
		if err = json.NewDecoder(resp.Body).Decode(&ai); errors.As(err, &syntax) || errors.As(err, &typed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = ErrMalformed
		}
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if errors.Is(err, ErrMalformed) {
		return "", nil, ErrMalformed
	} else if err != nil {
		return "", nil, classify(err)
	}
	for _, p := range ai.Parameters {
		if p.Name == "ResetType" && (p.DataType == "" || p.DataType == "String") {
			types = p.AllowableValues
		}
	}
	return target, types, nil
}

// systemResetTypes reads the reset types of the System at sysPath from its
// Actions for the inventory. A System without a reset action advertises no
// list. unread is why the types could not be read; the inventory keeps the
// System. Only a rejected credential, pin or identity is fatal and fails the
// whole read.
func systemResetTypes(api *gofish.APIClient, sysPath string, actions json.RawMessage) (types []string, unread, fatal error) {
	if len(actions) == 0 {
		return nil, nil, nil
	}
	var raw resetAction
	if err := json.Unmarshal(actions, &raw.Actions); err != nil {
		return nil, fmt.Errorf("%w: ComputerSystem.Reset action malformed", ErrUnsupported), nil
	}
	if r := raw.Actions.Reset; r.Target == "" && r.Info == "" && r.Allowed == nil {
		return nil, nil, nil
	}
	_, types, err := resetTypes(api, sysPath, raw)
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrPinMismatch) || errors.Is(err, ErrIdentity) {
		return nil, nil, err
	}
	return types, err, nil
}
