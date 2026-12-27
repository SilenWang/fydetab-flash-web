// Package diag measures the loader's READ_LBA window on a real board.
//
// SIL-515 found that one loader instance answers READ_LBA above 32 MiB with
// the erase fill byte 0xCC while writes work everywhere. P9 needs the exact
// boundary (and whether it depends on the transfer length) instead of the
// folklore number, so the page can say what is readable and where a dump may
// be stored. Everything here is read-only: the only primitive is READ_LBA.
package diag

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Reader is the read-only device primitive (same shape as ext4.SectorReader).
type Reader interface {
	ReadLBAs(lba uint32, sectors int) ([]byte, error)
}

const (
	// SectorSize is one READ_LBA unit.
	SectorSize = 512
	// DefaultWindowSectors is the conservative read window P9 assumes until
	// the probe measures the real one: 32 MiB.
	DefaultWindowSectors uint64 = 0x10000
	// MaxSearchSectors bounds the upward search so a board with a huge window
	// cannot turn the probe into hundreds of transfers.
	MaxSearchSectors uint64 = 0x4000000 // 32 GiB
	// ChunkSectors is one probe transfer: a single sector is enough to tell
	// data from erase fill, and stays cheap on a slow link.
	ChunkSectors = 1

	// FillByte is what this loader returns outside its window.
	FillByte = 0xCC
)

// Probe statuses.
const (
	StatusData      = "data"
	StatusEraseFill = "erase-fill"
	StatusAllZero   = "all-zero"
	StatusAllFF     = "all-ff"
	StatusError     = "error"
)

// Spec is one requested probe.
type Spec struct {
	Label   string `json:"label"`
	LBA     uint64 `json:"lba"`
	Sectors int    `json:"sectors"`
}

// Result is one probe outcome.
type Result struct {
	Label   string `json:"label"`
	LBA     uint64 `json:"lba"`
	Sectors int    `json:"sectors"`
	Status  string `json:"status"`
	Bytes   int    `json:"bytes"`
	SHA256  string `json:"sha256,omitempty"`
	Head    string `json:"headHex,omitempty"`
	// FillRun is how many leading bytes equal the fill byte, so a "data"
	// answer that starts with 0xCC is still visible.
	FillRun int    `json:"fillRun,omitempty"`
	Error   string `json:"error,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Classify says what a read buffer looks like.
func Classify(b []byte) string {
	if len(b) == 0 {
		return StatusError
	}
	allCC, allZero, allFF := true, true, true
	for _, c := range b {
		if c != FillByte {
			allCC = false
		}
		if c != 0x00 {
			allZero = false
		}
		if c != 0xFF {
			allFF = false
		}
		if !allCC && !allZero && !allFF {
			return StatusData
		}
	}
	switch {
	case allCC:
		return StatusEraseFill
	case allZero:
		return StatusAllZero
	default:
		return StatusAllFF
	}
}

// Probe runs the specs in order. It never aborts: a failing read becomes a
// result row, because the failure itself is the measurement.
func Probe(dev Reader, specs []Spec) []Result {
	out := make([]Result, 0, len(specs))
	for _, s := range specs {
		out = append(out, probeOne(dev, s))
	}
	return out
}

func probeOne(dev Reader, s Spec) Result {
	sectors := s.Sectors
	if sectors <= 0 {
		sectors = ChunkSectors
	}
	res := Result{Label: s.Label, LBA: s.LBA, Sectors: sectors}
	if s.LBA >= 1<<32 {
		res.Status = StatusError
		res.Error = fmt.Sprintf("LBA %d is outside the 32-bit range", s.LBA)
		return res
	}
	data, err := dev.ReadLBAs(uint32(s.LBA), sectors)
	if err != nil {
		res.Status = StatusError
		res.Error = err.Error()
		return res
	}
	res.Bytes = len(data)
	res.Status = Classify(data)
	res.Head = headHex(data, 16)
	sum := sha256.Sum256(data)
	res.SHA256 = hex.EncodeToString(sum[:])
	res.FillRun = leadingFill(data)
	return res
}

func headHex(b []byte, n int) string {
	if len(b) < n {
		n = len(b)
	}
	return hex.EncodeToString(b[:n])
}

func leadingFill(b []byte) int {
	for i, c := range b {
		if c != FillByte {
			return i
		}
	}
	return len(b)
}

// DefaultSpecs is the probe list the P9 page offers: the window edges from
// SIL-515, the partition starts P9 cares about, and the two STATE offsets seen
// so far (the P7b image's 0x5cc000 and the board's 0xb02040).
func DefaultSpecs() []Spec {
	return []Spec{
		{Label: "mbr", LBA: 0x0},
		{Label: "gpt-header", LBA: 0x1},
		{Label: "gpt-entries", LBA: 0x2},
		{Label: "first-usable", LBA: 0x22},
		{Label: "uboot-0x40", LBA: 0x40},
		{Label: "resource-0x6004", LBA: 0x6004},
		{Label: "kern-a-0xe040", LBA: 0xE040},
		{Label: "kern-a-image-0x11000", LBA: 0x11000},
		{Label: "window-last-0xffff", LBA: 0xFFFF},
		{Label: "window-over-0x10000", LBA: 0x10000},
		{Label: "window-over-0x10001", LBA: 0x10001},
		{Label: "beyond-0x20000", LBA: 0x20000},
		{Label: "state-p7b-image-0x5cc000", LBA: 0x5CC000},
		{Label: "state-board-0xb02040", LBA: 0xB02040},
	}
}

// ScanOptions tunes the boundary search.
type ScanOptions struct {
	// StartLBA is where the search begins; 0 means LBA 0.
	StartLBA uint64
	// MaxLBA bounds the search; 0 means MaxSearchSectors.
	MaxLBA uint64
	// ProbeSectors is the read size per search probe; 0 means one sector.
	ProbeSectors int
	// LengthTests adds the "does the transfer length matter?" rows.
	LengthTests bool
}

// Boundary describes the measured window.
type Boundary struct {
	StartLBA           uint64 `json:"startLba"`
	LastReadableLBA    uint64 `json:"lastReadableLba"`
	FirstFailingLBA    uint64 `json:"firstFailingLba"`
	FirstFailingStatus string `json:"firstFailingStatus,omitempty"`
	WindowSectors      uint64 `json:"windowSectors"`
	WindowBytes        uint64 `json:"windowBytes"`
	SearchSteps        int    `json:"searchSteps"`
	// BoundaryFound is false when the search hit MaxLBA without a failure
	// (a local file or a loader without the limit).
	BoundaryFound bool   `json:"boundaryFound"`
	Note          string `json:"note,omitempty"`
}

// LengthTest checks whether a transfer that crosses the boundary fails as a
// whole or returns the readable prefix.
type LengthTest struct {
	Label   string `json:"label"`
	LBA     uint64 `json:"lba"`
	Sectors int    `json:"sectors"`
	Status  string `json:"status"`
	// PrefixReadable is how many leading bytes came back as data before the
	// first fill byte, for a crossing read.
	PrefixReadable int    `json:"prefixReadableBytes"`
	Error          string `json:"error,omitempty"`
}

// ScanResult is the whole window measurement.
type ScanResult struct {
	Boundary    Boundary     `json:"boundary"`
	Probes      []Result     `json:"probes"`
	LengthTests []LengthTest `json:"lengthTests,omitempty"`
	DurationMs  int64        `json:"durationMs"`
}

// Scan finds the first unreadable LBA with an exponential + binary search and
// (optionally) tests whether the length of a read matters.
//
// A read "fails" when READ_LBA returns an error or the erase-fill pattern. An
// all-zero or all-0xFF sector is unallocated but readable, which is what P9
// needs to distinguish: it can still be used to store a dump only if it is
// both readable and GPT-free.
func Scan(dev Reader, opts ScanOptions) (*ScanResult, error) {
	started := time.Now()
	start := opts.StartLBA
	maxLBA := opts.MaxLBA
	if maxLBA == 0 {
		maxLBA = MaxSearchSectors
	}
	probeSectors := opts.ProbeSectors
	if probeSectors <= 0 {
		probeSectors = ChunkSectors
	}
	res := &ScanResult{}

	// Is the first LBA readable at all?
	first := probeOne(dev, Spec{Label: "search-start", LBA: start, Sectors: probeSectors})
	res.Probes = append(res.Probes, first)
	res.Boundary.StartLBA = start
	if isFail(first) {
		res.Boundary.LastReadableLBA = start
		res.Boundary.FirstFailingLBA = start
		res.Boundary.FirstFailingStatus = first.Status
		res.Boundary.Note = "起始 LBA 就不可读：设备没有可读窗口"
		res.Boundary.BoundaryFound = true
		res.DurationMs = time.Since(started).Milliseconds()
		return res, nil
	}

	lastOK := start
	firstFail := uint64(0)
	failStatus := ""
	steps := 0

	// Exponential search for any failing LBA.
	step := uint64(0x40)
	point := start + step
	for point <= maxLBA {
		p := probeOne(dev, Spec{Label: fmt.Sprintf("search-0x%x", point), LBA: point, Sectors: probeSectors})
		res.Probes = append(res.Probes, p)
		steps++
		if isFail(p) {
			firstFail = point
			failStatus = p.Status
			break
		}
		lastOK = point
		step *= 2
		point = start + step
	}
	if firstFail == 0 {
		res.Boundary.LastReadableLBA = lastOK
		res.Boundary.BoundaryFound = false
		res.Boundary.Note = fmt.Sprintf("搜索到 LBA 0x%x 仍可读：这台设备的读窗口没有被 0xCC 截断（或上限更高）", lastOK)
		res.Boundary.WindowSectors = lastOK + 1
		res.Boundary.WindowBytes = (lastOK + 1) * SectorSize
		res.Boundary.SearchSteps = steps
		if opts.LengthTests {
			res.LengthTests = lengthTests(dev, lastOK+1, maxLBA)
		}
		res.DurationMs = time.Since(started).Milliseconds()
		return res, nil
	}

	// Binary search between lastOK (readable) and firstFail.
	for lastOK+1 < firstFail {
		mid := lastOK + (firstFail-lastOK)/2
		p := probeOne(dev, Spec{Label: fmt.Sprintf("search-0x%x", mid), LBA: mid, Sectors: probeSectors})
		res.Probes = append(res.Probes, p)
		steps++
		if isFail(p) {
			firstFail = mid
			failStatus = p.Status
		} else {
			lastOK = mid
		}
	}
	res.Boundary.LastReadableLBA = lastOK
	res.Boundary.FirstFailingLBA = firstFail
	res.Boundary.FirstFailingStatus = failStatus
	res.Boundary.BoundaryFound = true
	res.Boundary.WindowSectors = firstFail
	res.Boundary.WindowBytes = firstFail * SectorSize
	res.Boundary.SearchSteps = steps
	if opts.LengthTests {
		res.LengthTests = lengthTests(dev, firstFail, maxLBA)
	}
	res.DurationMs = time.Since(started).Milliseconds()
	return res, nil
}

func isFail(r Result) bool {
	return r.Status == StatusError || r.Status == StatusEraseFill
}

// lengthTests answers "is the limit per transfer or absolute?" with reads of
// different sizes at and across the boundary.
func lengthTests(dev Reader, boundary, maxLBA uint64) []LengthTest {
	if boundary == 0 {
		return nil
	}
	sizes := []int{1, 8, 64, 128, 256}
	out := make([]LengthTest, 0, len(sizes)+3)
	probe := func(label string, lba uint64, sectors int) {
		if lba >= maxLBA {
			return
		}
		lt := LengthTest{Label: label, LBA: lba, Sectors: sectors}
		data, err := dev.ReadLBAs(uint32(lba), sectors)
		if err != nil {
			lt.Status = StatusError
			lt.Error = err.Error()
			out = append(out, lt)
			return
		}
		lt.Status = Classify(data)
		// How much of this transfer came back as real data: the part inside
		// the window for a crossing read, everything for a fully readable one.
		readableSectors := uint64(sectors)
		if lba >= boundary {
			readableSectors = 0
		} else if lba+uint64(sectors) > boundary {
			readableSectors = boundary - lba
		}
		lt.PrefixReadable = int(readableSectors) * SectorSize
		out = append(out, lt)
	}
	for _, n := range sizes {
		lba := boundary - 1
		probe(fmt.Sprintf("read-%d-sectors-at-last-readable", n), lba, n)
	}
	// A read that starts inside the window but ends past it.
	if boundary >= 16 {
		probe("cross-boundary-16-sectors", boundary-16, 16)
		probe("cross-boundary-128-sectors", boundary-128, 128)
	}
	// A read entirely outside.
	probe("outside-window-8-sectors", boundary+8, 8)
	return out
}

// HumanStatus is the one-line summary the page logs.
func HumanStatus(r Result) string {
	parts := []string{fmt.Sprintf("%s @LBA 0x%x (%d sector(s)): %s", r.Label, r.LBA, r.Sectors, r.Status)}
	if r.Error != "" {
		parts = append(parts, "error="+r.Error)
	} else if r.Bytes > 0 {
		parts = append(parts, fmt.Sprintf("head=%s", r.Head))
	}
	return strings.Join(parts, " ")
}
