package lbdump

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// PayloadOptions tunes building the gzip+tar payload from the stateful log
// directory.
type PayloadOptions struct {
	// StateDir is /mnt/stateful_partition/thoriumos-debug-logs on the device.
	StateDir string
	// MaxBytes is the room the region leaves for the payload (capacity minus
	// one header sector). Zero means no limit beyond DefaultMaxBytes.
	MaxBytes uint64
	// MaxFileBytes skips individual files larger than this; 0 means 32 MiB.
	MaxFileBytes int64
	// Now is a test hook for the manifest timestamp; nil means time.Now.
	Now func() time.Time
	// BuildTag identifies the image (e.g. "p9-debug").
	BuildTag string
}

// PayloadFile is one file that made it into the dump.
type PayloadFile struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// Payload is the built archive.
type Payload struct {
	Bytes      []byte        `json:"-"`
	Sha256     string        `json:"sha256"`
	BytesLen   uint64        `json:"bytes"`
	Files      []PayloadFile `json:"files"`
	Dropped    []PayloadFile `json:"dropped,omitempty"`
	TotalBytes int64         `json:"totalBytes"`
	Truncated  bool          `json:"truncated"`
}

type fileEntry struct {
	rel   string
	path  string
	size  int64
	rank  int
	mtime time.Time
}

// excluded names are the collector's own bookkeeping: they must not end up in
// the dump, or every write would change the payload it describes.
var excludedNames = map[string]bool{
	"lbdump.log":           true,
	"lbdump-status.json":   true,
	"thoriumos-lbdump.log": true,
}

// fileRank orders files by diagnostic value, so a truncated dump keeps the
// crash evidence rather than an arbitrary subset.
func fileRank(rel string) int {
	switch rel {
	case "logs/chrome/chrome":
		return 0
	case "logs/ui/ui.LATEST":
		return 1
	case "logs/system/messages":
		return 2
	case "logs/system/system.txt":
		return 3
	case "logs/system/dmesg.log":
		return 4
	case "logs/system/status.txt":
		return 5
	case "logs/system/lsmod.txt":
		return 6
	case "logs/system/adb-bootstrap.log", "logs/system/lbdump.log":
		return 7
	}
	switch {
	case strings.HasPrefix(rel, "crash/"):
		return 8
	case strings.HasPrefix(rel, "logs/upstart/"):
		return 9
	case strings.HasPrefix(rel, "logs/chrome/"):
		return 10
	case strings.HasPrefix(rel, "logs/ui/"):
		return 11
	case strings.HasPrefix(rel, "logs/system/"):
		return 12
	default:
		return 20
	}
}

// Fingerprint returns a cheap hash of the log tree's names, sizes and mtimes.
// The device collector compares it with the previous run and skips the pack +
// raw write when nothing changed, so a quiet system does not rewrite the same
// sectors every minute.
func Fingerprint(stateDir string, maxFileBytes int64) (string, error) {
	files, _, err := CollectPayloadFiles(stateDir, maxFileBytes)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s|%d|%d\n", f.rel, f.size, f.mtime.UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CollectPayloadFiles lists the files the collector may pack.
func CollectPayloadFiles(stateDir string, maxFileBytes int64) ([]fileEntry, int64, error) {
	if maxFileBytes <= 0 {
		maxFileBytes = 32 << 20
	}
	var files []fileEntry
	var total int64
	root := filepath.Clean(stateDir)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that vanished mid-walk is not fatal for a debug
			// dump; skip it rather than losing the whole payload.
			if d != nil && d.IsDir() && path != root {
				return fs.SkipDir
			}
			return nil
		}
		if path == root {
			return nil
		}
		name := d.Name()
		if excludedNames[name] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Only regular files: symlinks are followed by the log hook's cp, and
		// a socket/fifo would block the read.
		if !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if info.Size() > maxFileBytes || info.Size() == 0 {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		files = append(files, fileEntry{rel: rel, path: path, size: info.Size(), rank: fileRank(rel), mtime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].rank != files[j].rank {
			return files[i].rank < files[j].rank
		}
		if files[i].size != files[j].size {
			return files[i].size < files[j].size
		}
		return files[i].rel < files[j].rel
	})
	return files, total, nil
}

// BuildPayload packs the log tree into a gzip+tar archive. When the archive
// does not fit in maxBytes it drops the lowest-priority files (largest first
// within a rank) and rebuilds, recording every drop in LBDUMP-INFO.txt.
//
// The selection is greedy on purpose: high-value small files (the Chrome log,
// ui.LATEST, messages) are considered in rank order and a file that cannot fit
// is skipped instead of blocking every later one, which is what a plain prefix
// cut would do when the Chrome log alone is larger than the region.
func BuildPayload(opts PayloadOptions) (*Payload, error) {
	if opts.StateDir == "" {
		return nil, fail(KindInternal, "没有 stateful 日志目录", nil)
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	files, total, err := CollectPayloadFiles(opts.StateDir, opts.MaxFileBytes)
	if err != nil {
		return nil, fail(KindInternal, "扫描日志目录失败", err)
	}
	if len(files) == 0 {
		return nil, fail(KindNoDump, "日志目录里没有可打包的文件", fmt.Errorf("%s", opts.StateDir))
	}
	maxBytes := opts.MaxBytes
	if maxBytes == 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	// Reserve room for the manifest and the tar/gzip framing; the exact size is
	// checked after the build and trimmed in the loop below. The reserve shrinks
	// with the region so a 1.5 KiB gap still fits small high-value logs.
	framing := int64(4096)
	if framing > int64(maxBytes)/4 {
		framing = int64(maxBytes) / 4
	}
	budget := int64(maxBytes) - framing
	if budget < 0 {
		budget = 0
	}
	var included, dropped []fileEntry
	var used int64
	for _, f := range files {
		if used+f.size+SectorSize > budget {
			dropped = append(dropped, f)
			continue
		}
		included = append(included, f)
		used += f.size
	}
	for {
		out, berr := buildArchive(included, dropped, total, now(), opts.BuildTag)
		if berr != nil {
			return nil, fail(KindInternal, "打包日志失败", berr)
		}
		if uint64(len(out)) <= maxBytes {
			return payloadResult(out, included, dropped, total), nil
		}
		if len(included) == 0 {
			return nil, fail(KindNoRegion,
				fmt.Sprintf("转储区间只有 %d 字节，连清单都放不下", maxBytes),
				fmt.Errorf("manifest is %d bytes", len(out)))
		}
		idx := dropCandidate(included)
		dropped = append(dropped, included[idx])
		included = append(included[:idx], included[idx+1:]...)
	}
}

// dropCandidate picks the file to sacrifice: the lowest-priority rank first,
// and the largest file within that rank.
func dropCandidate(files []fileEntry) int {
	idx := 0
	for i := 1; i < len(files); i++ {
		if files[i].rank > files[idx].rank ||
			(files[i].rank == files[idx].rank && files[i].size > files[idx].size) {
			idx = i
		}
	}
	return idx
}

func payloadResult(out []byte, included, dropped []fileEntry, total int64) *Payload {
	sum := sha256.Sum256(out)
	p := &Payload{
		Bytes: out, Sha256: hex.EncodeToString(sum[:]), BytesLen: uint64(len(out)),
		TotalBytes: total, Truncated: len(dropped) > 0,
	}
	for _, f := range included {
		p.Files = append(p.Files, PayloadFile{Path: f.rel, Bytes: f.size})
	}
	for _, f := range dropped {
		p.Dropped = append(p.Dropped, PayloadFile{Path: f.rel, Bytes: f.size})
	}
	return p
}

func buildArchive(included, dropped []fileEntry, total int64, now time.Time, tag string) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	// A fixed gzip header keeps two runs over identical inputs byte-identical,
	// which is what makes the tests meaningful.
	gz.Header.ModTime = time.Unix(0, 0)
	gz.Header.OS = 255
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "LBDUMP-INFO.txt", Mode: 0o644, Size: int64(len(manifest(included, dropped, total, now, tag))),
		ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg,
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write([]byte(manifest(included, dropped, total, now, tag))); err != nil {
		return nil, err
	}
	for _, f := range included {
		data, rerr := os.ReadFile(f.path)
		if rerr != nil {
			// Skip a file that disappeared between the scan and the read.
			continue
		}
		if int64(len(data)) != f.size {
			continue
		}
		hdr := &tar.Header{
			Name: "thoriumos-debug-logs/" + f.rel, Mode: 0o644, Size: int64(len(data)),
			ModTime: f.mtime.Truncate(time.Second), Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func manifest(included, dropped []fileEntry, total int64, now time.Time, tag string) string {
	var sb strings.Builder
	sb.WriteString("ThoriumOS P9 low-LBA debug dump\n")
	fmt.Fprintf(&sb, "build tag: %s\n", tag)
	fmt.Fprintf(&sb, "generated: %s\n", now.UTC().Format(time.RFC3339))
	fmt.Fprintf(&sb, "stateful log tree: %d files, %d bytes\n", len(included)+len(dropped), total)
	fmt.Fprintf(&sb, "included: %d files, %d bytes\n", len(included), sumSizes(included))
	fmt.Fprintf(&sb, "dropped: %d files, %d bytes (the 32 MiB read window gave the dump no more room)\n",
		len(dropped), sumSizes(dropped))
	sb.WriteString("payload: gzip-compressed tar; paths keep thoriumos-debug-logs/ as their prefix\n")
	if len(dropped) > 0 {
		sb.WriteString("dropped files (still on the device under /mnt/stateful_partition/thoriumos-debug-logs):\n")
		for _, f := range dropped {
			fmt.Fprintf(&sb, "  - %s (%d bytes)\n", f.rel, f.size)
		}
	}
	sb.WriteString("collector: /usr/sbin/thoriumos-lbdump (debug image only)\n")
	return sb.String()
}

func sumSizes(files []fileEntry) int64 {
	var n int64
	for _, f := range files {
		n += f.size
	}
	return n
}
