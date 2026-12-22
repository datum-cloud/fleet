package sealed

import (
	"bytes"
	"crypto/sha256"
	"testing"
)

// TestPublicUserData: the coordinator and the site each derive the salt, data
// and digest from the operation, so they must be a pure function of it.
func TestPublicUserData(t *testing.T) {
	const operation = "alloc-example-install-1"
	const text = "#cloud-config\nruncmd:\n  - echo \"<a> & 'b'\"\n"
	salt, data, digest := PublicUserData(operation, text)

	want := sha256.Sum256([]byte("fleet-public-user-data/" + operation))
	if !bytes.Equal(salt, want[:]) {
		t.Fatalf("salt %x, want the SHA-256 %x", salt, want)
	}
	if digest != Digest(salt, data) {
		t.Fatalf("digest %s is not that of the salt and data", digest)
	}
	againSalt, againData, againDigest := PublicUserData(operation, text)
	if !bytes.Equal(salt, againSalt) || !bytes.Equal(data, againData) || digest != againDigest {
		t.Fatal("the same operation and text derived different values")
	}
	payload, err := Decode(data)
	if err != nil || payload != (Payload{UserData: text}) {
		t.Fatalf("the data decodes to %+v (%v), want the text alone", payload, err)
	}

	otherSalt, otherData, otherDigest := PublicUserData("alloc-example-install-2", text)
	if bytes.Equal(salt, otherSalt) || digest == otherDigest {
		t.Fatal("another operation derived the same salt or digest")
	}
	if !bytes.Equal(data, otherData) {
		t.Fatal("the data depends on the operation's name")
	}
	if _, _, changed := PublicUserData(operation, text+"\n"); changed == digest {
		t.Fatal("other text derived the same digest")
	}
}
