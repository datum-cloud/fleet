package v1alpha1

import (
	"encoding/json"
	"testing"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func TestMachineStatusAddressesSchema(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	status := func(addresses ...MachineAddress) map[string]any {
		data, err := json.Marshal(MachineStatus{Addresses: addresses})
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	valid := status(
		MachineAddress{Address: "203.0.113.10", PrefixLength: 24, Family: "IPv4", Primary: true},
		MachineAddress{Address: "2001:db8::10", PrefixLength: 64, Family: "IPv6"},
	)
	if errs := validateObject(t, crd, machineWithStatus(valid), nil); len(errs) > 0 {
		t.Fatalf("addresses rejected: %v", errs.ToAggregate())
	}
	for name, address := range map[string]MachineAddress{
		"unknown family":  {Address: "203.0.113.10", PrefixLength: 24, Family: "inet"},
		"prefix too long": {Address: "2001:db8::10", PrefixLength: 129, Family: "IPv6"},
	} {
		if errs := validateObject(t, crd, machineWithStatus(status(address)), nil); len(errs) == 0 {
			t.Errorf("%s accepted", name)
		}
	}
}

// datumctl get machines shows the server's primary host address, which
// Fleet sorts first, next to the network owner's attachment address.
func TestMachinePrinterColumnsShowHostAddress(t *testing.T) {
	crd := loadCRDs(t)["machines.metal.datumapis.com"]
	var found *extensionsv1.CustomResourceColumnDefinition
	for i, column := range crd.Spec.Versions[0].AdditionalPrinterColumns {
		if column.Name == "Host Address" {
			found = &crd.Spec.Versions[0].AdditionalPrinterColumns[i]
		}
	}
	if found == nil || found.JSONPath != ".status.addresses[0].address" || found.Priority != 0 {
		t.Fatalf("Host Address column = %#v, want .status.addresses[0].address at priority 0", found)
	}
}
