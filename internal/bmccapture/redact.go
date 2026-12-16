package bmccapture

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var vocabulary = words(`
@ odata id type context etag count nextLink Redfish Message Oem AllowableValues ActionInfo Settings SettingsObject ExtendedInfo error code message
redfish v1 $metadata

ServiceRoot Systems ComputerSystem ComputerSystemCollection Managers Manager ManagerCollection Chassis ChassisCollection UpdateService Tasks TaskService
TaskCollection Task Members Bios BootOptions BootOption BootOptionCollection EthernetInterfaces EthernetInterface EthernetInterfaceCollection SecureBoot
Storage StorageCollection Drives Drive Volumes Volume VolumeCollection VirtualMedia VirtualMediaCollection FirmwareInventory SoftwareInventory
SoftwareInventoryCollection Thermal Power Temperatures Fans Certificates LogServices HostInterfaces NetworkProtocol SerialInterfaces AccountService
SessionService Sessions EventService Registries JsonSchemas Processors Memory PCIeDevices SD Self BMC 1U

Id Name Description Manufacturer Model Vendor Product RedfishVersion FirmwareVersion BiosVersion Version Revision SerialNumber SKU PartNumber AssetTag UUID
ServiceEntryPointUUID HostName FQDN MACAddress PermanentMACAddress UserName Password Address Location
IPv4Addresses IPv6Addresses NameServers Status State Health HealthRollup PowerState SystemType ManagerType ChassisType LastResetTime DateTime DateTimeLocalOffset Links
ManagerForServers ManagerForChassis ManagerInChassis ManagedBy ComputerSystems ContainedBy Actions Action target Target title Parameters Required DataType
SupportedValues OperationApplyTimeSupport MaintenanceWindowResource MaintenanceWindowDurationInSeconds Reset ResetType ResetActionInfo InsertMedia EjectMedia
Boot BootNext BootOrder BootOrderPropertySelection BootSourceOverrideEnabled BootSourceOverrideMode BootSourceOverrideTarget
UefiTargetBootSourceOverride HttpBootUri BootOptionReference DisplayName BootOptionEnabled UefiDevicePath AliasBootOrder
SecureBootEnable SecureBootCurrentBoot SecureBootMode
Attributes AttributeRegistry IPv4HTTPSupport IPv6HTTPSupport IPv4PXESupport IPv6PXESupport NetworkStack SMCHTTPBootExistFlag
ProcessorSummary MemorySummary Count CoreCount LogicalProcessorCount TotalSystemMemoryGiB
LinkStatus SpeedMbps FullDuplex AutoNeg InterfaceEnabled MTUSize
CapacityBytes BlockSizeBytes MediaType Protocol EncryptionStatus EncryptionAbility RAIDType VolumeType FailurePredicted PredictedMediaLifeLeftPercent
Image ImageName Inserted WriteProtected ConnectedVia MediaTypes TransferMethod TransferProtocolType
ReadingCelsius Reading ReadingUnits PhysicalContext MemberId SensorNumber UpperThresholdCritical UpperThresholdNonCritical UpperThresholdFatal
TaskState TaskStatus PercentComplete ServiceEnabled Messages MessageId MessageArgs RelatedProperties Severity MessageSeverity Resolution
CommandShell SerialConsole ConnectTypesSupported MaxConcurrentSessions Redundancy Updateable SoftwareId ReleaseDate

On Off PoweringOn PoweringOff Paused Enabled Disabled StandbyOffline StandbySpare Starting Updating Absent Deferring Quiesced UnavailableOffline InTest
Qualified OK Warning Critical None Once Continuous Pxe Floppy Cd Usb Hdd BiosSetup Utilities Diags UefiShell UefiTarget SDCard UefiHttp RemoteDrive
UefiBootNext Recovery Legacy UEFI ForceOn ForceOff ForceRestart GracefulShutdown GracefulRestart PushPowerButton Nmi PowerCycle FullPowerCycle Suspend
Pause Resume ResetAll Immediate OnReset AtMaintenanceWindowStart InMaintenanceWindowOnReset
Physical Virtual RackMount Sled Blade Enclosure Service Management EnclosureManager LinkUp LinkDown NoLink
HDD SSD SMR NVMe SATA SAS PCIe USB RAID0 RAID1 RAID5 RAID6 RAID10 Unencrypted Unlocked Locked CD DVD USBStick Applet URI Stream Upload
New Running Suspended Interrupted Pending Stopping Completed Killed Exception Cancelling Cancelled IPMI SSH Telnet String Boolean Number NumberArray
SetupMode UserMode AuditMode DeployedMode NonVolatile Intake Exhaust CPU SystemBoard PowerSupply Fan RPM Percent NON-EXIST EXIST

Base Success GeneralError InternalError PropertyUnknown PropertyNotWritable PropertyMissing PropertyValueTypeError PropertyValueFormatError
PropertyValueNotInList PropertyValueConflict ActionNotSupported ActionParameterMissing ActionParameterUnknown InsufficientPrivilege NoValidSession
AccessDenied ResourceInUse ResourceMissingAtURI ResourceNotFound ResourceInStandby ServiceTemporarilyUnavailable ServiceInUnknownState
ServiceShuttingDown PreconditionFailed PreconditionRequired MalformedJSON UnrecognizedRequestBody ResourceCannotBeDeleted LockedDuringPOST
`)

var prose = words(`
a an and are as at be been but by can cannot could did do does for from has have if in into is it its may more must no not of on or please so than that
the then there this to too was were when which while will with
accept accepted access account action address allowed already answer application available bad before body boot br busy call center charset check
complete completed connect connection content controller corresponding currently dead denied detected doctype document due during empty end
error exist exists failed failure file forbidden format found function gateway general get h1 h2 handler head html http https index indicated
information internal invalid json length line list lighttpd locked log lua manager memory message method missing moved nginx null object out
p page parameter parse pending permanently post pre present process property provided read redfish refused request requesthandler requested require
required reset resource response restart retry returned see server service session stack state status stopped submitted successfully support supported
system temporarily text thread timed timeout title traceback trying type unable unauthorized unavailable unexpected unknown unrecognized url user
utf valid value values version wait web within write wrong
`)

var versioned = regexp.MustCompile(`^(\d{1,3}|v\d{1,2}(_\d{1,2}_\d{1,2})?)$`)

var bootReference = regexp.MustCompile(`^Boot[0-9A-F]{4}$`)

var identifierKeys = words(`SerialNumber SKU PartNumber AssetTag UUID ServiceEntryPointUUID HostName FQDN MACAddress PermanentMACAddress UserName Password
	Address Location`)

var modelKeys = words(`Manufacturer Model Vendor Product RedfishVersion FirmwareVersion BiosVersion Version Revision`)

var proseKeys = words(`Message message Resolution Description Name code`)

var numberKeys = words(`Members@odata.count Count CoreCount LogicalProcessorCount TotalSystemMemoryGiB SpeedMbps MTUSize CapacityBytes BlockSizeBytes
	PredictedMediaLifeLeftPercent ReadingCelsius Reading UpperThresholdCritical UpperThresholdNonCritical UpperThresholdFatal PercentComplete
	MaxConcurrentSessions MaintenanceWindowDurationInSeconds`)

var sizeKeys = words(`CapacityBytes BlockSizeBytes`)

const maxDigits = 7

var contentTypes = words(`application/json text/html text/plain text/xml application/xml`)

var (
	modelText  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 .,_()/+-]{0,63}$`)
	embedded   = regexp.MustCompile(`(?i)([0-9a-f]{2}[:-]){5}[0-9a-f]{2}|[0-9a-f]{12}|[0-9a-f]{8}-[0-9a-f]{4}-`)
	quad       = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`)
	uuid       = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	mac        = regexp.MustCompile(`(?i)^([0-9a-f]{2}[:-]){5}[0-9a-f]{2}$`)
	bareMAC    = regexp.MustCompile(`(?i)^[0-9a-f]{12}$`)
	notWord    = func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' }
	maxText    = 4096
	plainMarks = ` .,:;()[]<>'"/=-!`
)

func words(list string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.Fields(list) {
		out[word] = true
	}
	return out
}

type redactor struct {
	tokens  map[string]int
	secrets []string
}

func newRedactor(known []string, exchanges []exchange) *redactor {
	r := &redactor{tokens: map[string]int{}}
	for _, value := range known {
		r.secret(value)
	}
	for _, exchange := range exchanges {
		r.collect("", exchange.document)
	}
	return r
}

func (r *redactor) secret(value string) {
	if value = canonical(value); value != "" {
		r.secrets = append(r.secrets, value)
	}
}

func (r *redactor) collect(key string, value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			r.collect(key, item)
		}
	case []any:
		for _, item := range value {
			r.collect(key, item)
		}
	case string:
		if identifierKeys[key] && key != "SKU" && key != "PartNumber" && len(value) > 3 && !vocabulary[value] {
			r.secret(value)
		}
	}
}

func canonical(value string) string {
	return strings.ToLower(strings.NewReplacer(":", "", "-", "", " ", "").Replace(value))
}

func (r *redactor) holdsSecret(value string) bool {
	value = canonical(value)
	for _, secret := range r.secrets {
		if value == secret || len(secret) > 2 && strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

func (r *redactor) token(value string) string {
	key := canonical(value)
	n, ok := r.tokens[key]
	if !ok {
		n = len(r.tokens) + 1
		r.tokens[key] = n
	}
	switch ip := net.ParseIP(value); {
	case uuid.MatchString(value):
		return fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
	case mac.MatchString(value) && n <= 0xffff:
		return fmt.Sprintf("02:00:00:00:%02X:%02X", n>>8, n&0xff)
	case bareMAC.MatchString(value) && n <= 0xffff:
		return fmt.Sprintf("02000000%04X", n)
	case ip != nil && ip.To4() != nil && n <= 254:
		return fmt.Sprintf("192.0.2.%d", n)
	}
	return fmt.Sprintf("redacted-%d", n)
}

func (r *redactor) response(page exchange) Response {
	out := Response{Path: r.path(page.path), Anonymous: page.anonymous, Status: page.answer.Status, Failure: page.failure}
	media, _, _ := strings.Cut(strings.ToLower(page.answer.ContentType), ";")
	if media = strings.TrimSpace(media); contentTypes[media] {
		out.ContentType = media
	} else if media != "" {
		out.ContentType = "other"
	}
	if page.document != nil {
		out.Document = r.value("", page.document)
	} else {
		out.Text = r.prose(string(page.answer.Body))
	}
	return out
}

func (r *redactor) value(key string, value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			name := key
			if !known(key, "@.#") || r.holdsSecret(key) {
				name = r.token(key)
			}
			out[name] = r.value(key, item)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for index, item := range value {
			out[index] = r.value(key, item)
		}
		return out
	case json.Number:
		if numberKeys[key] && (len(value) <= maxDigits || sizeKeys[key]) && !r.holdsSecret(value.String()) {
			return value
		}
		return 0
	case string:
		return r.text(key, value)
	}
	return value
}

func (r *redactor) text(key, value string) string {
	switch {
	case value == "":
		return ""
	case identifierKeys[key]:
		return r.token(value)
	case value == root || strings.HasPrefix(value, root+"/"):
		return r.path(value)
	case r.holdsSecret(value):
		if proseKeys[key] {
			return r.prose(value)
		}
		return r.token(value)
	case vocabulary[value], bootReference.MatchString(value), known(value, ".#"):
		return value
	case modelKeys[key] && modelText.MatchString(value) && !embedded.MatchString(value) && !holdsAddress(value):
		return value
	case proseKeys[key]:
		return r.prose(value)
	}
	return r.token(value)
}

func holdsAddress(value string) bool {
	return slices.ContainsFunc(quad.FindAllString(value, -1), func(match string) bool { return net.ParseIP(match) != nil })
}

func known(value, separators string) bool {
	parts := strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(separators, r) })
	names, numbers := 0, 0
	for _, part := range parts {
		switch {
		case vocabulary[part]:
			names++
		case versioned.MatchString(part):
			numbers++
		default:
			return false
		}
	}
	return names != 0 && numbers <= 3 || numbers == 1 && parts[0] == value
}

func (r *redactor) path(value string) string {
	value, _, query := strings.Cut(value, "?")
	segments := strings.Split(value, "/")
	for index, segment := range segments {
		if segment != "" && (!known(segment, ".#") && !bootReference.MatchString(segment) || r.holdsSecret(segment)) {
			segments[index] = r.token(segment)
		}
	}
	value = strings.Join(segments, "/")
	if query {
		value += "?redacted"
	}
	return value
}

func (r *redactor) prose(value string) string {
	if len(value) > maxText {
		value = value[:maxText]
	}
	fields := strings.Fields(value)
	for index, field := range fields {
		core := strings.TrimFunc(field, notWord)
		plain := strings.Trim(strings.Map(func(r rune) rune {
			if notWord(r) {
				return r
			}
			return -1
		}, field), plainMarks) == ""
		allowed := plain && !r.holdsSecret(field)
		for _, word := range strings.FieldsFunc(field, notWord) {
			allowed = allowed && (vocabulary[word] || prose[strings.ToLower(word)])
		}
		switch {
		case allowed:
		case core == "" || !plain:
			fields[index] = r.token(field)
		default:
			before, after, _ := strings.Cut(field, core)
			fields[index] = before + r.token(core) + after
		}
	}
	return strings.Join(fields, " ")
}
