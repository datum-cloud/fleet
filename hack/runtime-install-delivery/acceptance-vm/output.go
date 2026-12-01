package acceptancevm

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func PrepareOutput(directory string, diskBytes int64) (string, error) {
	if !safePath(directory) || directory == "/" || diskBytes < 1 || diskBytes > 64<<30 {
		return "", errors.New("fresh absolute output directory and bounded disk size required")
	}
	parentPath := filepath.Dir(directory)
	resolved, err := filepath.EvalSymlinks(parentPath)
	if err != nil || resolved != parentPath {
		return "", errors.New("output parent must exist without symlink components")
	}
	parent, err := os.OpenRoot(parentPath)
	if err != nil {
		return "", errors.New("output parent unavailable")
	}
	defer parent.Close()
	info, err := parent.Stat(".")
	if err != nil {
		return "", errors.New("output parent unavailable")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("output parent must be owner-private and owned by this user")
	}
	name := filepath.Base(directory)
	if err := parent.Mkdir(name, 0700); err != nil {
		return "", errors.New("output directory must be fresh; creation failed")
	}
	output, err := parent.OpenRoot(name)
	if err != nil {
		return "", errors.New("new output directory unavailable; retained for inspection")
	}
	defer output.Close()
	disk, err := output.OpenFile("disk.raw", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", errors.New("exclusive disk creation failed; output retained")
	}
	resizeErr := disk.Truncate(diskBytes)
	syncErr := disk.Sync()
	closeErr := disk.Close()
	if resizeErr != nil || syncErr != nil || closeErr != nil {
		return "", errors.New("sparse disk preparation failed; output retained")
	}
	return filepath.Join(directory, "disk.raw"), nil
}
