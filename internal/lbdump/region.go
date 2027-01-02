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

// BootROM/bootloader structures that live outside the GPT but inside the read
// window. The P15 dump wrote from the start of the device GPT's largest free
// run (LBA 34..16383), which covered LBA 64 and left the device's New IDB
// ("RKNS") unreadable — the next flash then failed with
// `LBA 64 有非 IDB 字节（magic b709b81d）` (SIL-1749).
//
// Evidence for the reserved range:
//
//   - LBA 64 is RK_IDB_SECTOR, where the BootROM reads the New IDB;
//   - the P15/P16 image's New IDB is 264 KiB = 270,336 B = 528 sectors
//     (`uf --dry-run` reports `idbBytes=270336`);
//   - the same image's raw bytes at LBA 64..: the IDB is non-zero through LBA
//     531 and zero after it, i.e. it ends inside the 528-sector block.
//
// The reservation is 576 sectors (288 KiB, LBA 64..639): the whole IDB block
// plus a 48-sector margin, so a differently-sized IDB from the same build
// chain still fits. Treating it as reserved only shrinks the dump region (the
// largest usable run on the real device becomes LBA 640..16383, ~7.7 MiB); it
// never moves a write into the IDB.
const (
	// BootloaderReservedFirstLBA is the first sector of the BootROM IDB block.
	BootloaderReservedFirstLBA uint64 = 64
	// BootloaderReservedSectors is the reserved block length in sectors.
	BootloaderReservedSectors uint64 = 576
)

// BootloaderReservedLastLBA is the inclusive end of the reserved IDB block.
func BootloaderReservedLastLBA() uint64 {
	return BootloaderReservedFirstLBA + BootloaderReservedSectors - 1
}

// BootloaderReservedRange returns the inclusive LBA range the collector must
// never write to.
func BootloaderReservedRange() (first, last uint64) {
	return BootloaderReservedFirstLBA, BootloaderReservedLastLBA()
}

// OverlapsBootloader reports whether the inclusive sector range
// [lba, lba+sectors) touches the BootROM IDB block.
func OverlapsBootloader(lba, sectors uint64) bool {
	if sectors == 0 {
		return false
	}
	first, last := BootloaderReservedRange()
	end := lba + sectors - 1
	if end < lba { // overflow
		return true
	}
	return lba <= last && end >= first
}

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

// SelectRegion picks the largest GPT-free run inside the read window that does
// not overlap the BootROM IDB block (LBA 64..639, see BootloaderReservedFirstLBA).
// It never returns a region touching LBA 0..33 (the GPT itself) and never one
// that overlaps a partition, because both facts come straight from the dump.
//
// The IDB is not described by the GPT — on the real device the free run is
// LBA 34..16383 while the IDB sits at LBA 64 — so it is subtracted explicitly
// from every free run instead of being taken on trust. That keeps the space
// above the IDB usable (LBA 640..16383) rather than dropping the whole run,
// which would leave only the 15 KiB below LBA 64.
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
	resFirst, resLast := BootloaderReservedRange()
	var best *gptdump.Run
	for i := range dump.FreeRunsInWindow {
		run := &dump.FreeRunsInWindow[i]
		for _, seg := range usableSegments(*run, resFirst, resLast) {
			if seg.FirstLBA < gptdump.ReservedSectors {
				continue
			}
			if opts.MaxSectors > 0 && seg.Sectors > opts.MaxSectors {
				seg = gptdump.Run{
					FirstLBA: seg.FirstLBA,
					LastLBA:  seg.FirstLBA + opts.MaxSectors - 1,
					Sectors:  opts.MaxSectors,
					Bytes:    opts.MaxSectors * SectorSize,
				}
			}
			if best == nil || seg.Sectors > best.Sectors {
				s := seg
				best = &s
			}
		}
	}
	if best == nil {
		return nil, fail(KindNoRegion,
			fmt.Sprintf("前 32 MiB 里没有避开 BootROM IDB 保留区（LBA %d..%d）的 GPT 空闲区间", resFirst, resLast),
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
			fmt.Sprintf("前 32 MiB 内避开 IDB 后的最大空闲区间只有 %d 字节（LBA %d..%d），不足以存放转储", best.Bytes, best.FirstLBA, best.LastLBA),
			fmt.Errorf("need at least %d bytes", minBytes))
	}
	return &Region{
		LBA:     best.FirstLBA,
		Sectors: sectors,
		Bytes:   bytes,
		Source:  "gpt-free-run",
		Note: fmt.Sprintf("GPT 实证空闲区间 LBA %d..%d，已避开 BootROM IDB 保留区 LBA %d..%d（最大可用 %d 字节，截取 %d 字节）",
			best.FirstLBA, best.LastLBA, resFirst, resLast, best.Bytes, bytes),
	}, nil
}

// usableSegments splits one GPT-free run around the reserved IDB block.
func usableSegments(run gptdump.Run, resFirst, resLast uint64) []gptdump.Run {
	if run.Sectors == 0 || run.LastLBA < run.FirstLBA {
		return nil
	}
	// No overlap: the run is usable as-is.
	if run.LastLBA < resFirst || run.FirstLBA > resLast {
		return []gptdump.Run{run}
	}
	var out []gptdump.Run
	if run.FirstLBA < resFirst {
		end := resFirst - 1
		if end > run.LastLBA {
			end = run.LastLBA
		}
		out = append(out, lbaRange(run.FirstLBA, end))
	}
	if run.LastLBA > resLast {
		first := resLast + 1
		if first < run.FirstLBA {
			first = run.FirstLBA
		}
		out = append(out, lbaRange(first, run.LastLBA))
	}
	return out
}

// lbaRange builds a Run from an inclusive LBA range.
func lbaRange(first, last uint64) gptdump.Run {
	sectors := last - first + 1
	return gptdump.Run{FirstLBA: first, LastLBA: last, Sectors: sectors, Bytes: sectors * SectorSize}
}
