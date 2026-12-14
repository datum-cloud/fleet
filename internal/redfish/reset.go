package redfish

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
// advertised reports whether the BMC advertised a list, which may be empty.
func resetTypes(api *gofish.APIClient, sysPath string, raw resetAction) (target string, types []string, advertised bool, err error) {
	reset := raw.Actions.Reset
	target, err = cleanPath(reset.Target)
	if err != nil || !strings.HasPrefix(target, sysPath+"/") {
		return "", nil, false, fmt.Errorf("%w: ComputerSystem.Reset target not on the System", ErrUnsupported)
	}
	// An inline AllowableValues that is present, even empty, is advertised.
	if len(reset.Allowed) != 0 || reset.Info == "" {
		return target, reset.Allowed, reset.Allowed != nil, nil
	}
	info, err := cleanPath(reset.Info)
	if err != nil || !strings.HasPrefix(info, sysPath+"/") || strings.Contains(info+"/", "/Actions/") {
		return "", nil, false, fmt.Errorf("%w: ActionInfo not on the System", ErrUnsupported)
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
		return "", nil, false, ErrMalformed
	} else if err != nil {
		return "", nil, false, classify(err)
	}
	// With an ActionInfo, only its ResetType values count: an empty inline
	// list beside an ActionInfo without values is unknown, not offers-none.
	for _, p := range ai.Parameters {
		if p.Name == "ResetType" && (p.DataType == "" || p.DataType == "String") && p.AllowableValues != nil {
			types, advertised = p.AllowableValues, true
		}
	}
	return target, types, advertised, nil
}

// systemResetTypes reads the reset types of the System at sysPath from its
// Actions for the inventory. A System without a reset action advertises no
// list. unread is why the types could not be read; the inventory keeps the
// System. Only HTTP 401, a pin mismatch or an identity failure fails the
// whole read.
func systemResetTypes(api *gofish.APIClient, sysPath string, actions json.RawMessage) (types []string, advertised bool, unread, fatal error) {
	if len(actions) == 0 {
		return nil, false, nil, nil
	}
	var raw resetAction
	if err := json.Unmarshal(actions, &raw.Actions); err != nil {
		return nil, false, fmt.Errorf("%w: ComputerSystem.Reset action malformed", ErrUnsupported), nil
	}
	if r := raw.Actions.Reset; r.Target == "" && r.Info == "" && r.Allowed == nil {
		return nil, false, nil, nil
	}
	_, types, advertised, err := resetTypes(api, sysPath, raw)
	err = readAt("reset-action-info", err)
	if fatalRead(err) {
		return nil, false, nil, err
	}
	return types, advertised, err, nil
}

func fatalRead(err error) bool {
	return errors.Is(err, Status{http.StatusUnauthorized}) || errors.Is(err, ErrPinMismatch) || errors.Is(err, ErrIdentity)
}
