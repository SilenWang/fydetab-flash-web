package ext4

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"os"
	"strings"
	"testing"
)

// --- a synthetic block device ----------------------------------------------

// blockReader serves a byte image as 512-byte sectors, so the unit tests can
// build the exact on-disk structures they want to exercise without invoking
// mkfs.
type blockReader struct {
	data  []byte
	block int // block size the image is laid out in
}

func (r *blockReader) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	off := int64(lba) * 512
	end := off + int64(sectors)*512
	if off < 0 || end > int64(len(r.data)) {
		return nil, os.ErrInvalid
	}
	out := make([]byte, end-off)
	copy(out, r.data[off:end])
	return out, nil
}

func newSyntheticFS(t *testing.T, blockSize int, blocks int) (*FS, *blockReader, []byte) {
	t.Helper()
	data := make([]byte, blocks*blockSize)
	dev := &blockReader{data: data, block: blockSize}
	fs := &FS{
		dev:   dev,
		opts:  Options{BlockCacheBytes: 1 << 20, MaxTransferSectors: 128}.normalize(),
		super: Superblock{BlockSize: blockSize, Blocks: uint64(blocks), Inodes: 64, InodesPerGrp: 16},
		cache: map[uint64]*list.Element{},
		lru:   list.New(),
	}
	return fs, dev, data
}

func putBlock(t *testing.T, dev *blockReader, block int, content []byte) {
	t.Helper()
	if len(content) > dev.block {
		t.Fatalf("block content %d exceeds block size %d", len(content), dev.block)
	}
	copy(dev.data[block*dev.block:(block+1)*dev.block], content)
}

// --- extent trees -----------------------------------------------------------

func extentLeaf(entries ...extentEntry) []byte {
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint16(b[0:2], extentMagic)
	binary.LittleEndian.PutUint16(b[2:4], uint16(len(entries)))
	binary.LittleEndian.PutUint16(b[4:6], 4)
	binary.LittleEndian.PutUint16(b[6:8], 0)
	for i, e := range entries {
		off := extentHeaderLen + i*extentEntryLen
		binary.LittleEndian.PutUint32(b[off:], e.logical)
		binary.LittleEndian.PutUint16(b[off+4:], e.rawLen())
		binary.LittleEndian.PutUint16(b[off+6:], uint16(e.physical>>32))
		binary.LittleEndian.PutUint32(b[off+8:], uint32(e.physical))
	}
	return b
}

type extentEntry struct {
	logical   uint32
	length    uint16
	physical  uint64
	unwritten bool
}

func (e extentEntry) rawLen() uint16 {
	if e.unwritten {
		return e.length + 32768
	}
	return e.length
}

func extentIndex(entries ...struct {
	logical uint32
	child   uint64
}) []byte {
	b := make([]byte, 4096)
	binary.LittleEndian.PutUint16(b[0:2], extentMagic)
	binary.LittleEndian.PutUint16(b[2:4], uint16(len(entries)))
	binary.LittleEndian.PutUint16(b[4:6], 4)
	binary.LittleEndian.PutUint16(b[6:8], 1)
	for i, e := range entries {
		off := extentHeaderLen + i*extentEntryLen
		binary.LittleEndian.PutUint32(b[off:], e.logical)
		binary.LittleEndian.PutUint32(b[off+4:], uint32(e.child))
		binary.LittleEndian.PutUint16(b[off+8:], uint16(e.child>>32))
	}
	return b
}

func inodeWithIBlock(iblock []byte) *Inode {
	in := &Inode{Number: 7, Mode: ModeRegular, Size: 3 * 4096, Flags: flagExtents}
	copy(in.iBlockRaw[:], iblock[:60])
	for i := 0; i < 15; i++ {
		in.iBlock[i] = binary.LittleEndian.Uint32(iblock[i*4 : i*4+4])
	}
	return in
}

func TestExtentTreeDepthOneAndUnwritten(t *testing.T) {
	fs, dev, _ := newSyntheticFS(t, 4096, 32)
	leaf := extentLeaf(
		extentEntry{logical: 0, length: 1, physical: 7},
		extentEntry{logical: 1, length: 2, physical: 9, unwritten: true},
	)
	putBlock(t, dev, 6, leaf)
	root := extentIndex(struct {
		logical uint32
		child   uint64
	}{logical: 0, child: 6})
	in := inodeWithIBlock(root)
	in.Size = 3 * 4096

	runs, err := fs.Extents(in)
	if err != nil {
		t.Fatalf("Extents: %v", err)
	}
	if len(runs) != 2 || runs[1].Unwritten != true || runs[1].Length != 2 {
		t.Fatalf("runs %+v", runs)
	}
	// Block 7 has real bytes, 9..10 are unwritten (zeroes).
	putBlock(t, dev, 7, bytes.Repeat([]byte{0xAB}, 4096))
	f, err := fs.OpenFile(in)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	out := make([]byte, 3*4096)
	if _, err := f.Read(out); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(out[:4096], bytes.Repeat([]byte{0xAB}, 4096)) {
		t.Errorf("first block was not read from its extent")
	}
	if !bytes.Equal(out[4096:], make([]byte, 2*4096)) {
		t.Errorf("unwritten extent did not read back as zeroes")
	}
}

func TestExtentTreeRejectsBadMagic(t *testing.T) {
	fs, dev, _ := newSyntheticFS(t, 4096, 16)
	bad := make([]byte, 4096)
	putBlock(t, dev, 5, bad)
	in := inodeWithIBlock(extentIndex(struct {
		logical uint32
		child   uint64
	}{logical: 0, child: 5}))
	if _, err := fs.Extents(in); err == nil {
		t.Fatal("a node without extent magic was accepted")
	} else if !strings.Contains(err.Error(), "extent header magic") {
		t.Fatalf("error %v does not name the magic", err)
	}
}

// --- legacy indirect map ----------------------------------------------------

func TestMapIndirectSingleDoubleTriple(t *testing.T) {
	fs, dev, _ := newSyntheticFS(t, 4096, 4096)
	ptrs := uint64(fs.super.BlockSize / 4) // 1024
	in := &Inode{Number: 3, Mode: ModeRegular, Size: 1 << 40}

	// direct block 0..11
	in.iBlock[0] = 100
	if p, hole, err := fs.mapIndirect(in, 0); err != nil || hole || p != 100 {
		t.Fatalf("direct: p=%d hole=%v err=%v", p, hole, err)
	}

	// single indirect: pointer block 20, entry 5 → 300
	ptrBlock := make([]byte, 4096)
	binary.LittleEndian.PutUint32(ptrBlock[5*4:], 300)
	putBlock(t, dev, 20, ptrBlock)
	in.iBlock[12] = 20
	if p, hole, err := fs.mapIndirect(in, 12+5); err != nil || hole || p != 300 {
		t.Fatalf("single indirect: p=%d hole=%v err=%v", p, hole, err)
	}

	// double indirect: block 21 entry 0 → block 22; block 22 entry 7 → 400
	first := make([]byte, 4096)
	binary.LittleEndian.PutUint32(first[0:], 22)
	putBlock(t, dev, 21, first)
	second := make([]byte, 4096)
	binary.LittleEndian.PutUint32(second[7*4:], 400)
	putBlock(t, dev, 22, second)
	in.iBlock[13] = 21
	if p, hole, err := fs.mapIndirect(in, 12+ptrs+7); err != nil || hole || p != 400 {
		t.Fatalf("double indirect: p=%d hole=%v err=%v", p, hole, err)
	}

	// triple indirect: 30 → 31 → 32 → entry 3 = 500
	one := make([]byte, 4096)
	binary.LittleEndian.PutUint32(one[0:], 31)
	putBlock(t, dev, 30, one)
	two := make([]byte, 4096)
	binary.LittleEndian.PutUint32(two[0:], 32)
	putBlock(t, dev, 31, two)
	three := make([]byte, 4096)
	binary.LittleEndian.PutUint32(three[3*4:], 500)
	putBlock(t, dev, 32, three)
	in.iBlock[14] = 30
	logical := 12 + ptrs + ptrs*ptrs + 3
	if p, hole, err := fs.mapIndirect(in, logical); err != nil || hole || p != 500 {
		t.Fatalf("triple indirect: p=%d hole=%v err=%v", p, hole, err)
	}

	// A zero pointer is a hole, not an error.
	in.iBlock[0] = 0
	if _, hole, err := fs.mapIndirect(in, 0); err != nil || !hole {
		t.Fatalf("zero direct pointer: hole=%v err=%v", hole, err)
	}
}
