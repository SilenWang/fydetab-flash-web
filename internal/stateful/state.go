package stateful

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"unicode/utf16"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
)

// GPT constants (UEFI 2.x, 5.3.3).
const (
	gptHeaderLBA    = 1
	gptHeaderMin    = 92
	gptEntryMin     = 128
	gptMaxEntries   = 1024
	gptSignature    = "EFI PART"
	gptRev1         = 0x00010000
	linuxFSDataType = "0fc63daf-8483-4772-8e79-3d69d8477de4"
)

// Partition is the GPT entry the export reads from.
type Partition struct {
	Index    int    `json:"index"`
	Name     string `json:"name"`
	TypeGUID string `json:"typeGuid"`
	FirstLBA uint64 `json:"firstLba"`
	LastLBA  uint64 `json:"lastLba"` // inclusive
	Sectors  uint64 `json:"sectors"`
	Bytes    uint64 `json:"bytes"`
	// Warnings carries what was odd but not fatal about the match (label
	// present with an unexpected type GUID, or no label match at all).
	Warnings []string `json:"warnings,omitempty"`
	// PTUUID/ETag style identity of the table the entry came from, so a report
	// can be tied to one disk.
	DiskGUID string `json:"diskGuid"`
}

// gptEntry is one decoded GPT partition entry.
type gptEntry struct {
	Index    int
	TypeGUID string
	Unique   string
	FirstLBA uint64
	LastLBA  uint64
	Attrs    uint64
	Name     string
}

// gptHeader is the decoded on-disk header.
type gptHeader struct {
	CurrentLBA   uint64
	BackupLBA    uint64
	FirstUsable  uint64
	LastUsable   uint64
	DiskGUID     string
	EntriesLBA   uint64
	EntriesCount uint32
	EntriesSize  uint32
	EntriesCRC   uint32
	LBA          uint64 // where this header was read from
}

// LocateState finds the partition the debug logs live on.
//
// The rule is the one the task states: an entry named STATE with the Linux
// filesystem data type GUID. If no entry carries that label, every
// Linux-filesystem-data partition is probed for an ext4 superblock; exactly
// one match is accepted with a warning, because a lost label is a common
// outcome of re-partitioning and the filesystem itself is unambiguous.
func LocateState(dev ext4.SectorReader) (*Partition, error) {
	hdr, entries, err := readGPT(dev)
	if err != nil {
		return nil, err
	}

	var labelled []gptEntry
	var linuxData []gptEntry
	for _, e := range entries {
		if strings.EqualFold(e.Name, "STATE") {
			labelled = append(labelled, e)
		}
		if strings.EqualFold(e.TypeGUID, linuxFSDataType) {
			linuxData = append(linuxData, e)
		}
	}

	pick := func(e gptEntry, warnings []string) (*Partition, error) {
		if e.LastLBA < e.FirstLBA {
			return nil, fail(KindNoPartition, "GPT 里的 STATE 分区起止 LBA 颠倒",
				fmt.Errorf("entry %d: first %d, last %d", e.Index, e.FirstLBA, e.LastLBA))
		}
		sectors := e.LastLBA - e.FirstLBA + 1
		if sectors < 16 {
			return nil, fail(KindNoPartition, "GPT 里的 STATE 分区小得不像文件系统",
				fmt.Errorf("entry %d: %d sectors", e.Index, sectors))
		}
		if hdr.LastUsable > 0 && e.LastLBA > hdr.LastUsable {
			return nil, fail(KindNoPartition, "GPT 里的 STATE 分区超出磁盘可用范围",
				fmt.Errorf("entry %d: last LBA %d > last usable %d", e.Index, e.LastLBA, hdr.LastUsable))
		}
		return &Partition{
			Index:    e.Index,
			Name:     e.Name,
			TypeGUID: e.TypeGUID,
			FirstLBA: e.FirstLBA,
			LastLBA:  e.LastLBA,
			Sectors:  sectors,
			Bytes:    sectors * ext4.SectorSize,
			Warnings: warnings,
			DiskGUID: hdr.DiskGUID,
		}, nil
	}

	switch len(labelled) {
	case 1:
		var warnings []string
		if !strings.EqualFold(labelled[0].TypeGUID, linuxFSDataType) {
			warnings = append(warnings, fmt.Sprintf(
				"STATE 分区的类型 GUID 是 %s（Linux 文件系统通常是 %s），仍按标签使用它",
				labelled[0].TypeGUID, linuxFSDataType))
		}
		return pick(labelled[0], warnings)
	case 0:
		// Fall through to the ext4 probe.
	default:
		return nil, fail(KindNoPartition, "GPT 里有多个 STATE 分区，无法判断该读哪个", nil)
	}

	if len(linuxData) == 0 {
		return nil, fail(KindNoPartition, notPartitionMessage(entries), nil)
	}
	// No label: accept the only Linux-filesystem-data partition that really
	// holds an ext4 superblock.
	var hits []gptEntry
	for _, e := range linuxData {
		if e.LastLBA < e.FirstLBA || e.LastLBA-e.FirstLBA+1 < 16 {
			continue
		}
		if _, err := probeExt4(dev, e.FirstLBA); err == nil {
			hits = append(hits, e)
		}
	}
	if len(hits) == 1 {
		return pick(hits[0], []string{fmt.Sprintf(
			"GPT 里没有标签为 STATE 的分区；按 ext4 超级块选中了第 %d 个分区（LBA %d..%d）",
			hits[0].Index, hits[0].FirstLBA, hits[0].LastLBA)})
	}
	if len(hits) > 1 {
		names := make([]string, 0, len(hits))
		for _, e := range hits {
			names = append(names, fmt.Sprintf("%s@%d", e.Name, e.FirstLBA))
		}
		return nil, fail(KindNoPartition, "GPT 里没有 STATE 标签，且有多个 ext4 分区",
			fmt.Errorf("candidates: %s", strings.Join(names, ", ")))
	}
	return nil, fail(KindNoPartition, notPartitionMessage(entries), nil)
}

func notPartitionMessage(entries []gptEntry) string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name != "" {
			names = append(names, e.Name)
		}
	}
	if len(names) == 0 {
		return "GPT 里没有任何分区项，找不到 STATE 分区"
	}
	return "GPT 里没有 STATE 分区（现有分区：" + strings.Join(names, ", ") + "）"
}

// probeExt4 checks the ext4 superblock magic at a partition start. It reads
// the two sectors the superblock lives in and nothing else.
func probeExt4(dev ext4.SectorReader, firstLBA uint64) (uint16, error) {
	if firstLBA+2 > 1<<32 {
		return 0, fmt.Errorf("stateful: partition LBA %d is outside the 32-bit range", firstLBA)
	}
	data, err := dev.ReadLBAs(uint32(firstLBA+2), 2)
	if err != nil {
		return 0, err
	}
	if len(data) < 1024 {
		return 0, fmt.Errorf("stateful: short superblock read (%d bytes)", len(data))
	}
	magic := binary.LittleEndian.Uint16(data[56:58])
	if magic != 0xEF53 {
		return magic, fmt.Errorf("stateful: no ext4 magic at LBA %d (got 0x%04X)", firstLBA, magic)
	}
	return magic, nil
}

// readGPT reads and validates the primary header, falling back to the backup
// header when the primary is unreadable or its CRC does not verify.
func readGPT(dev ext4.SectorReader) (*gptHeader, []gptEntry, error) {
	primary, perr := readGPTHeader(dev, gptHeaderLBA)
	var hdr *gptHeader
	if perr == nil {
		hdr = primary
	} else if primary != nil && primary.BackupLBA > 0 && primary.BackupLBA < 1<<32 {
		backup, berr := readGPTHeader(dev, primary.BackupLBA)
		if berr != nil {
			return nil, nil, fail(KindNoPartition, "主 GPT 与备份 GPT 都无法解析",
				fmt.Errorf("primary: %v; backup: %v", perr, berr))
		}
		hdr = backup
	} else {
		return nil, nil, fail(KindNoPartition, "读不到有效的 GPT（设备可能没有分区表）", perr)
	}

	entriesBytes := uint64(hdr.EntriesCount) * uint64(hdr.EntriesSize)
	if hdr.EntriesCount == 0 || hdr.EntriesCount > gptMaxEntries || hdr.EntriesSize < gptEntryMin ||
		hdr.EntriesSize%8 != 0 || entriesBytes > 1<<20 {
		return nil, nil, fail(KindNoPartition, "GPT 分区项数组的大小不合理",
			fmt.Errorf("count %d size %d", hdr.EntriesCount, hdr.EntriesSize))
	}
	if hdr.EntriesLBA+entriesBytes/512 > 1<<32 {
		return nil, nil, fail(KindNoPartition, "GPT 分区项数组超出 32 位 LBA 范围", nil)
	}
	raw, err := dev.ReadLBAs(uint32(hdr.EntriesLBA), int(entriesBytes/512))
	if err != nil {
		return nil, nil, fail(KindRead, "读取 GPT 分区项失败", err)
	}
	if got := crc32.ChecksumIEEE(raw); got != hdr.EntriesCRC {
		return nil, nil, fail(KindNoPartition, "GPT 分区项 CRC 不符",
			fmt.Errorf("stored 0x%08X, computed 0x%08X", hdr.EntriesCRC, got))
	}

	entries := make([]gptEntry, 0, hdr.EntriesCount)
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
		name := decodeUTF16(ent[56:128])
		entries = append(entries, gptEntry{
			Index:    i,
			TypeGUID: formatGUID(typeGUID),
			Unique:   formatGUID(unique),
			FirstLBA: binary.LittleEndian.Uint64(ent[32:40]),
			LastLBA:  binary.LittleEndian.Uint64(ent[40:48]),
			Attrs:    binary.LittleEndian.Uint64(ent[48:56]),
			Name:     name,
		})
	}
	return hdr, entries, nil
}

func readGPTHeader(dev ext4.SectorReader, lba uint64) (*gptHeader, error) {
	if lba >= 1<<32 {
		return nil, fmt.Errorf("stateful: GPT header LBA %d is outside the 32-bit range", lba)
	}
	raw, err := dev.ReadLBAs(uint32(lba), 1)
	if err != nil {
		return nil, err
	}
	if len(raw) < 512 {
		return nil, fmt.Errorf("stateful: short GPT header read (%d bytes)", len(raw))
	}
	if string(raw[0:8]) != gptSignature {
		return nil, fmt.Errorf("stateful: LBA %d is not a GPT header (signature %q)", lba, raw[0:8])
	}
	hdrSize := binary.LittleEndian.Uint32(raw[12:16])
	if hdrSize < gptHeaderMin || hdrSize > 512 {
		return nil, fmt.Errorf("stateful: GPT header size %d", hdrSize)
	}
	stored := binary.LittleEndian.Uint32(raw[16:20])
	check := append([]byte(nil), raw[:hdrSize]...)
	check[16], check[17], check[18], check[19] = 0, 0, 0, 0
	// The fields are decoded even when the CRC fails: alternatLBA is what says
	// where the backup header lives, and that is the only way to recover from
	// a damaged primary header.
	var diskGUID [16]byte
	copy(diskGUID[:], raw[56:72])
	hdr := &gptHeader{
		CurrentLBA:   binary.LittleEndian.Uint64(raw[24:32]),
		BackupLBA:    binary.LittleEndian.Uint64(raw[32:40]),
		FirstUsable:  binary.LittleEndian.Uint64(raw[40:48]),
		LastUsable:   binary.LittleEndian.Uint64(raw[48:56]),
		DiskGUID:     formatGUID(diskGUID),
		EntriesLBA:   binary.LittleEndian.Uint64(raw[72:80]),
		EntriesCount: binary.LittleEndian.Uint32(raw[80:84]),
		EntriesSize:  binary.LittleEndian.Uint32(raw[84:88]),
		EntriesCRC:   binary.LittleEndian.Uint32(raw[88:92]),
		LBA:          lba,
	}
	if got := crc32.ChecksumIEEE(check); got != stored {
		return hdr, fmt.Errorf("stateful: GPT header CRC mismatch (stored 0x%08X, computed 0x%08X)", stored, got)
	}
	return hdr, nil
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

// formatGUID renders an EFI mixed-endian GUID.
func formatGUID(b [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%x",
		binary.LittleEndian.Uint32(b[0:4]),
		binary.LittleEndian.Uint16(b[4:6]),
		binary.LittleEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16])
}
