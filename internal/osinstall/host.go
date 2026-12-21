package osinstall

import "io"

// Target is the target disk, opened exclusively for writing. The kernel
// refuses the exclusive open while anything has the disk or a partition
// mounted or held.
type Target interface {
	io.ReaderAt
	io.WriterAt
	// Size is the disk's size from the kernel, in bytes.
	Size() (int64, error)
	// Device is the opened device's number as major:minor, the form of
	// sysfs's dev file.
	Device() (string, error)
	// Sync flushes written data to the device.
	Sync() error
	// FlushBuffers drops the device's buffer cache (BLKFLSBUF), so a read
	// back comes from the device.
	FlushBuffers() error
	// RereadPartitions asks the kernel to read the partition table again
	// (BLKRRPART).
	RereadPartitions() error
	Close() error
}

// Host is every effect on the machine other than commands and reads of
// /sys and /proc.
type Host interface {
	// OpenTarget opens a whole block device exclusively for reading and
	// writing. path must name a block device.
	OpenTarget(path string) (Target, error)
	BlockNode(dev string) (string, error)
	// NVMeIdentify sends Identify with the CNS value to the NVMe
	// controller whose character device is dev, as major:minor, and
	// returns the 4096-byte page it answers.
	NVMeIdentify(dev string, cns uint8) ([]byte, error)
	// Sync flushes every filesystem.
	Sync()
	// PowerOff powers the machine off at once.
	PowerOff() error
}
