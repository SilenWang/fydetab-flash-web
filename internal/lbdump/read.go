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

// Scan walks the readable window in 64 KiB chunks looking for the container
// magic at any 512-byte offset. It stops at the first valid header.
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
			h, herr := DecodeHeader(data[off : off+HeaderBytes])
			if herr != nil {
				// The magic matched but the header does not verify: report it
				// instead of silently continuing, because a half-written dump
				// is exactly what a user needs to know about.
				return nil, herr
			}
			loc.LBA = lba + uint64(off/SectorSize)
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
