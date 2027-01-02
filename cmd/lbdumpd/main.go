// Command lbdumpd is the P9 debug image's log collector.
//
// It runs on the board (arm64 Linux) and, on every cycle, packs
// /mnt/stateful_partition/thoriumos-debug-logs into the P9 container and
// writes it, raw, into the one part of the eMMC the Loader can read back: an
// unallocated run inside the first 32 MiB.
//
// Safety rules, in order:
//
//   - the target run comes from the device's *own* GPT dump (never from the
//     image's table, which the flashing path does not rewrite);
//   - LBA 0..33 (MBR, GPT header, entry array) is never a candidate;
//   - the BootROM IDB block at LBA 64..639 (outside the GPT, read by the
//     BootROM at power-up) is never a candidate either: P9/P15 wrote from LBA
//     34 and clobbered the IDB, which broke the next flash (SIL-1749);
//   - the region is capped, and a payload larger than the region is reduced by
//     dropping the least useful log files, not by overflowing;
//   - no GPT, no free run, or no logs means "write nothing and say so quietly",
//     because a debug image must never make a boot worse.
//
// The same binary can dump the GPT (`-mode gpt`) so a future P9 revision can
// finalise the region from real hardware evidence.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
	"github.com/SilenWang/fydetab-flash-web/internal/lbdump"
)

const (
	defaultStateDir = "/mnt/stateful_partition/thoriumos-debug-logs"
	defaultConfig   = "/etc/thoriumos-lbdump.conf"
	defaultBuildTag = "p16-debug"
)

type status struct {
	OK          bool            `json:"ok"`
	Kind        string          `json:"kind"`
	Message     string          `json:"message,omitempty"`
	Device      string          `json:"device,omitempty"`
	Region      *lbdump.Region  `json:"region,omitempty"`
	RegionErr   string          `json:"regionError,omitempty"`
	Payload     *lbdump.Payload `json:"payload,omitempty"`
	Header      *lbdump.Header  `json:"header,omitempty"`
	GPT         *gptdump.Dump   `json:"gpt,omitempty"`
	Written     bool            `json:"written"`
	Verified    bool            `json:"verified"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	DryRun      bool            `json:"dryRun,omitempty"`
	At          string          `json:"at"`
}

func main() {
	var (
		device    = flag.String("device", "", "eMMC block device (default: auto-detect, then the config)")
		stateDir  = flag.String("state-dir", "", "log tree to pack (default: "+defaultStateDir+")")
		config    = flag.String("config", defaultConfig, "KEY=VALUE config file")
		mode      = flag.String("mode", "write", "write | gpt")
		lba       = flag.Uint64("lba", 0, "explicit region LBA; 0 = the largest GPT-free run in the window")
		sectors   = flag.Uint64("sectors", 0, "explicit region size in sectors (0 = whole free run, capped)")
		maxBytes  = flag.Uint64("max-bytes", 0, "cap on the container size (0 = the region size)")
		window    = flag.Uint64("window", 0, "read window in sectors (0 = config or 32 MiB)")
		dryRun    = flag.Bool("dry-run", false, "print the plan and write nothing")
		statusOut = flag.String("status", "", "write a JSON status here (empty = <state-dir>/lbdump-status.json)")
		tag       = flag.String("tag", defaultBuildTag, "build tag stored in the container header")
		quiet     = flag.Bool("quiet", false, "only log failures")
	)
	flag.Parse()

	cfg := loadConfig(*config)
	devPath := firstNonEmpty(*device, cfg["DEVICE"], os.Getenv("THORIUMOS_LBDUMP_DEVICE"))
	if devPath == "" {
		devPath = autoDetectDevice()
	}
	if *stateDir == "" {
		*stateDir = firstNonEmpty(cfg["STATE_DIR"], os.Getenv("THORIUMOS_DEBUG_STATE_DIR"), defaultStateDir)
	}
	if *window == 0 {
		*window = parseUint(cfg["LBDUMP_WINDOW_SECTORS"])
	}
	if *window == 0 {
		*window = gptdump.WindowSectors
	}
	if *lba == 0 {
		*lba = parseUint(cfg["LBDUMP_LBA"])
	}
	if *sectors == 0 {
		*sectors = parseUint(cfg["LBDUMP_SECTORS"])
	}
	if *maxBytes == 0 {
		*maxBytes = parseUint(cfg["LBDUMP_MAX_BYTES"])
	}
	if *statusOut == "" {
		*statusOut = filepath.Join(*stateDir, "lbdump-status.json")
	}

	st := &status{At: time.Now().UTC().Format(time.RFC3339), Device: devPath, DryRun: *dryRun}
	logf := func(format string, args ...any) {
		if *quiet {
			return
		}
		fmt.Fprintf(os.Stderr, "%s thoriumos-lbdump: %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
	}

	if devPath == "" {
		st.Kind, st.Message = "no-device", "找不到 eMMC 块设备（可用 -device 或配置 DEVICE= 指定）"
		writeStatus(*statusOut, st)
		logf("%s", st.Message)
		return
	}
	flags := os.O_RDONLY
	if *mode == "write" && !*dryRun {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(devPath, flags, 0)
	if err != nil {
		st.Kind, st.Message = "open-failed", err.Error()
		writeStatus(*statusOut, st)
		logf("open %s: %v", devPath, err)
		return
	}
	defer f.Close()
	// One file object serves both the GPT read and the raw write: WriteAt and
	// ReadAt share the same fd, so no second open can race the partition scan.
	reader := &fileReader{f: f}

	dump, gerr := gptdump.DumpGPT(reader, *window)
	st.GPT = dump
	if gerr != nil {
		st.RegionErr = gerr.Error()
		logf("GPT dump failed: %v", gerr)
	}
	if *mode == "gpt" {
		if dump != nil {
			b, _ := json.MarshalIndent(dump, "", "  ")
			fmt.Println(string(b))
		}
		if gerr != nil {
			os.Exit(1)
		}
		return
	}

	var region *lbdump.Region
	switch {
	case *lba > 0:
		region = &lbdump.Region{LBA: *lba, Sectors: *sectors, Source: "config"}
		if region.Sectors == 0 {
			region.Sectors = lbdump.P7bImageFreeSectors
		}
		region.Bytes = region.Sectors * lbdump.SectorSize
		region.Note = "显式配置的转储区间（来自真机 GPT dump 或人工指定）"
		// An explicit LBA is still never allowed to cover the BootROM IDB
		// block: a stale /etc/thoriumos-lbdump.conf from P9 (LBA 34..16383)
		// must not be able to clobber LBA 64 again (SIL-1749).
		if lbdump.OverlapsBootloader(region.LBA, region.Sectors) {
			resFirst, resLast := lbdump.BootloaderReservedRange()
			st.Kind = "unsafe-region"
			st.Message = fmt.Sprintf("显式配置的区间 LBA %d..%d 与 BootROM IDB 保留区 LBA %d..%d 重叠，拒绝写入",
				region.LBA, region.LBA+region.Sectors-1, resFirst, resLast)
			st.RegionErr = st.Message
			writeStatus(*statusOut, st)
			logf("%s", st.Message)
			return
		}
	case gerr != nil:
		st.Kind = "no-gpt"
		st.Message = "没有可用的设备 GPT，拒绝自动选择写入区间（安全优先）；可用 -lba 指定"
		writeStatus(*statusOut, st)
		logf("%s", st.Message)
		return
	default:
		var rerr error
		region, rerr = lbdump.SelectRegion(dump, lbdump.RegionOptions{MaxBytes: *maxBytes})
		if rerr != nil {
			st.Kind = "no-free-region"
			st.Message = rerr.Error()
			st.RegionErr = rerr.Error()
			writeStatus(*statusOut, st)
			logf("%s", st.Message)
			return
		}
	}
	if *maxBytes > 0 && region.Bytes > *maxBytes {
		region.Bytes = *maxBytes / lbdump.SectorSize * lbdump.SectorSize
		region.Sectors = region.Bytes / lbdump.SectorSize
	}
	st.Region = region
	if region.Bytes <= lbdump.PayloadOffset {
		st.Kind, st.Message = "no-free-region", fmt.Sprintf("区间只有 %d 字节，放不下转储头", region.Bytes)
		writeStatus(*statusOut, st)
		logf("%s", st.Message)
		return
	}

	// Skip the pack + raw write when nothing changed since the last cycle:
	// fewer flash writes is both kinder to the eMMC and less I/O while the
	// user is trying to reproduce a crash.
	if !*dryRun {
		if prev := loadStatus(*statusOut); prev != nil && prev.Written && prev.Fingerprint != "" {
			if fp, ferr := lbdump.Fingerprint(*stateDir, 0); ferr == nil && fp == prev.Fingerprint {
				st.OK, st.Kind, st.Fingerprint, st.Region = true, "unchanged", fp, region
				writeStatus(*statusOut, st)
				logf("logs unchanged since the last dump (LBA %d); nothing written", region.LBA)
				return
			}
		}
	}

	payload, perr := lbdump.BuildPayload(lbdump.PayloadOptions{
		StateDir: *stateDir,
		MaxBytes: region.Bytes - lbdump.PayloadOffset,
		BuildTag: *tag,
	})
	if perr != nil {
		kind := lbdump.KindOf(perr)
		st.Kind = kind
		st.Message = perr.Error()
		writeStatus(*statusOut, st)
		if kind != "no-dump" || !*quiet {
			logf("payload: %v", perr)
		}
		return
	}
	st.Payload = payload
	logf("payload ready: %d bytes, %d files, dropped %d, region LBA %d (%d bytes)",
		payload.BytesLen, len(payload.Files), len(payload.Dropped), region.LBA, region.Bytes)

	if *dryRun {
		st.OK = true
		st.Kind = "ok"
		writeStatus(*statusOut, st)
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return
	}

	hdr, werr := lbdump.Write(f, region.LBA, region.Bytes, payload.Bytes, *tag, time.Now().Unix())
	if werr != nil {
		st.Kind = lbdump.KindOf(werr)
		st.Message = werr.Error()
		writeStatus(*statusOut, st)
		logf("write failed: %v", werr)
		return
	}
	// Flush before the read-back: a stale page cache would make the check
	// meaningless on a real block device.
	if s, ok := any(f).(interface{ Sync() error }); ok {
		_ = s.Sync()
	}
	st.Header = hdr
	st.Written = true
	if back, rerr := lbdump.ReadAt(reader, region.LBA); rerr == nil {
		st.Verified = back.Header.PayloadLen == payload.BytesLen &&
			back.Header.PayloadSHA256() == payload.Sha256
		if !st.Verified {
			logf("WARNING: read-back at LBA %d does not match what was written", region.LBA)
		}
	} else {
		logf("read-back at LBA %d failed: %v", region.LBA, rerr)
	}
	if fp, ferr := lbdump.Fingerprint(*stateDir, 0); ferr == nil {
		st.Fingerprint = fp
	}
	st.OK = true
	st.Kind = "ok"
	writeStatus(*statusOut, st)
	logf("dump written at LBA %d, %d payload bytes, sha256 %s, verified=%v",
		region.LBA, payload.BytesLen, payload.Sha256, st.Verified)
}

// fileReader adapts an *os.File to gptdump.Reader/lbdump.Reader.
type fileReader struct {
	f *os.File
}

func (r *fileReader) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	buf := make([]byte, sectors*lbdump.SectorSize)
	if _, err := r.f.ReadAt(buf, int64(lba)*lbdump.SectorSize); err != nil {
		return nil, err
	}
	return buf, nil
}

// loadConfig parses KEY=VALUE lines, ignoring blanks and # comments.
func loadConfig(path string) map[string]string {
	cfg := map[string]string{}
	if path == "" {
		return cfg
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			cfg[strings.TrimSpace(k)] = strings.TrimSpace(strings.Trim(v, `"'`))
		}
	}
	return cfg
}

func parseUint(s string) uint64 {
	if s == "" {
		return 0
	}
	n, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0
	}
	return n
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// autoDetectDevice returns the largest non-removable mmcblk device. The board's
// eMMC is mmcblk0 today, but hard-coding that would silently write into an SD
// card on a board that enumerates them in another order.
func autoDetectDevice() string {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return ""
	}
	type cand struct {
		name   string
		sector uint64
	}
	var cands []cand
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "mmcblk") || strings.Contains(name, "boot") || strings.Contains(name, "rpmb") {
			continue
		}
		base := filepath.Join("/sys/block", name)
		if removable, _ := readTrim(filepath.Join(base, "removable")); removable == "1" {
			continue
		}
		size := parseUint(strings.TrimSpace(readFileOr(filepath.Join(base, "size"))))
		if size == 0 {
			continue
		}
		cands = append(cands, cand{name: "/dev/" + name, sector: size})
	}
	if len(cands) == 0 {
		return ""
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].sector > cands[j].sector })
	return cands[0].name
}

func readTrim(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func readFileOr(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// loadStatus reads the previous cycle's status, if any.
func loadStatus(path string) *status {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st status
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	return &st
}

func writeStatus(path string, st *status) {
	if path == "" {
		return
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o644)
}

// Keep gptdump import used even if a future edit drops the field.
var _ = gptdump.KindOf
