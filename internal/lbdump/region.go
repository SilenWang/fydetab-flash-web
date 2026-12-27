package lbdump

import (
	"fmt"

	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
)

// The P7b image's GPT leaves exactly one unallocated run inside the 32 MiB
// read window: LBA 34..63 (30 sectors = 15360 bytes), between the primary GPT
// entry array and the RWFW partition (which starts at LBA 0x40). This is the
// preliminary default until the board's own GPT dump confirms a larger gap.
const (
	P7bImageFreeLBA     uint64 = 34
	P7bImageFreeSectors uint64 = 30
)

// DefaultMaxBytes caps how much of a free run a dump may occupy. Writing a
// huge log tree is not the goal; the first useful files matter.
const DefaultMaxBytes uint64 = 16 << 20

// MinRegionBytes is the smallest region worth writing: one header sector plus
// a minimal payload.
const MinRegionBytes uint64 = 4096

// Region is the chosen dump target.
type Region struct {
	LBA     uint64 `json:"lba"`
	Sectors uint64 `json:"sectors"`
	Bytes   uint64 `json:"bytes"`
	// Source is "gpt-free-run", "config" or "preliminary".
	Source string `json:"source"`
	Note   string `json:"note,omitempty"`
}

// PreliminaryRegion is the static default derived from the P7b image GPT.
func PreliminaryRegion() Region {
	return Region{
		LBA:     P7bImageFreeLBA,
		Sectors: P7bImageFreeSectors,
		Bytes:   P7bImageFreeSectors * SectorSize,
		Source:  "preliminary",
		Note:    "由 P7b 镜像 GPT 的空闲区间推导（LBA 34..63，15360 字节）；最终落点待用户真机 GPT dump 确认后定稿",
	}
}

// RegionOptions tunes SelectRegion.
type RegionOptions struct {
	// MaxBytes caps the chosen capacity; 0 means DefaultMaxBytes.
	MaxBytes uint64
	// MinBytes is the minimum capacity; 0 means MinRegionBytes.
	MinBytes uint64
	// MaxSectors caps the chosen region to a window; 0 means no extra cap
	// beyond the dump's own WindowSectors.
	MaxSectors uint64
}

// SelectRegion picks the largest GPT-free run inside the read window. It never
// returns a region touching LBA 0..33 (the GPT itself) and never one that
// overlaps a partition, because both facts come straight from the dump.
func SelectRegion(dump *gptdump.Dump, opts RegionOptions) (*Region, error) {
	if dump == nil {
		return nil, fail(KindNoRegion, "没有 GPT dump，无法确定空闲区间", nil)
	}
	maxBytes := opts.MaxBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxBytes
	}
	minBytes := opts.MinBytes
	if minBytes == 0 {
		minBytes = MinRegionBytes
	}
	if maxBytes > DefaultMaxBytes {
		maxBytes = DefaultMaxBytes
	}
	var best *gptdump.Run
	for i := range dump.FreeRunsInWindow {
		r := &dump.FreeRunsInWindow[i]
		if r.FirstLBA < gptdump.ReservedSectors {
			continue
		}
		if opts.MaxSectors > 0 && r.Sectors > opts.MaxSectors {
			r2 := *r
			r2.LastLBA = r2.FirstLBA + opts.MaxSectors - 1
			r2.Sectors = opts.MaxSectors
			r2.Bytes = r2.Sectors * SectorSize
			r = &r2
		}
		if best == nil || r.Sectors > best.Sectors {
			best = r
		}
	}
	if best == nil {
		return nil, fail(KindNoRegion, "前 32 MiB 里没有未被任何分区占用的空闲区间",
			fmt.Errorf("free runs in window: %d", len(dump.FreeRunsInWindow)))
	}
	sectors := best.Sectors
	bytes := sectors * SectorSize
	if bytes > maxBytes {
		sectors = maxBytes / SectorSize
		bytes = sectors * SectorSize
	}
	if bytes < minBytes {
		return nil, fail(KindNoRegion,
			fmt.Sprintf("前 32 MiB 内最大空闲区间只有 %d 字节（LBA %d..%d），不足以存放转储", best.Bytes, best.FirstLBA, best.LastLBA),
			fmt.Errorf("need at least %d bytes", minBytes))
	}
	return &Region{
		LBA:     best.FirstLBA,
		Sectors: sectors,
		Bytes:   bytes,
		Source:  "gpt-free-run",
		Note: fmt.Sprintf("GPT 实证空闲区间 LBA %d..%d（最大连续空闲 %d 字节，截取 %d 字节）",
			best.FirstLBA, best.LastLBA, best.Bytes, bytes),
	}, nil
}
