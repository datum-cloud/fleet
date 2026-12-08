package osinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	userDataPath    = seedDir + "/user-data"
	cloudInitPath   = "usr/bin/cloud-init"
	defaultUserData = "#cloud-config\n{}\n"
)

type bootstrapPayload struct {
	UserData string `json:"userData"`
}

func bootstrapUserData(bootstrap *httpsboot.BootstrapConfig) ([]byte, error) {
	if bootstrap == nil {
		return nil, nil
	}
	if !bootstrap.Matches() {
		return nil, refuse(CodeBootstrapDigest, errors.New("the bootstrap data does not hash to the config's digest"))
	}
	var payload bootstrapPayload
	if err := json.Unmarshal(bootstrap.Data, &payload); err != nil || payload.UserData == "" {
		return nil, refuse(CodeBootstrapUndecodable, errors.New("the bootstrap data is not a payload holding only user-data"))
	}
	if canonical, err := json.Marshal(payload); err != nil || !bytes.Equal(canonical, bootstrap.Data) {
		return nil, refuse(CodeBootstrapUndecodable, errors.New("the bootstrap data is not a payload holding only user-data"))
	}
	return []byte(payload.UserData), nil
}

func (in *Installer) readBackUserData(ctx context.Context, want []byte, target disk, image stagedImage) (err error) {
	if err := in.mountRoot(ctx, target, image, "-o", "ro"); err != nil {
		return err
	}
	defer func() {
		if unmountErr := in.unmountRoot(ctx); unmountErr != nil && err == nil {
			err = unmountErr
		}
	}()
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return refuse(CodeBootstrapReadback, err)
	}
	defer root.Close()
	got, err := root.ReadFile(userDataPath)
	if err != nil {
		return refuse(CodeBootstrapReadback, err)
	}
	if !bytes.Equal(got, want) {
		return refuse(CodeBootstrapReadback, errors.New("user-data on the installed root differs from the bootstrap data"))
	}
	in.logf("bootstrap user-data read back from the installed root")
	return nil
}

func clearUserData(root *os.Root) error {
	if _, err := root.Lstat(userDataPath); os.IsNotExist(err) {
		return nil
	}
	if err := root.WriteFile(userDataPath, []byte(defaultUserData), 0o600); err != nil {
		return err
	}
	got, err := root.ReadFile(userDataPath)
	if err != nil {
		return err
	}
	if string(got) != defaultUserData {
		return errors.New("user-data still holds data after it was cleared")
	}
	return nil
}
