package ext4

import (
	"fmt"
	"io"
)

// maxReadFileBytes caps ReadFile so a corrupt size field cannot make the
// reader allocate the partition. Streaming callers use OpenFile instead and
// are bounded by the caller's own budget.
const maxReadFileBytes = 256 << 20

// File streams one inode's contents in logical order. It implements io.Reader.
type File struct {
	fs      *FS
	inode   *Inode
	runs    []extent
	usesExt bool
	pos     int64
}

// OpenFile prepares a reader over an inode. For extent-mapped inodes the
// extent tree is parsed once here; indirect-mapped inodes are translated per
// block through the cached pointer blocks.
func (fs *FS) OpenFile(in *Inode) (*File, error) {
	f := &File{fs: fs, inode: in}
	if in.Flags&flagInlineData != 0 {
		return nil, fmt.Errorf("%w: inline_data inode %d", ErrUnsupported, in.Number)
	}
	if in.Flags&flagExtents != 0 {
		runs, err := fs.Extents(in)
		if err != nil {
			return nil, err
		}
		f.runs = runs
		f.usesExt = true
	}
	return f, nil
}

// Size returns the inode size in bytes.
func (f *File) Size() int64 { return f.inode.Size }

// Read fills p with the next bytes of the file, returning io.EOF at the end.
func (f *File) Read(p []byte) (int, error) {
	want := int64(len(p))
	remaining := f.inode.Size - f.pos
	if remaining <= 0 {
		return 0, io.EOF
	}
	if want > remaining {
		want = remaining
	}
	if want <= 0 {
		return 0, nil
	}
	blockSize := int64(f.fs.super.BlockSize)
	total := 0
	for int64(total) < want {
		logical := uint64(f.pos / blockSize)
		inBlock := int(f.pos % blockSize)
		n := int64(len(p)) - int64(total)
		if n > blockSize-int64(inBlock) {
			n = blockSize - int64(inBlock)
		}
		if left := f.inode.Size - f.pos; n > left {
			n = left
		}
		if n <= 0 {
			break
		}
		phys, hole, unwritten, err := f.resolve(logical)
		if err != nil {
			return total, err
		}
		if hole || unwritten {
			for i := int64(0); i < n; i++ {
				p[total+int(i)] = 0
			}
		} else {
			blk, err := f.fs.block(phys)
			if err != nil {
				return total, err
			}
			copy(p[total:total+int(n)], blk[inBlock:inBlock+int(n)])
		}
		total += int(n)
		f.pos += n
		f.fs.mu.Lock()
		f.fs.stats.FileBytes += n
		f.fs.mu.Unlock()
	}
	return total, nil
}

// resolve maps a logical block to a physical one and says whether it is a hole
// or an unwritten extent (both read as zeroes).
func (f *File) resolve(logical uint64) (phys uint64, hole, unwritten bool, err error) {
	if f.usesExt {
		for i := range f.runs {
			r := &f.runs[i]
			if uint64(r.Logical) <= logical && logical < uint64(r.Logical)+uint64(r.Length) {
				return r.Physical + (logical - uint64(r.Logical)), false, r.Unwritten, nil
			}
		}
		return 0, true, false, nil
	}
	p, hole, err := f.fs.mapIndirect(f.inode, logical)
	if err != nil {
		return 0, false, false, err
	}
	return p, hole, false, nil
}

// ReadFile reads an inode's whole content into memory.
func (fs *FS) ReadFile(in *Inode) ([]byte, error) {
	if in.Size < 0 || in.Size > maxReadFileBytes {
		return nil, fmt.Errorf("%w: inode %d size %d exceeds the %d-byte limit",
			ErrUnsupported, in.Number, in.Size, maxReadFileBytes)
	}
	f, err := fs.OpenFile(in)
	if err != nil {
		return nil, err
	}
	out := make([]byte, int(in.Size))
	n, err := io.ReadFull(f, out)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	if int64(n) != in.Size {
		return nil, fmt.Errorf("%w: inode %d returned %d of %d bytes", ErrCorrupt, in.Number, n, in.Size)
	}
	return out, nil
}
