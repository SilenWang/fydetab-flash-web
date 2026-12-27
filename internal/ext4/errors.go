package ext4

import (
	"errors"
	"fmt"
)

// Sentinel errors. Callers classify failures on these instead of matching
// message text: the page shows a different, actionable sentence for "this is
// not ext4" than for "the loader could not read the block".
var (
	// ErrNotExt4 means no ext4 superblock magic at the partition start.
	ErrNotExt4 = errors.New("ext4: no ext4 superblock")
	// ErrUnsupported means the filesystem uses a feature this reader refuses
	// to guess at (inline_data, bigalloc, meta_bg with a non-zero
	// first_meta_bg, encrypted contents).
	ErrUnsupported = errors.New("ext4: unsupported feature")
	// ErrCorrupt means an on-disk structure failed a consistency check.
	ErrCorrupt = errors.New("ext4: corrupt structure")
	// ErrCancelled means the caller's Cancelled hook returned true.
	ErrCancelled = errors.New("ext4: cancelled")
	// ErrRead means the device could not deliver the bytes.
	ErrRead = errors.New("ext4: device read failed")
	// ErrNotFound means a path component does not exist.
	ErrNotFound = errors.New("ext4: path not found")
)

// ReadError wraps a failed device read with the transfer it was for.
type ReadError struct {
	LBA     uint32
	Sectors int
	Err     error
}

func (e *ReadError) Error() string {
	return fmt.Sprintf("ext4: READ_LBA %d+%d failed: %v", e.LBA, e.Sectors, e.Err)
}

func (e *ReadError) Unwrap() error { return e.Err }

// IsReadError reports whether err came from a device read, including the
// uniform-erase-fill case where the loader answered outside its window.
func IsReadError(err error) bool {
	var re *ReadError
	return errors.As(err, &re) || errors.Is(err, ErrRead)
}

// PathError names the path an error happened at, so a failure deep in the tree
// still says which file was being read.
type PathError struct {
	Path string
	Op   string
	Err  error
}

func (e *PathError) Error() string {
	return fmt.Sprintf("ext4: %s %s: %v", e.Op, e.Path, e.Err)
}

func (e *PathError) Unwrap() error { return e.Err }
