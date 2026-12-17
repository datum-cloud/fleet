package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeviceHostReport is what a server's own operating system last reported
// about its hardware. It is named after its Device. It is kept apart from
// Device status because Fleet trusts that status for identity, so only BMC
// discovery may write it. A report is evidence to show staff: nothing uses it
// to prove identity or to allow an operation.
type DeviceHostReport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceHostReportSpec `json:"spec"`
}

// HostReportSource is what read the hardware.
type HostReportSource string

const (
	// HostReportSourceRunningOS is the server's installed operating system.
	HostReportSourceRunningOS HostReportSource = "RunningOS"
	// HostReportSourceBootImage is an image Fleet booted on the server.
	HostReportSourceBootImage HostReportSource = "BootImage"
)

type DeviceHostReportSpec struct {
	DeviceRef HostReportDeviceRef `json:"deviceRef"`
	// SystemUUID is the SMBIOS UUID the host read. A reader compares it with
	// the Device's before it shows the report as that server's.
	SystemUUID string           `json:"systemUUID"`
	Source     HostReportSource `json:"source"`
	// ObservedAt is when the host was read, by the writer's clock: a time from
	// a host whose clock runs ahead would block every later report. It never
	// moves back.
	ObservedAt metav1.Time `json:"observedAt"`
	// NetworkPorts are the physical ports the host sees. Nil means they were
	// not read.
	NetworkPorts []HostNetworkPort `json:"networkPorts,omitempty"`
}

// HostReportDeviceRef names one Device. The UID keeps a report from passing to
// a later Device of the same name.
type HostReportDeviceRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// HostNetworkPort is one physical network port. An absent value was not
// reported and is unknown.
type HostNetworkPort struct {
	// Name is the operating system's name for the port.
	Name string `json:"name"`
	// MACAddress is the port's permanent address, which joins it to the
	// Device's recorded and BMC-observed interfaces.
	MACAddress string `json:"macAddress"`
	PCIAddress string `json:"pciAddress,omitempty"`
	// VendorID and DeviceID are the PCI IDs, four lowercase hex digits each.
	VendorID string `json:"vendorID,omitempty"`
	DeviceID string `json:"deviceID,omitempty"`
	// Model is the card's product name, such as the PCI database gives it.
	Model     string `json:"model,omitempty"`
	Driver    string `json:"driver,omitempty"`
	Firmware  string `json:"firmware,omitempty"`
	SpeedMbps int64  `json:"speedMbps,omitempty"`
	// LinkUp is nil when the link state was not read.
	LinkUp *bool `json:"linkUp,omitempty"`
}

type DeviceHostReportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceHostReport `json:"items"`
}

func (in *DeviceHostReport) DeepCopyObject() runtime.Object {
	out := new(DeviceHostReport)
	deepCopy(in, out)
	return out
}

func (in *DeviceHostReportList) DeepCopyObject() runtime.Object {
	out := new(DeviceHostReportList)
	deepCopy(in, out)
	return out
}
