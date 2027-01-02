package lbdump

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"time"
)

// Reader is the read-only device primitive (same shape as ext4.SectorReader).
type Reader interface {
	ReadLBAs(lba uint32, sectors int) ([]byte, error)
}

// ScanOptions tunes the search for a container.
type ScanOptions struct {
	// FromLBA is where the scan starts (0 is fine: the reserved GPT area holds
	// no container and is only 34 sectors).
	FromLBA uint64
	// Sectors bounds the scan; 0 means DefaultScanSectors.
	Sectors uint64
	// ChunkSectors is one READ_LBA during the scan; 0 means 128 (64 KiB).
	ChunkSectors int
	// Cancelled is polled between chunks so a long scan can be aborted.
	Cancelled func() bool
}

// DefaultScanSectors is the loader window (32 MiB) in sectors.
const DefaultScanSectors uint64 = 0x10000

// ScanProgress is one scan step.
type ScanProgress struct {
	ScannedSectors uint64  `json:"scannedSectors"`
	TotalSectors   uint64  `json:"totalSectors"`
	LBA            uint64  `json:"lba"`
	BytesRead      int64   `json:"bytesRead"`
	Percent        float64 `json:"percent"`
}

// Location is where a container was found.
type Location struct {
	LBA     uint64 `json:"lba"`
	Header  Header `json:"header"`
	Scanned uint64 `json:"scannedSectors"`
	// Method is "scan" or "explicit".
	Method string `json:"method"`
}

// Report is the outcome of a completed read.
type Report struct {
	LBA        uint64 `json:"lba"`
	Bytes      uint64 `json:"payloadBytes"`
	SHA256     string `json:"payloadSha256"`
	Header     Header `json:"header"`
	DurationMs int64  `json:"durationMs"`
}

// isLegacyDumpRegion reports whether lba is in the pre-P16 dump area
// (LBA 34..639). A P9/P15 collector wrote its header at LBA 34 and its payload
// across the BootROM IDB at LBA 64, so restoring the IDB corrupts that payload;
// P16 moved the dump above LBA 639. Any header still in this range belongs to
// a superseded layout and must never stop the scan (SIL-1756).
func isLegacyDumpRegion(lba uint64) bool {
	return lba >= P7bImageFreeLBA && lba <= BootloaderReservedLastLBA()
}

// verifyCandidate reads the declared payload and checks it against the header
// sha256. The payload is discarded here (the caller streams it after choosing
// the location); this only proves the candidate is usable.
func verifyCandidate(dev Reader, lba uint64, h Header) error {
	if h.PayloadLen == 0 {
		return fail(KindCorrupt, "转储头声明 payload 为 0 字节", nil)
	}
	remaining := h.PayloadLen
	cur := lba + 1 // payload starts at the next sector
	hasher := sha256.New()
	const chunkSectors = 128
	for remaining > 0 {
		sectors := uint64(chunkSectors)
		if sectors*SectorSize > remaining {
			sectors = (remaining + SectorSize - 1) / SectorSize
		}
		if cur >= 1<<32 {
			return fail(KindInternal, "payload 校验越过 32 位 LBA 范围", nil)
		}
		data, err := dev.ReadLBAs(uint32(cur), int(sectors))
		if err != nil {
			return fail(KindRead, fmt.Sprintf("校验转储 payload 失败（LBA 0x%x）", cur), err)
		}
		if uint64(len(data)) < sectors*SectorSize {
			return fail(KindTruncated, "设备返回的 payload 数据不足",
				fmt.Errorf("LBA 0x%x: got %d of %d bytes", cur, len(data), sectors*SectorSize))
		}
		want := remaining
		if want > uint64(len(data)) {
			want = uint64(len(data))
		}
		hasher.Write(data[:want])
		remaining -= want
		cur += sectors
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if got != h.PayloadSHA256() {
		return fail(KindCorrupt, "转储 sha256 校验失败（内容被截断或损坏）",
			fmt.Errorf("header says %s, read %s", h.PayloadSHA256(), got))
	}
	return nil
}

// candidateError annotates a failed candidate while preserving its error kind.
func candidateError(lba uint64, err error) error {
	if e, ok := err.(*Error); ok {
		return &Error{
			Kind:    e.Kind,
			Message: fmt.Sprintf("LBA %d 上找到转储头但校验失败：%s", lba, e.Message),
			Detail:  e.Detail,
		}
	}
	return err
}

// Scan walks the readable window in 64 KiB chunks looking for the container
// magic at any 512-byte offset.
//
// It stops at the first candidate that is usable: a header outside the legacy
// P9/P15 region (LBA 34..639) whose declared payload passes the sha256 check.
// Legacy headers are skipped because their payload was overwritten by the
// restored BootROM IDB (SIL-1756), and a corrupt candidate above LBA 639 no
// longer hides a later valid dump: the scan keeps looking and only reports the
// failure when no usable candidate exists.
//
// Scanning is bounded to the window on purpose: a READ_LBA outside it returns
// erase fill on this loader, so there is nothing to find there.
func Scan(dev Reader, opts ScanOptions, progress func(ScanProgress)) (*Location, error) {
	if opts.Sectors == 0 {
		opts.Sectors = DefaultScanSectors
	}
	chunk := opts.ChunkSectors
	if chunk <= 0 {
		chunk = 128
	}
	start := opts.FromLBA
	end := start + opts.Sectors
	if end > 1<<32 {
		return nil, fail(KindInternal, "扫描范围超出 32 位 LBA", nil)
	}
	loc := &Location{Method: "scan"}
	var read int64
	var firstFailure error
	var legacyHit uint64
	haveLegacy := false
	for lba := start; lba < end; {
		if opts.Cancelled != nil && opts.Cancelled() {
			return nil, fail("cancelled", "已取消扫描", nil)
		}
		sectors := uint64(chunk)
		if lba+sectors > end {
			sectors = end - lba
		}
		data, err := dev.ReadLBAs(uint32(lba), int(sectors))
		if err != nil {
			return nil, fail(KindRead, fmt.Sprintf("扫描 LBA 0x%x 失败", lba), err)
		}
		read += int64(len(data))
		loc.Scanned += sectors
		for off := 0; off+HeaderBytes <= len(data); off += SectorSize {
			if string(data[off:off+8]) != Magic {
				continue
			}
			candLBA := lba + uint64(off/SectorSize)
			h, herr := DecodeHeader(data[off : off+HeaderBytes])
			if herr != nil {
				// A half-written or wrong-version header is worth recording,
				// but it must not stop the search for a later valid dump.
				if isLegacyDumpRegion(candLBA) {
					if !haveLegacy {
						haveLegacy, legacyHit = true, candLBA
					}
					continue
				}
				if firstFailure == nil {
					firstFailure = candidateError(candLBA, herr)
				}
				continue
			}
			if isLegacyDumpRegion(candLBA) {
				// Pre-P16 header: its payload crossed LBA 64 and was clobbered
				// when the IDB was restored. Never treat it as usable.
				if !haveLegacy {
					haveLegacy, legacyHit = true, candLBA
				}
				continue
			}
			if verr := verifyCandidate(dev, candLBA, h); verr != nil {
				if firstFailure == nil {
					firstFailure = candidateError(candLBA, verr)
				}
				continue
			}
			loc.LBA = candLBA
			loc.Header = h
			if progress != nil {
				progress(ScanProgress{ScannedSectors: loc.Scanned, TotalSectors: opts.Sectors, LBA: loc.LBA, BytesRead: read, Percent: 100})
			}
			return loc, nil
		}
		if progress != nil {
			progress(ScanProgress{
				ScannedSectors: loc.Scanned, TotalSectors: opts.Sectors, LBA: lba,
				BytesRead: read, Percent: float64(loc.Scanned) / float64(opts.Sectors) * 100,
			})
		}
		lba += sectors
	}
	if firstFailure != nil {
		return nil, firstFailure
	}
	if haveLegacy {
		return nil, fail(KindCorrupt,
			fmt.Sprintf("只在 BootROM IDB 保留区（LBA %d..%d）发现旧 P9/P15 转储头（LBA %d），其 payload 已被恢复的 IDB 覆盖作废",
				P7bImageFreeLBA, BootloaderReservedLastLBA(), legacyHit),
			fmt.Errorf("legacy header at LBA %d; P16+ writes the dump at LBA >= %d; confirm the P16 debug image is flashed and the device booted for at least 1 minute",
				legacyHit, BootloaderReservedLastLBA()+1))
	}
	return nil, fail(KindNoDump, "前 32 MiB 里没有找到 P9 低 LBA 转储",
		fmt.Errorf("scanned %d sectors from LBA %d", loc.Scanned, start))
}

// ReadAt reads the header of a container at an explicit LBA.
func ReadAt(dev Reader, lba uint64) (*Location, error) {
	if lba >= 1<<32 {
		return nil, fail(KindInternal, "LBA 超出 32 位范围", fmt.Errorf("%d", lba))
	}
	data, err := dev.ReadLBAs(uint32(lba), 1)
	if err != nil {
		return nil, fail(KindRead, fmt.Sprintf("读取 LBA 0x%x 失败", lba), err)
	}
	h, herr := DecodeHeader(data)
	if herr != nil {
		return nil, herr
	}
	return &Location{LBA: lba, Header: h, Method: "explicit"}, nil
}

// Read streams the payload. onChunk is called in order with bounded chunks so
// a large dump never has to fit in memory; the hash is verified at the end.
func Read(dev Reader, loc *Location, onChunk func([]byte) error) (*Report, error) {
	if loc == nil {
		return nil, fail(KindInternal, "没有转储位置", nil)
	}
	started := time.Now()
	h := loc.Header
	if h.PayloadLen == 0 {
		return nil, fail(KindCorrupt, "转储头声明 payload 为 0 字节", nil)
	}
	remaining := h.PayloadLen
	lba := loc.LBA + 1 // payload starts at the next sector
	var hasher hash.Hash = sha256.New()
	var total int64
	const chunkSectors = 128
	for remaining > 0 {
		sectors := uint64(chunkSectors)
		if sectors*SectorSize > remaining {
			sectors = (remaining + SectorSize - 1) / SectorSize
		}
		if lba >= 1<<32 {
			return nil, fail(KindInternal, "payload 读取越过 32 位 LBA 范围", nil)
		}
		data, err := dev.ReadLBAs(uint32(lba), int(sectors))
		if err != nil {
			return nil, fail(KindRead, fmt.Sprintf("读取转储 payload 失败（LBA 0x%x）", lba), err)
		}
		if uint64(len(data)) < sectors*SectorSize {
			return nil, fail(KindTruncated, "设备返回的 payload 数据不足",
				fmt.Errorf("LBA 0x%x: got %d of %d bytes", lba, len(data), sectors*SectorSize))
		}
		want := remaining
		if want > uint64(len(data)) {
			want = uint64(len(data))
		}
		part := data[:want]
		hasher.Write(part)
		total += int64(want)
		if onChunk != nil {
			if err := onChunk(part); err != nil {
				return nil, err
			}
		}
		remaining -= want
		lba += sectors
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if got != h.PayloadSHA256() {
		return nil, fail(KindCorrupt, "转储 sha256 校验失败（内容被截断或损坏）",
			fmt.Errorf("header says %s, read %s", h.PayloadSHA256(), got))
	}
	return &Report{
		LBA: loc.LBA, Bytes: uint64(total), SHA256: got, Header: h,
		DurationMs: time.Since(started).Milliseconds(),
	}, nil
}
