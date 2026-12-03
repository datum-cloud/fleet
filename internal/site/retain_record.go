package site

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

func (store *Store) RetainRecord(device string, fence int64, collection, name string, value any, current func() error) error {
	if !validRecordName(collection) || !validRecordName(name) || current == nil {
		return errors.New("site: immutable retention requires a valid record and current authority")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return store.locked(device, func(state *deviceState) (bool, error) {
		if state.Fence != fence {
			return false, ErrStaleFence
		}
		if err := current(); err != nil {
			return false, err
		}
		directory := filepath.Join(store.deviceDir(device), collection)
		existing, err := os.ReadFile(filepath.Join(directory, name+".json"))
		if err == nil {
			if !bytes.Equal(existing, raw) {
				return false, errors.New("site: immutable record conflicts with retained inputs")
			}
			if err := syncPath(directory); err != nil {
				return false, err
			}
			return false, syncPath(store.deviceDir(device))
		}
		if !os.IsNotExist(err) {
			return false, err
		}
		if err := os.MkdirAll(directory, 0700); err != nil {
			return false, err
		}
		if err := writeAtomic(directory, name+".json", json.RawMessage(raw)); err != nil {
			return false, err
		}
		return false, syncPath(store.deviceDir(device))
	})
}
