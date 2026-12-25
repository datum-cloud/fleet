package creatorwebhook

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// governed is every kind whose creator the webhook checks. A new operation
// kind is added here and to Resources.
var governed = []string{
	"deviceinstallations", "devicewipes", "devicepoweroperations",
	"devicecommissionings", "devicecommissioningplans", "devicecommissioningplanapprovals", "devicediskwipes", "devicebmcresets", "devicemanagementsessions",
	"devicereleaserecoveries", "devicewiperequests",
}

// TestEveryOperationKindIsGoverned requires the webhook's resource list to
// name every kind except DeviceCustody and CleaningPolicy, so a new kind
// cannot ship with an unchecked creator. TestPackagedResourcesMatch keeps the
// packaged webhook and standalone's policy in step with the list.
func TestEveryOperationKindIsGoverned(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var kinds []string
	for _, document := range documents(t, filepath.Join(root, "config", "components", "device-operations", "crds", "fleet.datumapis.com.yaml")) {
		var crd extensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(document, &crd); err != nil {
			t.Fatal(err)
		}
		if crd.Spec.Names.Kind != "DeviceCustody" && crd.Spec.Names.Kind != "CleaningPolicy" {
			kinds = append(kinds, crd.Spec.Names.Plural)
		}
	}
	want := slices.Sorted(slices.Values(governed))
	if got := slices.Sorted(slices.Values(kinds)); !slices.Equal(got, want) {
		t.Fatalf("the custody CRDs define %v, want %v", got, want)
	}
	if got := slices.Sorted(slices.Values(Resources)); !slices.Equal(got, want) {
		t.Fatalf("Resources = %v, want %v", got, want)
	}
}

func documents(t *testing.T, path string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var out [][]byte
	for {
		document, err := reader.Read()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(document)) != 0 {
			out = append(out, document)
		}
	}
}
