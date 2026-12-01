package redfishwork

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"go.datum.net/fleet/internal/runtimeproofv2"
)

type RuntimeInstallerDocumentV2 struct {
	Schema        string                  `json:"schema"`
	Expected      runtimeproofv2.Expected `json:"expected"`
	Config        json.RawMessage         `json:"config"`
	EnrollmentURL string                  `json:"enrollmentURL"`
}

func RuntimeInstallerConfigV2(expected runtimeproofv2.Expected, config runtimeproofv2.Config) ([]byte, error) {
	if err := config.Validate(expected); err != nil {
		return nil, err
	}
	return config.Canonical()
}
func RuntimeInstallerDocumentBytesV2(expected runtimeproofv2.Expected, config runtimeproofv2.Config, origin string) ([]byte, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.Port() == "0" || strings.ContainsAny(origin, " \t\r\n") {
		return nil, errors.New("bare protected HTTPS origin required")
	}
	raw, err := RuntimeInstallerConfigV2(expected, config)
	if err != nil {
		return nil, err
	}
	key := strings.TrimPrefix(runtimeproofv2.Hash([]byte(expected.OperationUID)), "sha256:")[:16]
	return json.Marshal(RuntimeInstallerDocumentV2{Schema: "fleet-runtime-install/v2", Expected: expected, Config: raw, EnrollmentURL: origin + "/runtime-enroll-v2/" + key})
}
