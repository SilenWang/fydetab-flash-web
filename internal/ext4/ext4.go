// Package ext4 reads an ext2/3/4 filesystem image without mounting it.
//
// Why a reader of our own: the flasher page has no filesystem driver. The
// STATE partition of a ChromeOS device is ext4 and its debug logs live inside
// it, so exporting those logs from the Loader needs just enough ext4 to walk
// directories and stream file data. A kernel mount is not an option in a
// browser, and reading the whole 5 GiB partition to hand it to a userspace
// helper is exactly what the task forbids.
//
// Scope, stated plainly:
//
//   - read-only: there is no write, truncate, allocate or journal path here;
//   - block sizes 1 KiB..64 KiB, 32/64-byte group descriptors, 64bit and
//     metadata_csum feature sets, extents and the legacy direct/indirect map;
//   - holes and unwritten extents read as zeroes;
//   - fast and slow symlinks;
//   - inline_data, bigalloc, meta_bg and encrypted files are rejected with a
//     specific error instead of being misread.
//
// What it deliberately does not do: journal replay. A filesystem that was not
// cleanly unmounted may still need its journal applied before its tree is
// consistent; this reader reports the dirty state in Superblock().State and the
// caller decides what to say about it. Reading a dirty filesystem never writes
// to the device, which is the property that matters here.
package ext4

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
)

// SectorSize is the unit every rockusb READ_LBA transfer is addressed in.
const SectorSize = 512

const (
	superblockOffset = 1024
	superblockBytes  = 1024
	magic            = 0xEF53
	rootInodeNumber  = 2
)

// Feature bits (ext4.h).
const (
	compatHasJournal   = 0x0004
	compatExtAttr      = 0x0008
	compatResizeInode  = 0x0010
	compatDirIndex     = 0x0020
	incompatFiletype   = 0x0002
	incompatRecover    = 0x0004
	incompatMetaBG     = 0x0010
	incompatExtents    = 0x0040
	incompat64Bit      = 0x0080
	incompatMMP        = 0x0100
	incompatFlexBG     = 0x0200
	incompatEAInode    = 0x0400
	incompatCsumSeed   = 0x2000
	incompatLargeDir   = 0x4000
	incompatInlineData = 0x8000
	roSparseSuper      = 0x0001
	roLargeFile        = 0x0002
	roHugeFile         = 0x0008
	roDirNlink         = 0x0020
	roExtraIsize       = 0x0040
	roQuota            = 0x0100
	roBigalloc         = 0x0200
	roMetadataCsum     = 0x0400
	roReadonly         = 0x1000
	roProject          = 0x2000
)

// Inode mode types (S_IFMT).
const (
	ModeFIFO    uint16 = 0x1000
	ModeChar    uint16 = 0x2000
	ModeDir     uint16 = 0x4000
	ModeBlock   uint16 = 0x6000
	ModeRegular uint16 = 0x8000
	ModeSymlink uint16 = 0xA000
	ModeSocket  uint16 = 0xC000
)

// DefaultBlockCacheBytes bounds how many filesystem blocks are kept in memory.
// 16 MiB holds a whole 4 KiB-block group descriptor set plus the metadata and
// file blocks of a log tree; the point is to make the "read each block once"
// promise visible in Stats, not to cache the partition.
const DefaultBlockCacheBytes int64 = 16 << 20

// DefaultReadRetries is how many extra attempts one device read gets after a
// timeout or a transient transfer error. A read is safe to repeat.
const DefaultReadRetries = 2

// SectorReader is the only device capability this package needs: read sectors
// (512 bytes each) at an absolute LBA. *rockusb.Session satisfies it in the
// page; tests satisfy it with a memory image.
type SectorReader interface {
	ReadLBAs(lba uint32, sectors int) ([]byte, error)
}

// ReadProgress is a snapshot after one device read.
type ReadProgress struct {
	BlocksRead int64 `json:"blocksRead"`
	BytesRead  int64 `json:"bytesRead"`
	CacheHits  int64 `json:"cacheHits"`
}

// Options tunes one filesystem session.
type Options struct {
	// BlockCacheBytes bounds the block cache; zero means
	// DefaultBlockCacheBytes.
	BlockCacheBytes int64
	// ReadRetries is the number of extra attempts per device read. Zero means
	// DefaultReadRetries; a negative value disables retries.
	ReadRetries int
	// MaxTransferSectors caps one READ_LBA transfer. Zero means 128 (64 KiB),
	// the upstream rockusb default.
	MaxTransferSectors int
	// OnRead is called after every device read. It must be cheap: it runs on
	// the I/O path. The page uses it to update the progress line.
	OnRead func(ReadProgress)
	// Cancelled is polled before every device transfer; returning true aborts
	// the current operation with ErrCancelled.
	Cancelled func() bool
}

func (o Options) normalize() Options {
	if o.BlockCacheBytes <= 0 {
		o.BlockCacheBytes = DefaultBlockCacheBytes
	}
	if o.ReadRetries == 0 {
		o.ReadRetries = DefaultReadRetries
	}
	if o.ReadRetries < 0 {
		o.ReadRetries = 0
	}
	if o.MaxTransferSectors <= 0 || o.MaxTransferSectors > 0xFFFF {
		o.MaxTransferSectors = 128
	}
	return o
}

// FeatureSet is the superblock's three feature words, decoded into the names
// the on-disk format gives them. Only the features that change how a reader
// must behave are reported by default.
type FeatureSet struct {
	Compat   uint32   `json:"compat"`
	Incompat uint32   `json:"incompat"`
	ROCompat uint32   `json:"roCompat"`
	Names    []string `json:"names"`
}

// Superblock is the small, JSON-friendly view of the filesystem that the page
// shows as "what exactly did I read".
type Superblock struct {
	VolumeName   string     `json:"volumeName"`
	UUID         string     `json:"uuid"`
	BlockSize    int        `json:"blockSize"`
	InodeSize    int        `json:"inodeSize"`
	DescSize     int        `json:"descSize"`
	Blocks       uint64     `json:"blocks"`
	Inodes       uint32     `json:"inodes"`
	BlocksPerGrp uint32     `json:"blocksPerGroup"`
	InodesPerGrp uint32     `json:"inodesPerGroup"`
	GroupCount   uint32     `json:"groupCount"`
	FirstData    uint32     `json:"firstDataBlock"`
	FreeBlocks   uint64     `json:"freeBlocks"`
	FreeInodes   uint32     `json:"freeInodes"`
	State        string     `json:"state"`
	Errors       string     `json:"errors"`
	Features     FeatureSet `json:"features"`
	// CsumOK reports whether the superblock checksum verifies. nil means the
	// filesystem has no metadata_csum, so there was nothing to verify.
	CsumOK *bool `json:"csumOk,omitempty"`
}

// Stats counts what the reader actually asked the device for.
type Stats struct {
	BlocksRead  int64 `json:"blocksRead"`
	BytesRead   int64 `json:"bytesRead"`
	CacheHits   int64 `json:"cacheHits"`
	CacheBytes  int64 `json:"cacheBytes"`
	DeviceReads int64 `json:"deviceReads"`
	Retries     int64 `json:"retries"`
	FileBytes   int64 `json:"fileBytes"`
}

// FS is an open ext4 image.
type FS struct {
	dev       SectorReader
	partStart uint64
	opts      Options
	super     Superblock
	rawSuper  []byte
	groups    []groupDesc

	mu    sync.Mutex
	cache map[uint64]*list.Element
	lru   *list.List
	stats Stats
}

type cacheEntry struct {
	block uint64
	data  []byte
}

type groupDesc struct {
	blockBitmap  uint64
	inodeBitmap  uint64
	inodeTable   uint64
	freeBlocks   uint32
	freeInodes   uint32
	usedDirs     uint32
	flags        uint16
	itableUnused uint32
}

// Open reads the superblock and the group descriptor table at partStartLBA.
// It does not read the whole partition: from here on, blocks are fetched on
// demand and cached.
func Open(dev SectorReader, partStartLBA uint64, opts Options) (*FS, error) {
	if dev == nil {
		return nil, errors.New("ext4: nil device")
	}
	opts = opts.normalize()
	fs := &FS{
		dev:       dev,
		partStart: partStartLBA,
		opts:      opts,
		cache:     make(map[uint64]*list.Element),
		lru:       list.New(),
	}

	// The superblock sits at byte offset 1024, which is sector 2 of the
	// partition and never depends on the block size.
	raw, err := fs.readDeviceAt(partStartLBA+2, 2)
	if err != nil {
		return nil, err
	}
	if pattern, uniform := eraseFill(raw); uniform {
		return nil, &ReadError{
			LBA:     uint32(partStartLBA + 2),
			Sectors: 2,
			Err: fmt.Errorf("device returned the erase fill %s where the ext4 superblock should be; "+
				"the loader is probably answering READ_LBA outside its readable window", pattern),
		}
	}
	if len(raw) < superblockBytes {
		return nil, fmt.Errorf("ext4: short superblock read (%d bytes)", len(raw))
	}
	if err := fs.parseSuperblock(raw[:superblockBytes]); err != nil {
		return nil, err
	}
	if err := fs.hasFeatureConflict(); err != nil {
		return nil, err
	}
	if err := fs.loadGroupDescs(); err != nil {
		return nil, err
	}
	return fs, nil
}

// Superblock returns the parsed superblock view.
func (fs *FS) Superblock() Superblock { return fs.super }

// Stats returns a snapshot of the I/O counters.
func (fs *FS) Stats() Stats {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	s := fs.stats
	s.CacheBytes = int64(fs.lru.Len()) * int64(fs.super.BlockSize)
	return s
}

// Cancelled reports the current cancellation state.
func (fs *FS) Cancelled() bool {
	return fs.opts.Cancelled != nil && fs.opts.Cancelled()
}

func (fs *FS) parseSuperblock(sb []byte) error {
	magicNumber := le16(sb[56:58])
	if magicNumber != magic {
		return fmt.Errorf("%w: magic 0x%04X, want 0x%04X (not an ext2/3/4 filesystem)",
			ErrNotExt4, magicNumber, magic)
	}
	logBlockSize := le32(sb[24:28])
	if logBlockSize > 6 {
		return fmt.Errorf("%w: block size exponent %d", ErrUnsupported, logBlockSize)
	}
	blockSize := 1024 << logBlockSize
	inodeSize := int(le16(sb[88:90]))
	if inodeSize < 128 || inodeSize > blockSize {
		return fmt.Errorf("%w: inode size %d", ErrUnsupported, inodeSize)
	}
	incompat := le32(sb[96:100])
	if incompat&incompatMetaBG != 0 {
		firstMetaBG := le32(sb[260:264])
		if firstMetaBG > 0 {
			return fmt.Errorf("%w: meta_bg with first_meta_bg=%d", ErrUnsupported, firstMetaBG)
		}
	}
	if incompat&incompatInlineData != 0 {
		// Inline-data directories would be misread by a block-only reader.
		return fmt.Errorf("%w: inline_data", ErrUnsupported)
	}
	roCompat := le32(sb[100:104])
	if roCompat&roBigalloc != 0 {
		return fmt.Errorf("%w: bigalloc", ErrUnsupported)
	}

	blocks := uint64(le32(sb[4:8]))
	if incompat&incompat64Bit != 0 {
		blocks |= uint64(le32(sb[336:340])) << 32
	}
	descSize := int(le16(sb[254:256]))
	if descSize < 32 || descSize > blockSize {
		descSize = 32
	}
	if incompat&incompat64Bit != 0 && descSize < 64 {
		return fmt.Errorf("%w: 64bit without 64-byte group descriptors", ErrUnsupported)
	}

	blocksPerGroup := le32(sb[32:36])
	firstData := le32(sb[20:24])
	if blocksPerGroup == 0 || blocks == 0 {
		return fmt.Errorf("ext4: superblock reports %d blocks in %d-block groups", blocks, blocksPerGroup)
	}
	groupCount := uint32((blocks - uint64(firstData) + uint64(blocksPerGroup) - 1) / uint64(blocksPerGroup))

	features := FeatureSet{
		Compat:   le32(sb[92:96]),
		Incompat: incompat,
		ROCompat: roCompat,
	}
	features.Names = featureNames(features)

	fs.rawSuper = append([]byte(nil), sb...)
	fs.super = Superblock{
		VolumeName:   strings.TrimRight(string(sb[120:136]), "\x00 "),
		UUID:         uuidString(sb[104:120]),
		BlockSize:    blockSize,
		InodeSize:    inodeSize,
		DescSize:     descSize,
		Blocks:       blocks,
		Inodes:       le32(sb[0:4]),
		BlocksPerGrp: blocksPerGroup,
		InodesPerGrp: le32(sb[40:44]),
		GroupCount:   groupCount,
		FirstData:    firstData,
		FreeBlocks:   uint64(le32(sb[12:16])),
		FreeInodes:   le32(sb[16:20]),
		State:        stateName(le16(sb[58:60])),
		Errors:       errorBehaviour(le16(sb[60:62])),
		Features:     features,
	}
	if incompat&incompat64Bit != 0 {
		fs.super.FreeBlocks |= uint64(le32(sb[344:348])) << 32
	}
	if roCompat&roMetadataCsum != 0 {
		ok := fs.superblockChecksumOK()
		fs.super.CsumOK = &ok
	}
	return nil
}

// superblockChecksumOK verifies s_checksum (crc32c over the superblock with
// s_checksum zeroed and the uuid as the seed). ext4 stores the raw crc32c
// value (no final inversion), so the comparison is against Crc32c.Update.
func (fs *FS) superblockChecksumOK() bool {
	if len(fs.rawSuper) < superblockBytes {
		return false
	}
	if fs.rawSuper[373] != 1 { // s_checksum_type; 1 = crc32c
		return true // unknown algorithm: nothing to verify
	}
	stored := le32(fs.rawSuper[1020:1024])
	// The kernel hashes the first 1020 bytes (everything before s_checksum)
	// with the raw crc32c function seeded with ~0; that raw value is the
	// complement of Go's conventional checksum over the same bytes.
	sum := ^crc32.Update(0, crc32.MakeTable(crc32.Castagnoli), fs.rawSuper[:1020])
	return sum == stored
}

func (fs *FS) loadGroupDescs() error {
	blockSize := uint64(fs.super.BlockSize)
	descSize := uint64(fs.super.DescSize)
	total := uint64(fs.super.GroupCount) * descSize
	firstBlock := uint64(fs.super.FirstData) + 1 // 1 KiB fs: block 2; 2 KiB+: block 1
	blocks := (total + blockSize - 1) / blockSize
	raw, err := fs.readBlocks(firstBlock, blocks)
	if err != nil {
		return fmt.Errorf("ext4: group descriptor table: %w", err)
	}
	fs.groups = make([]groupDesc, fs.super.GroupCount)
	for i := uint32(0); i < fs.super.GroupCount; i++ {
		off := uint64(i) * descSize
		if off+descSize > uint64(len(raw)) {
			return fmt.Errorf("ext4: group descriptor %d is past the table (%d bytes)", i, len(raw))
		}
		d := raw[off : off+descSize]
		g := groupDesc{
			blockBitmap: uint64(le32(d[0:4])),
			inodeBitmap: uint64(le32(d[4:8])),
			inodeTable:  uint64(le32(d[8:12])),
			freeBlocks:  uint32(le16(d[12:14])),
			freeInodes:  uint32(le16(d[14:16])),
			usedDirs:    uint32(le16(d[16:18])),
			flags:       le16(d[18:20]),
		}
		if descSize >= 64 {
			g.blockBitmap |= uint64(le32(d[32:36])) << 32
			g.inodeBitmap |= uint64(le32(d[36:40])) << 32
			g.inodeTable |= uint64(le32(d[40:44])) << 32
			g.freeBlocks |= uint32(le16(d[44:46])) << 16
			g.freeInodes |= uint32(le16(d[46:48])) << 16
			g.usedDirs |= uint32(le16(d[48:50])) << 16
			g.itableUnused = uint32(le16(d[28:30])) | uint32(le16(d[50:52]))<<16
		}
		fs.groups[i] = g
	}
	return nil
}

// readDeviceAt reads sectors directly from the device at an absolute LBA,
// retrying timeouts/transient errors and honouring cancellation.
func (fs *FS) readDeviceAt(lba uint64, sectors int) ([]byte, error) {
	if sectors <= 0 {
		return nil, nil
	}
	if lba+uint64(sectors) > 1<<32 {
		return nil, fmt.Errorf("ext4: read at LBA %d + %d exceeds the 32-bit READ_LBA space", lba, sectors)
	}
	max := fs.opts.MaxTransferSectors
	if sectors > max {
		out := make([]byte, 0, sectors*SectorSize)
		for done := 0; done < sectors; done += max {
			n := sectors - done
			if n > max {
				n = max
			}
			part, err := fs.readDeviceAt(lba+uint64(done), n)
			if err != nil {
				return nil, err
			}
			out = append(out, part...)
		}
		return out, nil
	}
	var lastErr error
	for attempt := 0; attempt <= fs.opts.ReadRetries; attempt++ {
		if fs.Cancelled() {
			return nil, ErrCancelled
		}
		data, err := fs.dev.ReadLBAs(uint32(lba), sectors)
		if err == nil {
			if len(data) != sectors*SectorSize {
				return nil, fmt.Errorf("ext4: READ_LBA %d+%d returned %d bytes, want %d",
					lba, sectors, len(data), sectors*SectorSize)
			}
			fs.mu.Lock()
			fs.stats.BytesRead += int64(len(data))
			fs.stats.DeviceReads++
			if attempt > 0 {
				fs.stats.Retries += int64(attempt)
			}
			if fs.opts.OnRead != nil {
				p := ReadProgress{BlocksRead: fs.stats.BlocksRead, BytesRead: fs.stats.BytesRead, CacheHits: fs.stats.CacheHits}
				fs.mu.Unlock()
				fs.opts.OnRead(p)
				return data, nil
			}
			fs.mu.Unlock()
			return data, nil
		}
		lastErr = err
	}
	return nil, &ReadError{LBA: uint32(lba), Sectors: sectors, Err: lastErr}
}

// readBlocks reads n whole filesystem blocks starting at block start, without
// consulting the cache. It is used for metadata (superblock/GDT, extent
// nodes, indirect blocks) and to fill the cache.
func (fs *FS) readBlocks(start, n uint64) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	blockSize := uint64(fs.super.BlockSize)
	sectorsPerBlock := blockSize / SectorSize
	if blockSize%SectorSize != 0 {
		return nil, fmt.Errorf("ext4: block size %d is not a multiple of %d", blockSize, SectorSize)
	}
	total := n * sectorsPerBlock
	if total > uint64(1<<31) {
		return nil, fmt.Errorf("ext4: refusing a %d-byte read", total)
	}
	lba := fs.partStart + start*sectorsPerBlock
	raw, err := fs.readDeviceAt(lba, int(total))
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// block returns one filesystem block, from the cache when possible.
func (fs *FS) block(n uint64) ([]byte, error) {
	if n >= fs.super.Blocks {
		return nil, fmt.Errorf("%w: block %d is past the end of the filesystem (%d blocks)",
			ErrCorrupt, n, fs.super.Blocks)
	}
	fs.mu.Lock()
	if el, ok := fs.cache[n]; ok {
		fs.lru.MoveToFront(el)
		fs.stats.CacheHits++
		data := el.Value.(*cacheEntry).data
		fs.mu.Unlock()
		return data, nil
	}
	fs.mu.Unlock()

	data, err := fs.readBlocks(n, 1)
	if err != nil {
		return nil, err
	}
	blockSize := int(fs.super.BlockSize)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	// Another goroutine may have filled it while we were reading; keep the
	// first copy so callers cannot observe two different buffers.
	if el, ok := fs.cache[n]; ok {
		fs.lru.MoveToFront(el)
		return el.Value.(*cacheEntry).data, nil
	}
	fs.stats.BlocksRead++
	fs.cache[n] = fs.lru.PushFront(&cacheEntry{block: n, data: data})
	for fs.lru.Len() > 0 && int64(fs.lru.Len())*int64(blockSize) > fs.opts.BlockCacheBytes {
		back := fs.lru.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*cacheEntry)
		delete(fs.cache, ent.block)
		fs.lru.Remove(back)
	}
	return data, nil
}

// --- small helpers ----------------------------------------------------------

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func le64(b []byte) uint64 { return binary.LittleEndian.Uint64(b) }

func uuidString(b []byte) string {
	if len(b) < 16 {
		return ""
	}
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7],
		b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

func featureNames(f FeatureSet) []string {
	var out []string
	add := func(on bool, name string) {
		if on {
			out = append(out, name)
		}
	}
	add(f.Compat&compatHasJournal != 0, "has_journal")
	add(f.Compat&compatExtAttr != 0, "ext_attr")
	add(f.Compat&compatResizeInode != 0, "resize_inode")
	add(f.Compat&compatDirIndex != 0, "dir_index")
	add(f.Incompat&incompatFiletype != 0, "filetype")
	add(f.Incompat&incompatRecover != 0, "recover")
	add(f.Incompat&incompatExtents != 0, "extent")
	add(f.Incompat&incompat64Bit != 0, "64bit")
	add(f.Incompat&incompatMMP != 0, "mmp")
	add(f.Incompat&incompatFlexBG != 0, "flex_bg")
	add(f.Incompat&incompatEAInode != 0, "ea_inode")
	add(f.Incompat&incompatCsumSeed != 0, "csum_seed")
	add(f.Incompat&incompatLargeDir != 0, "largedir")
	add(f.ROCompat&roSparseSuper != 0, "sparse_super")
	add(f.ROCompat&roLargeFile != 0, "large_file")
	add(f.ROCompat&roHugeFile != 0, "huge_file")
	add(f.ROCompat&roDirNlink != 0, "dir_nlink")
	add(f.ROCompat&roExtraIsize != 0, "extra_isize")
	add(f.ROCompat&roQuota != 0, "quota")
	add(f.ROCompat&roMetadataCsum != 0, "metadata_csum")
	add(f.ROCompat&roReadonly != 0, "readonly")
	add(f.ROCompat&roProject != 0, "project")
	return out
}

func stateName(v uint16) string {
	if v&0x0001 != 0 {
		return "clean"
	}
	return "dirty"
}

func errorBehaviour(v uint16) string {
	switch v {
	case 1:
		return "continue"
	case 2:
		return "remount-ro"
	case 3:
		return "panic"
	default:
		return fmt.Sprintf("unknown(%d)", v)
	}
}

// eraseFill reports whether b is uniformly 0xCC or 0xFF, the two fill patterns
// a Rockchip loader leaves when it answers a read outside its window.
func eraseFill(b []byte) (string, bool) {
	if len(b) == 0 {
		return "", false
	}
	v := b[0]
	if v != 0xCC && v != 0xFF {
		return "", false
	}
	for _, c := range b {
		if c != v {
			return "", false
		}
	}
	return fmt.Sprintf("0x%02X", v), true
}

// hasFeatureConflict reports the features that make the directory/file walk in
// this package unsound.
func (fs *FS) hasFeatureConflict() error {
	if fs.super.Inodes == 0 {
		return fmt.Errorf("%w: superblock reports zero inodes", ErrCorrupt)
	}
	if fs.super.BlockSize < 1024 || fs.super.BlockSize > 65536 ||
		fs.super.BlockSize&(fs.super.BlockSize-1) != 0 {
		return fmt.Errorf("%w: block size %d", ErrUnsupported, fs.super.BlockSize)
	}
	return nil
}
