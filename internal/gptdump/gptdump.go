// Package gptdump decodes a device's GPT in full and reports which parts of
// the loader's read window (the first 32 MiB) are actually unallocated.
//
// P9 needs two facts from a real board before it can store anything in low
// LBAs: the complete partition table (the factory table differs from the
// image's, as the 232 GiB STATE shows) and the gaps inside the window that no
// partition or GPT structure owns. This package only reads through
// READ_LBA; it has no write path.
package gptdump

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"unicode/utf16"
)

// Reader is the only device capability needed: read sectors of 512 bytes at an
// absolute LBA. *rockusb.Session satisfies it on the page and cmd/p9 tools
// satisfy it with a file.
type Reader interface {
	ReadLBAs(lba uint32, sectors int) ([]byte, error)
}

const (
	// SectorSize is the rockusb addressing unit.
	SectorSize = 512
	// WindowSectors is the loader's documented read window (32 MiB). The P9
	// probe measures the real boundary; this is the default used when no
	// boundary has been measured.
	WindowSectors uint64 = 0x10000
	// ReservedSectors is the primary GPT region: protective MBR (LBA 0),
	// header (LBA 1) and the 32-sector entry array (LBA 2..33). Nothing may
	// be written below or into it.
	ReservedSectors uint64 = 34

	headerLBA     = 1
	minHeaderSize = 92
	minEntrySize  = 128
	maxEntries    = 1024
	maxTableBytes = 1 << 20
	signature     = "EFI PART"
)

// Header is one GPT header as found on disk.
type Header struct {
	LBA          uint64 `json:"lba"`
	CurrentLBA   uint64 `json:"currentLba"`
	BackupLBA    uint64 `json:"backupLba"`
	FirstUsable  uint64 `json:"firstUsableLba"`
	LastUsable   uint64 `json:"lastUsableLba"`
	DiskGUID     string `json:"diskGuid"`
	EntriesLBA   uint64 `json:"entriesLba"`
	EntriesCount uint32 `json:"entriesCount"`
	EntriesSize  uint32 `json:"entriesSize"`
	EntriesCRC   uint32 `json:"entriesCrc"`
	CRCOK        bool   `json:"crcOk"`
}

// Entry is one non-empty partition entry.
type Entry struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	TypeGUID string `json:"typeGuid"`
	UniqueID string `json:"uniqueGuid"`
	FirstLBA uint64 `json:"firstLba"`
	LastLBA  uint64 `json:"lastLba"`
	Sectors  uint64 `json:"sectors"`
	Bytes    uint64 `json:"bytes"`
	Attrs    uint64 `json:"attrs"`
	// InWindow reports whether the whole partition lies inside the read window.
	InWindow bool `json:"inWindow"`
	// OverlapsReserved reports an entry starting inside LBA 0..33, which would
	// make the table itself unsafe.
	OverlapsReserved bool `json:"overlapsReserved,omitempty"`
}

// Run is an inclusive range of unallocated sectors.
type Run struct {
	FirstLBA uint64 `json:"firstLba"`
	LastLBA  uint64 `json:"lastLba"`
	Sectors  uint64 `json:"sectors"`
	Bytes    uint64 `json:"bytes"`
}

// Dump is the complete low-LBA picture of a device.
type Dump struct {
	// TableSource is "primary" or "backup": which header the entries came from.
	TableSource string  `json:"tableSource"`
	Primary     *Header `json:"primary,omitempty"`
	PrimaryErr  string  `json:"primaryError,omitempty"`
	Backup      *Header `json:"backup,omitempty"`
	BackupErr   string  `json:"backupError,omitempty"`
	Entries     []Entry `json:"entries"`
	// WindowSectors is the range the free-run search was limited to.
	WindowSectors     uint64   `json:"windowSectors"`
	FreeRunsInWindow  []Run    `json:"freeRunsInWindow"`
	FreeBytesInWindow uint64   `json:"freeBytesInWindow"`
	Notes             []string `json:"notes,omitempty"`
}

// Error is a classified GPT failure.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Message + ": " + e.Detail
	}
	return e.Message
}

// Error kinds.
const (
	KindNoTable = "no-gpt"
	KindRead    = "device-read"
	KindCorrupt = "gpt-corrupt"
)

func fail(kind, message string, cause error) *Error {
	e := &Error{Kind: kind, Message: message}
	if cause != nil {
		e.Detail = cause.Error()
	}
	return e
}

// KindOf extracts the kind of a gptdump error ("internal" otherwise).
func KindOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := err.(*Error); ok {
		return e.Kind
	}
	return "internal"
}

// DumpGPT reads the primary GPT (falling back to the backup header when the
// primary is unreadable or fails its CRC) and computes the unallocated runs
// inside the first windowSectors LBAs. windowSectors=0 means WindowSectors.
//
// The backup header usually lives at the end of the disk, far outside the
// loader's read window, so a backup read failure is recorded as a note rather
// than an error when the primary table verifies.
func DumpGPT(dev Reader, windowSectors uint64) (*Dump, error) {
	if windowSectors == 0 {
		windowSectors = WindowSectors
	}
	d := &Dump{WindowSectors: windowSectors}

	primary, perr := readHeader(dev, headerLBA)
	if primary != nil {
		d.Primary = primary
	}
	if perr == nil {
		entries, eerr := readEntries(dev, primary)
		if eerr == nil {
			d.TableSource = "primary"
			d.Entries = entries
		} else {
			perr = eerr
		}
	}
	if d.TableSource == "" {
		// Primary failed. Try the backup location the primary header names
		// (the header is decoded even when its CRC is wrong).
		d.PrimaryErr = errText(perr)
		if primary == nil || primary.BackupLBA == 0 || primary.BackupLBA >= 1<<32 {
			return d, fail(KindNoTable, "读不到有效的 GPT 主表，且无法确定备份表位置", perr)
		}
		backup, berr := readHeader(dev, primary.BackupLBA)
		if backup != nil {
			d.Backup = backup
		}
		if berr == nil {
			entries, eerr := readEntries(dev, backup)
			if eerr == nil {
				d.TableSource = "backup"
				d.Entries = entries
				d.Notes = append(d.Notes, fmt.Sprintf("主 GPT 无效（%v），已回退到备份表 LBA %d", perr, backup.LBA))
			} else {
				berr = eerr
			}
		}
		if d.TableSource == "" {
			d.BackupErr = errText(berr)
			return d, fail(KindNoTable, "主 GPT 与备份 GPT 都无法解析", fmt.Errorf("primary: %v; backup: %v", errText(perr), errText(berr)))
		}
	} else if primary != nil {
		// The primary is good; still report whether the backup is readable so
		// the diagnostics can say "backup is outside the 32 MiB window".
		if primary.BackupLBA >= 1<<32 {
			d.BackupErr = "备份 GPT LBA 超出 32 位范围"
		} else if backup, berr := readHeader(dev, primary.BackupLBA); berr == nil {
			d.Backup = backup
		} else {
			d.BackupErr = errText(berr)
		}
	}

	hdr := d.Primary
	if d.TableSource == "backup" {
		hdr = d.Backup
	}
	d.Entries = annotate(d.Entries, hdr, windowSectors, d)
	d.FreeRunsInWindow = freeRuns(d.Entries, windowSectors)
	for _, r := range d.FreeRunsInWindow {
		d.FreeBytesInWindow += r.Bytes
	}
	return d, nil
}

// annotate fills InWindow/OverlapsReserved and records notes about entries
// beyond the window or overlapping the reserved GPT area.
func annotate(entries []Entry, hdr *Header, window uint64, d *Dump) []Entry {
	for i := range entries {
		e := &entries[i]
		e.InWindow = e.LastLBA < window
		if e.FirstLBA < ReservedSectors {
			e.OverlapsReserved = true
			d.Notes = append(d.Notes, fmt.Sprintf("警告：分区 %q 起始 LBA %d 落在 GPT 保留区（0..%d）内", e.Name, e.FirstLBA, ReservedSectors-1))
		}
		if e.LastLBA >= window && e.FirstLBA < window {
			d.Notes = append(d.Notes, fmt.Sprintf("分区 %q（LBA %d..%d）跨越 32 MiB 窗口边界", e.Name, e.FirstLBA, e.LastLBA))
		}
	}
	if hdr != nil && hdr.LastUsable > 0 {
		for _, e := range entries {
			if e.LastLBA > hdr.LastUsable {
				d.Notes = append(d.Notes, fmt.Sprintf("分区 %q 结束 LBA %d 超出 lastUsable %d", e.Name, e.LastLBA, hdr.LastUsable))
			}
		}
	}
	return entries
}

// freeRuns returns the unallocated inclusive runs inside [ReservedSectors,
// window), assuming entries do not overlap (a corrupt/overlapping table can
// only shrink the free space, never enlarge it).
func freeRuns(entries []Entry, window uint64) []Run {
	var runs []Run
	cursor := ReservedSectors
	if window <= cursor {
		return runs
	}
	// Sort entries by FirstLBA without mutating the caller's slice.
	sorted := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.LastLBA < e.FirstLBA || e.LastLBA < cursor || e.FirstLBA >= window {
			continue
		}
		sorted = append(sorted, e)
	}
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j-1].FirstLBA > sorted[j].FirstLBA; j-- {
			sorted[j-1], sorted[j] = sorted[j], sorted[j-1]
		}
	}
	for _, e := range sorted {
		if e.FirstLBA > cursor {
			end := e.FirstLBA
			if end > window {
				end = window
			}
			if end > cursor {
				runs = append(runs, Run{FirstLBA: cursor, LastLBA: end - 1, Sectors: end - cursor, Bytes: (end - cursor) * SectorSize})
			}
		}
		if e.LastLBA+1 > cursor {
			cursor = e.LastLBA + 1
		}
		if cursor >= window {
			break
		}
	}
	if cursor < window {
		runs = append(runs, Run{FirstLBA: cursor, LastLBA: window - 1, Sectors: window - cursor, Bytes: (window - cursor) * SectorSize})
	}
	return runs
}

func readHeader(dev Reader, lba uint64) (*Header, error) {
	if lba >= 1<<32 {
		return nil, fmt.Errorf("GPT header LBA %d is outside the 32-bit range", lba)
	}
	raw, err := dev.ReadLBAs(uint32(lba), 1)
	if err != nil {
		return nil, err
	}
	if len(raw) < SectorSize {
		return nil, fmt.Errorf("short GPT header read (%d bytes)", len(raw))
	}
	if string(raw[0:8]) != signature {
		return nil, fmt.Errorf("LBA %d is not a GPT header (signature %q)", lba, printable(raw[0:8]))
	}
	hdrSize := binary.LittleEndian.Uint32(raw[12:16])
	if hdrSize < minHeaderSize || hdrSize > SectorSize {
		return nil, fmt.Errorf("GPT header size %d", hdrSize)
	}
	var diskGUID [16]byte
	copy(diskGUID[:], raw[56:72])
	h := &Header{
		LBA:          lba,
		CurrentLBA:   binary.LittleEndian.Uint64(raw[24:32]),
		BackupLBA:    binary.LittleEndian.Uint64(raw[32:40]),
		FirstUsable:  binary.LittleEndian.Uint64(raw[40:48]),
		LastUsable:   binary.LittleEndian.Uint64(raw[48:56]),
		DiskGUID:     FormatGUID(diskGUID),
		EntriesLBA:   binary.LittleEndian.Uint64(raw[72:80]),
		EntriesCount: binary.LittleEndian.Uint32(raw[80:84]),
		EntriesSize:  binary.LittleEndian.Uint32(raw[84:88]),
		EntriesCRC:   binary.LittleEndian.Uint32(raw[88:92]),
	}
	stored := binary.LittleEndian.Uint32(raw[16:20])
	check := append([]byte(nil), raw[:hdrSize]...)
	check[16], check[17], check[18], check[19] = 0, 0, 0, 0
	if got := crc32.ChecksumIEEE(check); got != stored {
		h.CRCOK = false
		return h, fmt.Errorf("header CRC mismatch (stored 0x%08X, computed 0x%08X)", stored, got)
	}
	h.CRCOK = true
	return h, nil
}

func readEntries(dev Reader, hdr *Header) ([]Entry, error) {
	if hdr == nil {
		return nil, fmt.Errorf("no header")
	}
	if hdr.EntriesCount == 0 || hdr.EntriesCount > maxEntries || hdr.EntriesSize < minEntrySize || hdr.EntriesSize%8 != 0 {
		return nil, fail(KindCorrupt, "GPT 分区项数组的大小不合理", fmt.Errorf("count %d size %d", hdr.EntriesCount, hdr.EntriesSize))
	}
	entriesBytes := uint64(hdr.EntriesCount) * uint64(hdr.EntriesSize)
	if entriesBytes > maxTableBytes {
		return nil, fail(KindCorrupt, "GPT 分区项数组过大", fmt.Errorf("%d bytes", entriesBytes))
	}
	sectors := int((entriesBytes + SectorSize - 1) / SectorSize)
	if hdr.EntriesLBA >= 1<<32 || hdr.EntriesLBA+uint64(sectors) > 1<<32 {
		return nil, fail(KindCorrupt, "GPT 分区项数组超出 32 位 LBA 范围", nil)
	}
	raw, err := dev.ReadLBAs(uint32(hdr.EntriesLBA), sectors)
	if err != nil {
		return nil, fail(KindRead, "读取 GPT 分区项失败", err)
	}
	if uint64(len(raw)) < entriesBytes {
		return nil, fail(KindRead, "GPT 分区项读取不完整", fmt.Errorf("got %d of %d bytes", len(raw), entriesBytes))
	}
	if got := crc32.ChecksumIEEE(raw[:entriesBytes]); got != hdr.EntriesCRC {
		return nil, fail(KindCorrupt, "GPT 分区项 CRC 不符", fmt.Errorf("stored 0x%08X, computed 0x%08X", hdr.EntriesCRC, got))
	}
	entries := make([]Entry, 0, hdr.EntriesCount)
	for i := 0; i < int(hdr.EntriesCount); i++ {
		off := i * int(hdr.EntriesSize)
		ent := raw[off : off+int(hdr.EntriesSize)]
		var typeGUID [16]byte
		copy(typeGUID[:], ent[0:16])
		if typeGUID == [16]byte{} {
			continue
		}
		var unique [16]byte
		copy(unique[:], ent[16:32])
		first := binary.LittleEndian.Uint64(ent[32:40])
		last := binary.LittleEndian.Uint64(ent[40:48])
		var sectors uint64
		if last >= first {
			sectors = last - first + 1
		}
		entries = append(entries, Entry{
			Index:    i,
			Name:     decodeUTF16(ent[56:128]),
			TypeGUID: FormatGUID(typeGUID),
			UniqueID: FormatGUID(unique),
			FirstLBA: first,
			LastLBA:  last,
			Sectors:  sectors,
			Bytes:    sectors * SectorSize,
			Attrs:    binary.LittleEndian.Uint64(ent[48:56]),
		})
	}
	return entries, nil
}

// decodeUTF16 decodes the fixed 72-byte partition name (UCS-2, NUL padded).
func decodeUTF16(b []byte) string {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u := binary.LittleEndian.Uint16(b[i : i+2])
		if u == 0 {
			break
		}
		units = append(units, u)
	}
	return strings.TrimSpace(string(utf16.Decode(units)))
}

// FormatGUID renders an EFI mixed-endian GUID.
func FormatGUID(b [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%x",
		binary.LittleEndian.Uint32(b[0:4]),
		binary.LittleEndian.Uint16(b[4:6]),
		binary.LittleEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16])
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func printable(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c >= 32 && c < 127 {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('.')
		}
	}
	return sb.String()
}
