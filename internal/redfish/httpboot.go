package redfish

import (
	"context"
	"crypto"
	_ "crypto/sha1"
	"crypto/sha256"
	_ "crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

// URIState is what a System reports for Boot.HttpBootUri. Null and Empty
// both carry no URI but are different values, and some BMCs accept only one
// of them in a PATCH.
type URIState string

const (
	URIAbsent URIState = "Absent"
	URINull   URIState = "Null"
	URIEmpty  URIState = "Empty"
	URIValue  URIState = "Value"
)

// BootSettings is one read of a System's boot override, HTTP boot URI, boot
// order and power state.
type BootSettings struct {
	PowerState      string   `json:"powerState"`
	OverrideEnabled string   `json:"overrideEnabled"`
	OverrideTarget  string   `json:"overrideTarget"`
	OverrideMode    string   `json:"overrideMode"`
	URIState        URIState `json:"uriState"`
	URI             string   `json:"uri,omitempty"`
	BootNext        string   `json:"bootNext"`
	BootOrder       []string `json:"bootOrder"`
	Manufacturer    string   `json:"manufacturer"`
	Model           string   `json:"model"`
	// AllowedTargets, AllowedEnabled and AllowedModes are the advertised
	// override values.
	AllowedTargets []string `json:"-"`
	AllowedEnabled []string `json:"-"`
	AllowedModes   []string `json:"-"`
	certificates   string
	secureBoot     string
	bootOptions    string
	bios           string
	etag           string
}

// SameBootOrder reports whether BootOrder and BootNext are identical.
func (b BootSettings) SameBootOrder(other BootSettings) bool {
	return b.BootNext == other.BootNext && slices.Equal(b.BootOrder, other.BootOrder)
}

// CarriesNoURI reports whether HttpBootUri holds no URI.
func (b BootSettings) CarriesNoURI() bool { return b.URIState == URINull || b.URIState == URIEmpty }

// UEFIOverride reports whether the override can be armed in UEFI mode: its
// mode is UEFI, or none is reported and UEFI is among the allowed modes.
func (b BootSettings) UEFIOverride() bool { return uefiOverride(b.OverrideMode, b.AllowedModes) }

type bootDocument struct {
	ODataID      string `json:"@odata.id"`
	ODataEtag    string `json:"@odata.etag"`
	ID           string `json:"Id"`
	UUID         string `json:"UUID"`
	PowerState   string `json:"PowerState"`
	Manufacturer string `json:"Manufacturer"`
	Model        string `json:"Model"`
	Boot         struct {
		Enabled        string          `json:"BootSourceOverrideEnabled"`
		Target         string          `json:"BootSourceOverrideTarget"`
		Mode           string          `json:"BootSourceOverrideMode"`
		URI            json.RawMessage `json:"HttpBootUri"`
		BootNext       string          `json:"BootNext"`
		BootOrder      []string        `json:"BootOrder"`
		AllowedTargets []string        `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
		AllowedEnabled []string        `json:"BootSourceOverrideEnabled@Redfish.AllowableValues"`
		AllowedModes   []string        `json:"BootSourceOverrideMode@Redfish.AllowableValues"`
		Certificates   struct {
			ID string `json:"@odata.id"`
		} `json:"Certificates"`
		BootOptions struct {
			ID string `json:"@odata.id"`
		} `json:"BootOptions"`
	} `json:"Boot"`
	SecureBoot struct {
		ID string `json:"@odata.id"`
	} `json:"SecureBoot"`
	Bios struct {
		ID string `json:"@odata.id"`
	} `json:"Bios"`
}

func readBoot(api *gofish.APIClient, sys System) (BootSettings, error) {
	resp, err := api.Get(sys.Path)
	var doc bootDocument
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(&doc)
	}
	var header string
	if resp != nil {
		header = resp.Header.Get("ETag")
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return BootSettings{}, systemRead(classify(err))
	}
	if doc.ID != sys.ID || !strings.EqualFold(doc.UUID, sys.UUID) {
		return BootSettings{}, fmt.Errorf("%w: retained System path changed identity", ErrIdentity)
	}
	settings := BootSettings{PowerState: doc.PowerState, OverrideEnabled: doc.Boot.Enabled, OverrideTarget: doc.Boot.Target, OverrideMode: doc.Boot.Mode,
		BootNext: doc.Boot.BootNext, BootOrder: doc.Boot.BootOrder, Manufacturer: doc.Manufacturer, Model: doc.Model,
		AllowedTargets: doc.Boot.AllowedTargets, AllowedEnabled: doc.Boot.AllowedEnabled, AllowedModes: doc.Boot.AllowedModes, etag: doc.ODataEtag}
	if settings.etag == "" {
		settings.etag = header
	}
	if len(settings.BootOrder) > 64 || len(settings.BootNext) > 64 {
		return BootSettings{}, errors.New("redfish: boot order exceeds its bound")
	}
	switch raw := strings.TrimSpace(string(doc.Boot.URI)); raw {
	case "":
		settings.URIState = URIAbsent
	case "null":
		settings.URIState = URINull
	default:
		var value string
		if err := json.Unmarshal(doc.Boot.URI, &value); err != nil || len(value) > 2048 {
			return BootSettings{}, errors.New("redfish: unreadable HttpBootUri")
		}
		settings.URIState, settings.URI = URIValue, value
		if value == "" {
			settings.URIState = URIEmpty
		}
	}
	if doc.Boot.Certificates.ID != "" {
		path, err := cleanPath(doc.Boot.Certificates.ID)
		if err != nil || !strings.HasPrefix(path, sys.Path+"/") {
			return BootSettings{}, fmt.Errorf("%w: boot certificates outside the System", ErrIdentity)
		}
		settings.certificates = path
	}
	if doc.SecureBoot.ID != "" {
		path, err := cleanPath(doc.SecureBoot.ID)
		if err != nil || !strings.HasPrefix(path, sys.Path+"/") {
			return BootSettings{}, fmt.Errorf("%w: SecureBoot outside the System", ErrIdentity)
		}
		settings.secureBoot = path
	}
	for _, linked := range []struct {
		id   string
		into *string
		name string
	}{{doc.Boot.BootOptions.ID, &settings.bootOptions, "BootOptions"}, {doc.Bios.ID, &settings.bios, "Bios"}} {
		if linked.id == "" {
			continue
		}
		path, err := cleanPath(linked.id)
		if err != nil || !strings.HasPrefix(path, sys.Path+"/") {
			return BootSettings{}, fmt.Errorf("%w: %s outside the System", ErrIdentity, linked.name)
		}
		*linked.into = path
	}
	return settings, nil
}

// Secure Boot states as SecureBoot reports them.
const (
	SecureBootEnabled    = "Enabled"
	SecureBootDisabled   = "Disabled"
	SecureBootUnreported = "Unreported"
)

// SecureBoot reads, with GETs only, whether UEFI Secure Boot is on now or
// will be on at the next boot. A System without a SecureBoot resource is
// Unreported.
func (c *Client) SecureBoot(ctx context.Context, sys System) (string, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return "", err
	}
	settings, err := readBoot(api, sys)
	if err != nil {
		return "", err
	}
	if settings.secureBoot == "" {
		return SecureBootUnreported, nil
	}
	var doc struct {
		Enable  *bool  `json:"SecureBootEnable"`
		Current string `json:"SecureBootCurrentBoot"`
	}
	if err := getJSON(api, settings.secureBoot, &doc); err != nil {
		return "", err
	}
	switch {
	case doc.Enable == nil && doc.Current == "":
		return SecureBootUnreported, nil
	case (doc.Enable != nil && *doc.Enable) || doc.Current == SecureBootEnabled:
		return SecureBootEnabled, nil
	}
	return SecureBootDisabled, nil
}

// BootSettings reads the System's boot settings and re-checks its identity.
func (c *Client) BootSettings(ctx context.Context, sys System) (BootSettings, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return BootSettings{}, err
	}
	return readBoot(api, sys)
}

// ClearStyle is how a BMC accepts an HttpBootUri that carries no URI.
type ClearStyle string

const (
	ClearWithNull        ClearStyle = "Null"
	ClearWithEmptyString ClearStyle = "Empty"
)

// HTTPBootURIClearStyle is the style ClearHTTPBoot tries first. This
// model's BMC rejects a null HttpBootUri with 400 and nothing applied, and
// accepts the empty string. Its BMC names the manufacturer either way.
// Every other System gets the schema's null.
func HTTPBootURIClearStyle(manufacturer, model string) ClearStyle {
	manufacturer = strings.TrimSpace(manufacturer)
	msi := strings.EqualFold(manufacturer, "MSI") || strings.EqualFold(manufacturer, "Micro-Star International Co., Ltd.")
	if msi && strings.EqualFold(strings.TrimSpace(model), "CX171-S4056") {
		return ClearWithEmptyString
	}
	return ClearWithNull
}

// ErrBootChanged means the read made just before a boot PATCH did not show
// the settings the caller owns. Nothing was sent.
var ErrBootChanged = errors.New("redfish: boot settings are not the ones this operation owns")

// ErrUnguarded means the System reports no ETag, so a boot PATCH could not
// be made conditional on what was read. Nothing was sent.
var ErrUnguarded = errors.New("redfish: the System reports no ETag for a conditional boot PATCH")

var ErrUnverified = errors.New("redfish: the BMC accepted the boot PATCH and the System could not be read back")

func Unrenderable(err error) bool {
	var status Status
	if errors.As(err, &status) {
		return status.Code >= 500
	}
	return errors.Is(err, errTransport)
}

// SetHTTPBootOnce reads the System and, only if owns accepts that read,
// sends exactly one PATCH arming a one-time UEFI HTTP boot from uri with
// If-Match set to that read's ETag, then reads all four values back. Enabled
// and Mode are always sent: some BMCs reject a Boot PATCH without them. A
// refused precondition or a rejected request is returned, never retried.
func (c *Client) SetHTTPBootOnce(ctx context.Context, sys System, uri string, owns func(BootSettings) bool) error {
	return c.patchBoot(ctx, sys, map[string]any{"BootSourceOverrideEnabled": "Once", "BootSourceOverrideTarget": "UefiHttp", "BootSourceOverrideMode": "UEFI", "HttpBootUri": uri}, owns,
		func(b BootSettings) bool {
			return b.OverrideEnabled == "Once" && b.OverrideTarget == "UefiHttp" && b.OverrideMode == "UEFI" && b.URIState == URIValue && b.URI == uri
		})
}

// ClearHTTPBoot reads the System and, only if owns accepts that read, sends
// one PATCH conditional on its ETag disabling the override in UEFI mode and
// clearing HttpBootUri in the given style, and reads it back. A PATCH
// refused with HTTP 400 applied nothing, so the clear is made once more in
// the other style, after a fresh read that owns must still accept.
func (c *Client) ClearHTTPBoot(ctx context.Context, sys System, style ClearStyle, owns func(BootSettings) bool) error {
	err := c.clearHTTPBoot(ctx, sys, style, owns)
	var refused Status
	if !errors.As(err, &refused) || refused.Code != http.StatusBadRequest {
		return err
	}
	other := ClearWithEmptyString
	if style == ClearWithEmptyString {
		other = ClearWithNull
	}
	retried := c.clearHTTPBoot(ctx, sys, other, owns)
	if errors.Is(retried, ErrBootChanged) {
		return fmt.Errorf("redfish: HttpBootUri clear refused as %s (%w), and the read before a retry no longer showed this operation's settings, so the override may still be armed: %v", style, err, retried)
	}
	if retried != nil {
		return fmt.Errorf("redfish: HttpBootUri clear refused as %s (%w) and as %s: %w", style, err, other, retried)
	}
	return nil
}

func (c *Client) clearHTTPBoot(ctx context.Context, sys System, style ClearStyle, owns func(BootSettings) bool) error {
	var uri any
	switch style {
	case ClearWithNull:
	case ClearWithEmptyString:
		uri = ""
	default:
		return errors.New("redfish: unknown HttpBootUri clear style")
	}
	return c.patchBoot(ctx, sys, map[string]any{"BootSourceOverrideEnabled": "Disabled", "BootSourceOverrideTarget": "None", "BootSourceOverrideMode": "UEFI", "HttpBootUri": uri}, owns,
		func(b BootSettings) bool { return Cleared(b) || ClearedHidingURI(b) })
}

var ErrBootOrderRefused = errors.New("redfish: the BMC refused to let the boot order be changed")

func (c *Client) RestoreBootOrder(ctx context.Context, sys System, order []string, owns func(BootSettings) bool) error {
	return c.patchBoot(ctx, sys, map[string]any{"BootOrder": order}, owns, func(b BootSettings) bool { return slices.Equal(b.BootOrder, order) })
}

// Cleared reports a disabled override with no HTTP boot URI, in UEFI mode
// or in none: a BMC may report no mode for an override that is disabled.
// Its target is None, none, or Cd, Pxe or Hdd: a factory default some BMCs
// keep on an override that is disabled, or what a consumed one-time boot of
// Fleet's own leaves.
func Cleared(b BootSettings) bool {
	return b.OverrideEnabled == "Disabled" && slices.Contains([]string{"None", "", "Cd", "Pxe", "Hdd"}, b.OverrideTarget) && (b.OverrideMode == "UEFI" || b.OverrideMode == "") && b.CarriesNoURI()
}

// ClearedHidingURI reports a disabled override read from a BMC that leaves
// HttpBootUri out of the System while the server is not on: the override
// can no longer boot the server, and whether a URI is still stored cannot be
// read until the server is on. Its target may also be UefiHttp, as a
// consumed one-time HTTP boot leaves it. Cleared never holds for such a
// read.
func ClearedHidingURI(b BootSettings) bool {
	return b.OverrideEnabled == "Disabled" && slices.Contains([]string{"None", "", "Cd", "Pxe", "Hdd", "UefiHttp"}, b.OverrideTarget) &&
		(b.OverrideMode == "UEFI" || b.OverrideMode == "") && b.HidesURI()
}

// HidesURI reports a read with no HttpBootUri taken while the server is not
// on. Some BMCs, an AST2600 among them, report HttpBootUri only while the
// host runs its firmware.
func (b BootSettings) HidesURI() bool { return b.URIState == URIAbsent && b.PowerState != "On" }

// ErrNotApplied means the BMC accepted a boot PATCH and a read made after
// it does not show the settings it sent. NotApplied carries that read.
var ErrNotApplied = errors.New("redfish: boot settings not observed after PATCH")

// NotApplied is ErrNotApplied with the read that did not show the PATCH.
type NotApplied struct{ After BootSettings }

func (e *NotApplied) Error() string        { return ErrNotApplied.Error() }
func (e *NotApplied) Is(target error) bool { return target == ErrNotApplied }

func (c *Client) patchBoot(ctx context.Context, sys System, boot map[string]any, owns, applied func(BootSettings) bool) error {
	api, err := c.connect(ctx)
	if err != nil {
		return err
	}
	before, err := readBoot(api, sys)
	if err != nil {
		return err
	}
	if owns == nil || !owns(before) {
		return ErrBootChanged
	}
	if before.etag == "" {
		return ErrUnguarded
	}
	resp, err := api.PatchWithHeaders(sys.Path, map[string]any{"Boot": boot}, map[string]string{"If-Match": before.etag})
	schemas.DeferredCleanupHTTPResponse(resp)
	if _, sent := boot["BootOrder"]; sent && bootOrderRefused(err) {
		return fmt.Errorf("%w: %w", ErrBootOrderRefused, classify(err))
	}
	if err != nil {
		return classify(err)
	}
	after, err := readBoot(api, sys)
	if Unrenderable(err) {
		return fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if err != nil {
		return err
	}
	if !applied(after) {
		return &NotApplied{After: after}
	}
	return nil
}

func bootOrderRefused(err error) bool {
	var refused *schemas.Error
	if !errors.As(err, &refused) || refused.HTTPReturnedStatusCode != http.StatusBadRequest {
		return false
	}
	named := false
	for _, info := range refused.ExtendedInfos {
		if !strings.HasSuffix(info.MessageID, ".PropertyUnknown") && !strings.HasSuffix(info.MessageID, ".PropertyNotWritable") {
			return false
		}
		named = named || slices.Contains(info.MessageArgs, "BootOrder") ||
			slices.ContainsFunc(info.RelatedProperties, func(path string) bool { return slices.Contains(strings.Split(path, "/"), "BootOrder") })
	}
	return named
}

// BootCertificate is one certificate in a System's HTTPS boot trust store.
type BootCertificate struct {
	ID string `json:"id"`
	// SHA256 is the hex SHA-256 of the certificate's DER encoding.
	SHA256 string `json:"sha256"`

	bundle      []string
	fingerprint string
	hash        crypto.Hash
}

type BootRootListing struct {
	Copies       int
	Unidentified int
}

func (l BootRootListing) Absent() bool { return l.Copies == 0 && l.Unidentified == 0 }

func FindBootRoot(certificates []BootCertificate, root string) (BootRootListing, error) {
	return FindBootRoots(certificates, []string{root})
}

func FindBootRoots(certificates []BootCertificate, roots []string) (BootRootListing, error) {
	if len(roots) == 0 {
		return BootRootListing{}, errors.New("redfish: no boot root to find")
	}
	ders := make([][]byte, 0, len(roots))
	for _, root := range roots {
		der, err := bootCertificateDER(root)
		if err != nil {
			return BootRootListing{}, err
		}
		ders = append(ders, der)
	}
	var listing BootRootListing
	for _, certificate := range certificates {
		matched, unknown := false, false
		for _, der := range ders {
			same, known := certificate.is(der)
			matched, unknown = matched || same, unknown || !known
		}
		switch {
		case matched:
			listing.Copies++
		case unknown:
			listing.Unidentified++
		}
	}
	return listing, nil
}

func (b BootCertificate) is(der []byte) (same, known bool) {
	switch {
	case b.SHA256 != "":
		return b.SHA256 == hexDigest(crypto.SHA256, der), true
	case len(b.bundle) > 0:
		return false, !slices.Contains(b.bundle, hexDigest(crypto.SHA256, der))
	case b.fingerprint != "":
		return b.fingerprint == hexDigest(b.hash, der), true
	}
	return false, false
}

func hexDigest(hash crypto.Hash, der []byte) string {
	sum := hash.New()
	sum.Write(der)
	return hex.EncodeToString(sum.Sum(nil))
}

func certificateFingerprint(value, algorithm string) (string, crypto.Hash) {
	name := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(algorithm)), "TPM_ALG_")
	hash, ok := map[string]crypto.Hash{"SHA1": crypto.SHA1, "SHA256": crypto.SHA256, "SHA384": crypto.SHA384, "SHA512": crypto.SHA512}[strings.NewReplacer("-", "", "_", "").Replace(name)]
	if !ok {
		return "", 0
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(value), ":", ""))
	if err != nil || len(raw) != hash.Size() {
		return "", 0
	}
	return hex.EncodeToString(raw), hash
}

func bundledCertificates(body string) []string {
	var out []string
	rest := []byte(strings.TrimSpace(body))
	for len(rest) > 0 {
		block, after := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil
		}
		out, rest = append(out, hexDigest(crypto.SHA256, block.Bytes)), []byte(strings.TrimSpace(string(after)))
	}
	return out
}

// The bounds of one Boot.Certificates read.
const (
	maxBootCertificates     = 64
	maxBootCertificatePages = 8
)

// BootCertificates lists the System's Boot.Certificates with GETs only,
// following Members@odata.nextLink within the collection. A member that is
// not exactly one PEM certificate has no SHA256: some BMCs drop the body and
// keep a Fingerprint once firmware has taken the certificate. A member that
// cannot be read, or a collection past its bounds, fails the whole read, so a
// certificate the read did not reach is never reported absent.
func (c *Client) BootCertificates(ctx context.Context, sys System) ([]BootCertificate, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	members, err := bootCertificateMembers(api, sys)
	if err != nil {
		return nil, err
	}
	out := make([]BootCertificate, 0, len(members))
	for _, member := range members {
		out = append(out, member.BootCertificate)
	}
	return out, nil
}

type bootCertificateMember struct {
	BootCertificate
	path, etag string
}

func bootCertificateMembers(api *gofish.APIClient, sys System) ([]bootCertificateMember, error) {
	settings, err := readBoot(api, sys)
	if err != nil {
		return nil, err
	}
	if settings.certificates == "" {
		return nil, fmt.Errorf("%w: Boot.Certificates", ErrUnsupported)
	}
	paths, more, err := walkMembers(api, settings.certificates, maxBootCertificates, maxBootCertificatePages)
	switch {
	case errors.Is(err, errOutsideCollection):
		return nil, fmt.Errorf("%w: boot certificate outside the collection", ErrIdentity)
	case err != nil:
		return nil, err
	case more:
		return nil, errors.New("redfish: boot certificate collection exceeds its bound")
	}
	var out []bootCertificateMember
	for _, path := range paths {
		member, err := readBootCertificate(api, path)
		if err != nil {
			return nil, err
		}
		out = append(out, member)
	}
	return out, nil
}

func readBootCertificate(api *gofish.APIClient, path string) (bootCertificateMember, error) {
	resp, err := api.Get(path)
	var doc struct {
		ETag        string `json:"@odata.etag"`
		ID          string `json:"Id"`
		Type        string `json:"CertificateType"`
		String      string `json:"CertificateString"`
		Fingerprint string `json:"Fingerprint"`
		Algorithm   string `json:"FingerprintHashAlgorithm"`
	}
	if err == nil {
		err = json.NewDecoder(resp.Body).Decode(&doc)
	}
	if resp != nil && doc.ETag == "" {
		doc.ETag = resp.Header.Get("ETag")
	}
	schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return bootCertificateMember{}, readAt("member", classify(err))
	}
	member := bootCertificateMember{BootCertificate: BootCertificate{ID: clipID(doc.ID)}, path: path, etag: doc.ETag}
	if strings.TrimSpace(doc.String) == "" {
		if doc.Type == "" || strings.EqualFold(doc.Type, "PEM") {
			member.fingerprint, member.hash = certificateFingerprint(doc.Fingerprint, doc.Algorithm)
		}
		return member, nil
	}
	if sum, err := BootCertificateSHA256(doc.String); err == nil {
		member.SHA256 = sum
	} else {
		member.bundle = bundledCertificates(doc.String)
	}
	return member, nil
}

var ErrDeleteRefused = errors.New("redfish: the BMC refused to delete the certificate")

type BootRootRemoval struct {
	Deleted int
	Staged  int
}

func (c *Client) RemoveBootCertificate(ctx context.Context, sys System, certificate string) (BootRootRemoval, error) {
	var removal BootRootRemoval
	unsent := func(err error) error { return fmt.Errorf("%w: %w", ErrNotSent, err) }
	der, err := bootCertificateDER(certificate)
	if err != nil {
		return removal, unsent(err)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return removal, unsent(err)
	}
	var failed, doubt error
	var last string
	before, settled := 0, map[string]bool{}
	for round := 0; round <= 2*maxBootCertificates; round++ {
		members, err := bootCertificateMembers(api, sys)
		if err != nil && round == 0 {
			return removal, unsent(err)
		}
		if err != nil {
			return removal, errors.Join(failed, doubt, err)
		}
		members = slices.DeleteFunc(members, func(m bootCertificateMember) bool { same, _ := m.is(der); return !same })
		if last != "" && len(members) >= before && slices.ContainsFunc(members, func(m bootCertificateMember) bool { return m.path == last }) {
			settled[last], failed = true, errors.Join(failed, doubt)
		}
		last, doubt, before = "", nil, len(members)
		members = slices.DeleteFunc(members, func(m bootCertificateMember) bool { return settled[m.path] })
		if len(members) == 0 {
			return removal, failed
		}
		last = members[len(members)-1].path
		member, err := readBootCertificate(api, last)
		if err != nil {
			doubt = err
			continue
		}
		if same, _ := member.is(der); !same {
			continue
		}
		staged, err := deleteBootCertificate(api, member)
		var status Status
		switch {
		case staged:
			removal.Staged++
			settled[last], last = true, ""
		case err == nil:
			removal.Deleted++
		case errors.Is(err, ErrPrecondition):
			doubt = err
		case errors.As(err, &status):
			doubt = fmt.Errorf("%w: %w", ErrDeleteRefused, err)
		default:
			return removal, errors.Join(failed, err)
		}
	}
	return removal, errors.Join(failed, doubt, errors.New("redfish: the boot certificates kept changing"))
}

func deleteBootCertificate(api *gofish.APIClient, member bootCertificateMember) (staged bool, err error) {
	headers := map[string]string{}
	if member.etag != "" {
		headers["If-Match"] = member.etag
	}
	resp, err := api.RunRawRequestWithHeaders(http.MethodDelete, member.path, nil, "", headers)
	defer schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		return resetRequired(err), classify(err)
	}
	var answer any
	_ = json.NewDecoder(resp.Body).Decode(&answer)
	return resp.StatusCode == http.StatusAccepted || carriesMessage(answer, "ResetRequired", 0), nil
}

func resetRequired(err error) bool {
	var refused *schemas.Error
	if !errors.As(err, &refused) || refused.HTTPReturnedStatusCode < 400 || refused.HTTPReturnedStatusCode >= 500 {
		return false
	}
	return strings.HasSuffix(refused.Code, ".ResetRequired") ||
		slices.ContainsFunc(refused.ExtendedInfos, func(info schemas.ErrExtendedInfo) bool { return strings.HasSuffix(info.MessageID, ".ResetRequired") })
}

// BootCertificateSHA256 is the hex SHA-256 of the DER encoding of a body
// that is exactly one PEM certificate.
func BootCertificateSHA256(certificate string) (string, error) {
	der, err := bootCertificateDER(certificate)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func bootCertificateDER(certificate string) ([]byte, error) {
	block, rest := pem.Decode([]byte(strings.TrimSpace(certificate)))
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("redfish: a boot certificate is one PEM certificate")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, errors.New("redfish: boot certificate does not parse")
	}
	return block.Bytes, nil
}

// ErrNotSent marks a failure of a write that is known to have sent no
// write: the request was refused or failed before it was sent.
var ErrNotSent = errors.New("redfish: the write was not sent")

// BootCertificateOwner is the UEFI signature owner GUID Fleet sends when a
// BMC will not enroll a boot certificate without one. It names Fleet as the
// agent that enrolled the certificate and is the same on every server, so an
// operator can tell Fleet's entry from a vendor's. It was generated once for
// this purpose and must not change.
const BootCertificateOwner = "BD3E4FBD-506A-4E41-9DB1-1E20ED75F321"

// EnrollBootCertificate adds one PEM certificate to the System's
// Boot.Certificates with a POST of the standard body. A BMC that answers
// HTTP 400 PropertyMissing for Oem/Ami/OwnerGuid, as AMI MegaRAC does, is
// sent the same body once more with BootCertificateOwner; owner reports
// that. No other answer is retried, and no certificate is replaced or
// deleted. A failure before the first POST wraps ErrNotSent. The caller
// reads the collection back.
func (c *Client) EnrollBootCertificate(ctx context.Context, sys System, certificate string) (owner bool, err error) {
	certificate = strings.TrimSpace(certificate)
	unsent := func(err error) error { return fmt.Errorf("%w: %w", ErrNotSent, err) }
	if _, err := BootCertificateSHA256(certificate); err != nil {
		return false, unsent(err)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return false, unsent(err)
	}
	settings, err := readBoot(api, sys)
	if err != nil {
		return false, unsent(err)
	}
	if settings.certificates == "" {
		return false, unsent(fmt.Errorf("%w: Boot.Certificates", ErrUnsupported))
	}
	body := map[string]any{"CertificateString": certificate + "\n", "CertificateType": "PEM"}
	resp, err := api.Post(settings.certificates, body)
	schemas.DeferredCleanupHTTPResponse(resp)
	if ownerRequired(err) {
		owner = true
		body["Oem"] = map[string]any{"Ami": map[string]string{"OwnerGuid": BootCertificateOwner}}
		resp, err = api.Post(settings.certificates, body)
		schemas.DeferredCleanupHTTPResponse(resp)
	}
	return owner, classify(err)
}

// ownerRequired reports the one refusal EnrollBootCertificate answers with
// its owner GUID: HTTP 400 whose error names PropertyMissing for
// Oem/Ami/OwnerGuid.
func ownerRequired(err error) bool {
	var refused *schemas.Error
	if !errors.As(err, &refused) || refused.HTTPReturnedStatusCode != http.StatusBadRequest {
		return false
	}
	missing := func(id, text string, pointers ...string) bool {
		if !strings.HasSuffix(id, ".PropertyMissing") {
			return false
		}
		for _, pointer := range append(pointers, text) {
			if strings.Contains(pointer, "Oem/Ami/OwnerGuid") {
				return true
			}
		}
		return false
	}
	if missing(refused.Code, refused.Message) {
		return true
	}
	for _, info := range refused.ExtendedInfos {
		if missing(info.MessageID, info.Message, append(append([]string(nil), info.MessageArgs...), info.RelatedProperties...)...) {
			return true
		}
	}
	return false
}

func clipID(id string) string {
	if len(id) > 64 {
		return id[:64]
	}
	return id
}
