package ext4

import (
	"fmt"
	"io"
	"sort"
	"strings"
)

// Directory entry file types (ext4_dir_entry_2.file_type).
const (
	FTUnknown uint8 = 0
	FTRegular uint8 = 1
	FTDir     uint8 = 2
	FTChar    uint8 = 3
	FTBlock   uint8 = 4
	FIFO      uint8 = 5
	FTSocket  uint8 = 6
	FTSymlink uint8 = 7
)

// DirEntry is one name in a directory.
type DirEntry struct {
	Inode    uint32 `json:"inode"`
	Name     string `json:"name"`
	FileType uint8  `json:"fileType"`
}

const (
	minDirEntryLen = 8
	// dirEntryLimit bounds one directory's entry count; a corrupt rec_len loop
	// cannot spin forever.
	dirEntryLimit = 200000
)

// ReadDir lists a directory's entries in on-disk order, without "." and "..".
// The directory's data blocks are read once; htree index blocks need no
// special handling because their leaf blocks carry the same linear records
// and the index block's own records are skipped by their rec_len.
func (fs *FS) ReadDir(in *Inode) ([]DirEntry, error) {
	if !in.IsDir() {
		return nil, fmt.Errorf("ext4: inode %d is not a directory", in.Number)
	}
	if in.Size < 0 || in.Size > 64<<20 {
		return nil, fmt.Errorf("%w: directory inode %d size %d", ErrCorrupt, in.Number, in.Size)
	}
	f, err := fs.OpenFile(in)
	if err != nil {
		return nil, err
	}
	blockSize := int(fs.super.BlockSize)
	hasFileType := fs.super.Features.Incompat&incompatFiletype != 0
	var out []DirEntry
	seen := map[string]bool{}

	buf := make([]byte, blockSize)
	for {
		n, rerr := io.ReadFull(f, buf)
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			if n <= 0 {
				break
			}
		} else if rerr != nil {
			return nil, rerr
		}
		blk := buf[:n]
		for off := 0; off+minDirEntryLen <= len(blk); {
			ino := le32(blk[off : off+4])
			recLen := int(le16(blk[off+4 : off+6]))
			if recLen < minDirEntryLen || recLen%4 != 0 || off+recLen > len(blk) {
				// A zero rec_len at the first half of a block can mean a hole
				// (sparse directory block); anything else is corruption. In
				// both cases the rest of this block cannot be parsed safely.
				if recLen == 0 && off == 0 {
					break
				}
				return nil, fmt.Errorf("%w: directory inode %d has rec_len %d at block offset %d (block size %d)",
					ErrCorrupt, in.Number, recLen, off, len(blk))
			}
			var nameLen int
			var fileType uint8
			if hasFileType {
				nameLen = int(blk[off+6])
				fileType = blk[off+7]
			} else {
				nameLen = int(le16(blk[off+6 : off+8]))
			}
			if nameLen <= 0 || off+minDirEntryLen+nameLen > off+recLen {
				off += recLen
				continue
			}
			name := string(blk[off+minDirEntryLen : off+minDirEntryLen+nameLen])
			off += recLen
			if ino == 0 || name == "." || name == ".." {
				continue
			}
			if !validName(name) {
				return nil, fmt.Errorf("%w: directory inode %d contains an unusable name %q",
					ErrCorrupt, in.Number, name)
			}
			if seen[name] {
				return nil, fmt.Errorf("%w: directory inode %d lists %q twice", ErrCorrupt, in.Number, name)
			}
			seen[name] = true
			out = append(out, DirEntry{Inode: ino, Name: name, FileType: fileType})
			if len(out) > dirEntryLimit {
				return nil, fmt.Errorf("%w: directory inode %d has more than %d entries",
					ErrCorrupt, in.Number, dirEntryLimit)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
	}
	return out, nil
}

// validName rejects names that cannot be represented as a single zip path
// component. ext4 names are arbitrary bytes; '/' and NUL are illegal by
// construction, and the dots are handled by the caller.
func validName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\x00") {
		return false
	}
	return true
}

// Lookup resolves one name in a directory.
func (fs *FS) Lookup(dir *Inode, name string) (*Inode, error) {
	if !dir.IsDir() {
		return nil, fmt.Errorf("ext4: inode %d is not a directory", dir.Number)
	}
	entries, err := fs.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name == name {
			return fs.Inode(e.Inode)
		}
	}
	return nil, &PathError{Path: name, Op: "lookup", Err: ErrNotFound}
}

// ResolvePath resolves an absolute path (e.g. "/thoriumos-debug-logs/logs") by
// plain component lookup. Symlinks are not followed: a log tree may contain a
// link pointing anywhere, and following it would let the export escape the
// requested subtree. Path components "." and ".." are rejected.
func (fs *FS) ResolvePath(path string) (*Inode, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("ext4: path %q is not absolute", path)
	}
	cur, err := fs.Root()
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			return nil, fmt.Errorf("ext4: path %q contains %q", path, part)
		}
		next, err := fs.Lookup(cur, part)
		if err != nil {
			return nil, &PathError{Path: path, Op: "resolve", Err: err}
		}
		cur = next
	}
	return cur, nil
}

// DirNames returns a directory's entry names sorted lexically; a convenience
// for reports and tests.
func (fs *FS) DirNames(in *Inode) ([]string, error) {
	entries, err := fs.ReadDir(in)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name)
	}
	sort.Strings(out)
	return out, nil
}
