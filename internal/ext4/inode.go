package ext4

import (
	"encoding/binary"
	"fmt"
	"time"
)

// Inode flags (ext4.h).
const (
	flagIndex       = 0x00001000
	flagHugeFile    = 0x00040000
	flagExtents     = 0x00080000
	flagInlineData  = 0x10000000
	extentHeaderLen = 12
	extentEntryLen  = 12
	extentMagic     = 0xF30A
	maxExtentDepth  = 5
	maxExtentNodes  = 4096
)

// Inode is the part of an ext4 inode this reader uses.
type Inode struct {
	Number uint32 `json:"number"`
	Mode   uint16 `json:"mode"`
	UID    uint32 `json:"uid"`
	GID    uint32 `json:"gid"`
	Size   int64  `json:"size"`
	// Blocks is i_blocks in 512-byte units, as stored.
	Blocks uint64 `json:"blocks512"`
	Flags  uint32 `json:"flags"`
	Links  uint16 `json:"links"`
	// Mtime is seconds since the Unix epoch, from the lower 32 bits the
	// on-disk i_mtime field carries (extra precision is ignored on purpose:
	// the zip timestamp has a 2-second resolution anyway).
	Mtime int64 `json:"mtime"`
	// ExtraIsize is i_extra_isize: how many bytes of the 256-byte inode
	// beyond the 128-byte classic layout are in use.
	ExtraIsize uint16 `json:"extraIsize"`

	iBlockRaw [60]byte
	iBlock    [15]uint32
}

// IsDir reports whether the inode is a directory.
func (in *Inode) IsDir() bool { return in.Mode&0xF000 == ModeDir }

// IsRegular reports whether the inode is a regular file.
func (in *Inode) IsRegular() bool { return in.Mode&0xF000 == ModeRegular }

// IsSymlink reports whether the inode is a symbolic link.
func (in *Inode) IsSymlink() bool { return in.Mode&0xF000 == ModeSymlink }

// Permissions returns the low 12 permission/special bits of the mode.
func (in *Inode) Permissions() uint32 { return uint32(in.Mode) & 0x0FFF }

// ModTime returns the inode's mtime.
func (in *Inode) ModTime() time.Time { return time.Unix(in.Mtime, 0).UTC() }

// Root returns inode 2, the filesystem root.
func (fs *FS) Root() (*Inode, error) { return fs.Inode(rootInodeNumber) }

// Inode reads and decodes one inode by number (1-based).
func (fs *FS) Inode(n uint32) (*Inode, error) {
	if n == 0 || n > fs.super.Inodes {
		return nil, fmt.Errorf("%w: inode %d is outside 1..%d", ErrCorrupt, n, fs.super.Inodes)
	}
	group := (n - 1) / fs.super.InodesPerGrp
	index := uint64((n - 1) % fs.super.InodesPerGrp)
	if group >= uint32(len(fs.groups)) {
		return nil, fmt.Errorf("%w: inode %d maps to group %d, only %d groups exist",
			ErrCorrupt, n, group, len(fs.groups))
	}
	g := fs.groups[group]
	blockSize := uint64(fs.super.BlockSize)
	inodeSize := uint64(fs.super.InodeSize)
	byteOff := index * inodeSize
	target := g.inodeTable + byteOff/blockSize
	if target >= fs.super.Blocks {
		return nil, fmt.Errorf("%w: inode %d table block %d is past the filesystem (%d blocks)",
			ErrCorrupt, n, target, fs.super.Blocks)
	}
	blk, err := fs.block(target)
	if err != nil {
		return nil, err
	}
	off := int(byteOff % blockSize)
	if off+int(inodeSize) > len(blk) {
		return nil, fmt.Errorf("%w: inode %d crosses a block boundary", ErrCorrupt, n)
	}
	return decodeInode(n, blk[off:off+int(inodeSize)])
}

func decodeInode(n uint32, raw []byte) (*Inode, error) {
	if len(raw) < 128 {
		return nil, fmt.Errorf("%w: inode %d is %d bytes", ErrCorrupt, n, len(raw))
	}
	in := &Inode{
		Number: n,
		Mode:   le16(raw[0:2]),
		UID:    uint32(le16(raw[2:4])) | uint32(le16(raw[120:122]))<<16,
		GID:    uint32(le16(raw[24:26])) | uint32(le16(raw[122:124]))<<16,
		Size:   int64(le32(raw[4:8])),
		Mtime:  int64(le32(raw[16:20])),
		Links:  le16(raw[26:28]),
		Blocks: uint64(le32(raw[28:32])) | uint64(le16(raw[116:118]))<<32,
		Flags:  le32(raw[32:36]),
	}
	copy(in.iBlockRaw[:], raw[40:100])
	for i := 0; i < 15; i++ {
		in.iBlock[i] = binary.LittleEndian.Uint32(raw[40+i*4 : 44+i*4])
	}
	if len(raw) >= 130 {
		in.ExtraIsize = le16(raw[128:130])
	}
	// Regular files store the upper 32 bits of the size in i_size_high
	// (i_dir_acl); directories only ever use i_size_lo.
	if in.Mode&0xF000 == ModeRegular || in.Mode&0xF000 == ModeSymlink {
		in.Size |= int64(le32(raw[108:112])) << 32
	}
	if in.Size < 0 {
		return nil, fmt.Errorf("%w: inode %d has a negative size", ErrCorrupt, n)
	}
	return in, nil
}

// --- extents ----------------------------------------------------------------

// extent is one leaf of an inode's extent tree.
type extent struct {
	Logical   uint32
	Physical  uint64
	Length    uint32
	Unwritten bool
}

// usesExtents reports whether the inode's block map is an extent tree.
func (in *Inode) usesExtents() bool { return in.Flags&flagExtents != 0 }

// Extents returns the inode's extent runs in logical order. An inode without
// the EXTENTS flag has none: its data is mapped through the direct/indirect
// pointers instead.
func (fs *FS) Extents(in *Inode) ([]extent, error) {
	if !in.usesExtents() {
		return nil, nil
	}
	if in.Flags&flagInlineData != 0 {
		return nil, fmt.Errorf("%w: inline_data inode %d", ErrUnsupported, in.Number)
	}
	node := make([]byte, fs.super.BlockSize)
	copy(node, in.iBlockRaw[:])
	var out []extent
	budget := maxExtentNodes
	if err := fs.walkExtentNode(node, maxExtentDepth, &out, &budget); err != nil {
		return nil, &PathError{Path: fmt.Sprintf("inode %d", in.Number), Op: "extents", Err: err}
	}
	return out, nil
}

func (fs *FS) walkExtentNode(node []byte, depthLimit int, out *[]extent, budget *int) error {
	if *budget <= 0 {
		return fmt.Errorf("%w: extent tree has too many nodes", ErrCorrupt)
	}
	*budget--
	if len(node) < extentHeaderLen {
		return fmt.Errorf("%w: extent header is %d bytes", ErrCorrupt, len(node))
	}
	if magic := le16(node[0:2]); magic != extentMagic {
		return fmt.Errorf("%w: extent header magic 0x%04X", ErrCorrupt, magic)
	}
	entries := int(le16(node[2:4]))
	depth := int(le16(node[6:8]))
	if entries < 0 || extentHeaderLen+entries*extentEntryLen > len(node) {
		return fmt.Errorf("%w: extent header claims %d entries in a %d-byte node", ErrCorrupt, entries, len(node))
	}
	if depth > depthLimit {
		return fmt.Errorf("%w: extent tree depth %d exceeds %d", ErrCorrupt, depth, depthLimit)
	}
	for i := 0; i < entries; i++ {
		ent := node[extentHeaderLen+i*extentEntryLen : extentHeaderLen+(i+1)*extentEntryLen]
		if depth == 0 {
			logical := le32(ent[0:4])
			rawLen := le16(ent[4:6])
			unwritten := false
			length := uint32(rawLen)
			if rawLen > 32768 {
				unwritten = true
				length = uint32(rawLen) - 32768
			}
			phys := uint64(le32(ent[8:12])) | uint64(le16(ent[6:8]))<<32
			if length == 0 {
				continue
			}
			*out = append(*out, extent{Logical: logical, Physical: phys, Length: length, Unwritten: unwritten})
			continue
		}
		child := uint64(le32(ent[4:8])) | uint64(le16(ent[8:10]))<<32
		blk, err := fs.block(child)
		if err != nil {
			return err
		}
		if err := fs.walkExtentNode(blk, depthLimit-1, out, budget); err != nil {
			return err
		}
	}
	return nil
}

// --- legacy block map -------------------------------------------------------

// mapIndirect translates a logical block through the inode's direct and
// indirect pointers. A zero pointer is a hole.
func (fs *FS) mapIndirect(in *Inode, logical uint64) (phys uint64, hole bool, err error) {
	ptrs := uint64(fs.super.BlockSize) / 4
	if logical < 12 {
		p := in.iBlock[logical]
		if p == 0 {
			return 0, true, nil
		}
		return uint64(p), false, nil
	}
	n := logical - 12
	if n < ptrs {
		p, err := fs.indirectPtr(uint64(in.iBlock[12]), n)
		if err != nil || p == 0 {
			return p, p == 0 && err == nil, err
		}
		return p, false, nil
	}
	n -= ptrs
	if n < ptrs*ptrs {
		first, err := fs.indirectPtr(uint64(in.iBlock[13]), n/ptrs)
		if err != nil {
			return 0, false, err
		}
		if first == 0 {
			return 0, true, nil
		}
		p, err := fs.indirectPtr(first, n%ptrs)
		if err != nil || p == 0 {
			return p, p == 0 && err == nil, err
		}
		return p, false, nil
	}
	n -= ptrs * ptrs
	if n < ptrs*ptrs*ptrs {
		first, err := fs.indirectPtr(uint64(in.iBlock[14]), n/(ptrs*ptrs))
		if err != nil {
			return 0, false, err
		}
		if first == 0 {
			return 0, true, nil
		}
		second, err := fs.indirectPtr(first, (n/ptrs)%ptrs)
		if err != nil {
			return 0, false, err
		}
		if second == 0 {
			return 0, true, nil
		}
		p, err := fs.indirectPtr(second, n%ptrs)
		if err != nil || p == 0 {
			return p, p == 0 && err == nil, err
		}
		return p, false, nil
	}
	return 0, false, fmt.Errorf("%w: inode %d logical block %d is past the triple-indirect limit",
		ErrCorrupt, in.Number, logical)
}

func (fs *FS) indirectPtr(block, index uint64) (uint64, error) {
	if block == 0 {
		return 0, nil
	}
	blk, err := fs.block(block)
	if err != nil {
		return 0, err
	}
	ptrs := uint64(len(blk)) / 4
	if index >= ptrs {
		return 0, fmt.Errorf("%w: indirect index %d in a block of %d pointers", ErrCorrupt, index, ptrs)
	}
	return uint64(le32(blk[index*4 : index*4+4])), nil
}

// ReadLink returns a symlink's target. Fast symlinks keep the target inline in
// i_block; slow ones store it in data blocks.
func (fs *FS) ReadLink(in *Inode) (string, error) {
	if !in.IsSymlink() {
		return "", fmt.Errorf("ext4: inode %d is not a symlink", in.Number)
	}
	if in.Size > 65536 {
		return "", fmt.Errorf("%w: symlink inode %d claims %d bytes", ErrCorrupt, in.Number, in.Size)
	}
	if in.Blocks == 0 && in.Flags&(flagExtents|flagInlineData) == 0 && in.Size <= 60 {
		return string(in.iBlockRaw[:in.Size]), nil
	}
	data, err := fs.ReadFile(in)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
