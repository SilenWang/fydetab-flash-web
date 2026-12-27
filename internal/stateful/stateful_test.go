package stateful

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
	"github.com/SilenWang/fydetab-flash-web/internal/ext4image"
	"github.com/SilenWang/fydetab-flash-web/internal/gpt"
)

// --- fake device ------------------------------------------------------------

// memReader is a whole disk in memory. It also lets a test inject transient
// failures, which is how the retry path is exercised without a device.
type memReader struct {
	data []byte

	mu        sync.Mutex
	reads     int
	failFirst int
	failErr   error
	cancelAt  int // 0 = never; >0 = start failing with ErrCancelled after n reads
}

func (r *memReader) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	r.mu.Lock()
	r.reads++
	n := r.reads
	r.mu.Unlock()
	if r.failFirst > 0 {
		r.mu.Lock()
		r.failFirst--
		r.mu.Unlock()
		if r.failErr != nil {
			return nil, r.failErr
		}
		return nil, errors.New("injected transient read failure")
	}
	if r.cancelAt > 0 && n >= r.cancelAt {
		return nil, ext4.ErrCancelled
	}
	off := int64(lba) * 512
	end := off + int64(sectors)*512
	if off < 0 || end > int64(len(r.data)) {
		return nil, fmt.Errorf("memReader: read [%d,%d) outside %d bytes", off, end, len(r.data))
	}
	out := make([]byte, end-off)
	copy(out, r.data[off:end])
	return out, nil
}

func (r *memReader) ReadCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

// --- fixtures ---------------------------------------------------------------

type fixture struct {
	image string // ext4 image file
	src   string // source tree that was copied into it
}

func newFixture(t *testing.T, sizeBytes int64, opts ...func(*ext4image.Spec)) *fixture {
	t.Helper()
	src := t.TempDir()
	if err := ext4image.WriteLogTree(src); err != nil {
		t.Fatalf("write source tree: %v", err)
	}
	image, err := ext4image.Build(src, sizeBytes, opts...)
	if errors.Is(err, ext4image.ErrNoMkfs) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("build ext4 fixture: %v", err)
	}
	t.Cleanup(func() { os.Remove(image) })
	return &fixture{image: image, src: src}
}

func (f *fixture) open(t *testing.T, opts ext4.Options) (*ext4.FS, *FileReader) {
	t.Helper()
	dev, err := NewFileReader(f.image, 0)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	fs, err := ext4.Open(dev, 0, opts)
	if err != nil {
		dev.Close()
		t.Fatalf("ext4.Open: %v", err)
	}
	t.Cleanup(func() { dev.Close() })
	return fs, dev
}

// gptDisk embeds an ext4 image into a GPT disk and returns the disk plus the
// synthetic STATE entry geometry.
type gptDisk struct {
	reader     *memReader
	firstLBA   uint64
	lastLBA    uint64
	diskSector uint64
}

type diskOpts struct {
	entryName string // defaults to STATE
	linuxType bool   // give the entry the Linux filesystem data GUID
	extra     []gpt.Entry
}

func buildGPTDisk(t *testing.T, ext4Image string, opts diskOpts) *gptDisk {
	t.Helper()
	raw, err := os.ReadFile(ext4Image)
	if err != nil {
		t.Fatalf("read ext4 image: %v", err)
	}
	if opts.entryName == "" {
		opts.entryName = "STATE"
	}
	const firstLBA = 2048
	sectors := uint64((len(raw) + 511) / 512)
	lastLBA := firstLBA + sectors - 1
	diskSectors := lastLBA + 34
	layout := &gpt.Layout{
		DiskSectors:      diskSectors,
		DiskKnown:        true,
		FirstUsableLBA:   34,
		LastUsableLBA:    diskSectors - 34,
		BackupEntriesLBA: diskSectors - 33,
		BackupHeaderLBA:  diskSectors - 1,
		Entries: []gpt.Entry{
			{Index: 0, Name: "KERN-A", FirstLBA: 64, LastLBA: 127, Sectors: 64, Known: true},
			{Index: 1, Name: opts.entryName, FirstLBA: firstLBA, LastLBA: lastLBA, Sectors: sectors, Known: true},
		},
	}
	layout.Entries = append(layout.Entries, opts.extra...)
	img, err := gpt.Encode(layout, gpt.EncodeOptions{Seed: "p8-test"})
	if err != nil {
		t.Fatalf("gpt.Encode: %v", err)
	}
	disk := make([]byte, int(diskSectors)*512)
	copy(disk, img.Primary)
	copy(disk[img.BackupLBA*512:], img.Backup)
	copy(disk[firstLBA*512:], raw)
	if opts.linuxType {
		setEntryTypeGUID(disk, layout, 1, linuxFSDataType)
	}
	return &gptDisk{
		reader:     &memReader{data: disk},
		firstLBA:   firstLBA,
		lastLBA:    lastLBA,
		diskSector: diskSectors,
	}
}

// setEntryTypeGUID overwrites one entry's type GUID and re-seals both CRC32s.
// gpt.Encode derives type GUIDs from the partition name, which is fine for the
// write path but useless for the "Linux data, no STATE label" fallback test.
func setEntryTypeGUID(disk []byte, layout *gpt.Layout, index int, guid string) {
	g := parseGUID(guid)
	entries := disk[2*512 : 2*512+gpt.EntryCount*gpt.EntrySize]
	copy(entries[index*gpt.EntrySize:], g[:])
	entriesCRC := crc32.ChecksumIEEE(entries)
	for _, at := range []uint64{1, layout.DiskSectors - 1} {
		hdr := disk[at*512:]
		binary.LittleEndian.PutUint32(hdr[88:92], entriesCRC)
		binary.LittleEndian.PutUint32(hdr[16:20], 0)
		binary.LittleEndian.PutUint32(hdr[16:20], crc32.ChecksumIEEE(hdr[:gpt.HeaderSize]))
	}
	// The backup entry array carries the same entries.
	backupEntries := disk[(layout.DiskSectors-33)*512:]
	copy(backupEntries[index*gpt.EntrySize:], g[:])
}

func parseGUID(s string) [16]byte {
	var out [16]byte
	raw, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(raw) != 16 {
		panic("bad guid " + s)
	}
	// EFI mixed endian: first three fields are little-endian.
	out[0], out[1], out[2], out[3] = raw[3], raw[2], raw[1], raw[0]
	out[4], out[5] = raw[5], raw[4]
	out[6], out[7] = raw[7], raw[6]
	copy(out[8:], raw[8:])
	return out
}

// --- export round trip ------------------------------------------------------

func TestExportFixtureRoundTrip(t *testing.T) {
	f := newFixture(t, 16<<20)
	fs, _ := f.open(t, ext4.Options{})
	super := fs.Superblock()
	if super.VolumeName != "STATE" {
		t.Errorf("volume name %q, want STATE", super.VolumeName)
	}
	if super.BlockSize != 4096 || super.InodeSize != 256 {
		t.Errorf("block/inode size %d/%d, want 4096/256", super.BlockSize, super.InodeSize)
	}
	for _, want := range []string{"extent", "64bit", "metadata_csum", "filetype"} {
		if !strings.Contains(strings.Join(super.Features.Names, ","), want) {
			t.Errorf("features %v do not include %s", super.Features.Names, want)
		}
	}
	if super.CsumOK == nil || !*super.CsumOK {
		t.Errorf("superblock checksum did not verify: %+v", super.CsumOK)
	}

	plan, err := BuildPlan(fs, ExportOptions{})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan.Files != 10 || plan.Symlinks != 3 || plan.Skipped != 0 {
		t.Errorf("plan files=%d symlinks=%d skipped=%d, want 10/3/0", plan.Files, plan.Symlinks, plan.Skipped)
	}
	if plan.Dirs != 15 {
		t.Errorf("plan dirs=%d, want 15", plan.Dirs)
	}

	// Pin the clock: EXPORT-INFO.txt carries a generation timestamp, so byte
	// identity is a property of the inputs (tree + time), not of when the
	// test happens to run. The individual file hashes below are what actually
	// proves the data is reproducible.
	fixedNow := func() time.Time { return time.Unix(1782000000, 0).UTC() }
	exportOpts := ExportOptions{Now: fixedNow}
	var buf bytes.Buffer
	report, err := WriteZip(fs, plan, &buf, exportOpts, nil)
	if err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	if !report.Ok || report.ZipBytes != int64(buf.Len()) {
		t.Errorf("report ok=%v zipBytes=%d, buffer=%d", report.Ok, report.ZipBytes, buf.Len())
	}
	if report.ZipSha256 == "" {
		t.Error("report has no zip sha256")
	}

	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	entries := map[string]*zip.File{}
	for _, zf := range zr.File {
		entries[zf.Name] = zf
	}
	if len(entries) != len(plan.Entries)+1 {
		t.Errorf("zip has %d entries, want %d (plan + EXPORT-INFO.txt)", len(entries), len(plan.Entries)+1)
	}
	if _, ok := entries["thoriumos-debug-logs/EXPORT-INFO.txt"]; !ok {
		t.Error("zip is missing EXPORT-INFO.txt")
	}

	// Every planned entry is present with the expected type and content.
	for _, pe := range plan.Entries {
		zf, ok := entries[pe.Path]
		if !ok {
			t.Errorf("zip is missing %q", pe.Path)
			continue
		}
		if pe.Kind == KindDir {
			if !zf.FileInfo().IsDir() {
				t.Errorf("%q is not a directory entry", pe.Path)
			}
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			t.Fatalf("open %q: %v", pe.Path, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %q: %v", pe.Path, err)
		}
		switch pe.Kind {
		case KindSymlink:
			if zf.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%q does not carry the symlink mode (mode %v)", pe.Path, zf.Mode())
			}
			if string(got) != pe.LinkTarget {
				t.Errorf("%q content %q, want target %q", pe.Path, got, pe.LinkTarget)
			}
		case KindFile:
			want, err := os.ReadFile(filepath.Join(f.src, pe.Source))
			if err != nil {
				t.Fatalf("read source %q: %v", pe.Source, err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%q content differs from the source file (%d vs %d bytes)", pe.Path, len(got), len(want))
			}
			sum := sha256.Sum256(got)
			er := findEntry(report.Entries, pe.Path)
			if er == nil || er.Sha256 != hex.EncodeToString(sum[:]) {
				t.Errorf("%q per-entry sha256 mismatch", pe.Path)
			}
		}
	}

	// Empty directories survive as directory entries.
	if zf, ok := entries["thoriumos-debug-logs/empty-dir/"]; !ok || !zf.FileInfo().IsDir() {
		t.Error("the empty directory did not become a zip directory entry")
	}

	// A second export of the same tree must produce identical bytes: same
	// order, same timestamps, same compression.
	var again bytes.Buffer
	report2, err := WriteZip(fs, plan, &again, exportOpts, nil)
	if err != nil {
		t.Fatalf("second WriteZip: %v", err)
	}
	if report2.ZipSha256 != report.ZipSha256 {
		t.Errorf("zip is not reproducible: %s != %s", report2.ZipSha256, report.ZipSha256)
	}

	// The block cache did its job: the second export re-read nothing from the
	// device (the fixture is far smaller than the cache).
	if report2.ReadStats.BytesRead != report.ReadStats.BytesRead {
		t.Errorf("second export read %d extra device bytes, want 0",
			report2.ReadStats.BytesRead-report.ReadStats.BytesRead)
	}
	if report.ReadStats.CacheHits == 0 {
		t.Error("no cache hits recorded; the block cache is not being used")
	}
}

func findEntry(entries []EntryReport, path string) *EntryReport {
	for i := range entries {
		if entries[i].Path == path {
			return &entries[i]
		}
	}
	return nil
}

// --- legacy indirect mapped filesystem -------------------------------------

func TestExportLegacyIndirectBlocks(t *testing.T) {
	f := newFixture(t, 24<<20,
		ext4image.WithBlockSize(1024),
		ext4image.WithFeatures("^extent,^64bit,^metadata_csum,^flex_bg"))
	fs, _ := f.open(t, ext4.Options{})
	if strings.Contains(strings.Join(fs.Superblock().Features.Names, ","), "extent") {
		t.Fatalf("fixture still has extents: %v", fs.Superblock().Features.Names)
	}
	// The 1 MiB big.bin in a 1 KiB-block filesystem needs double-indirect
	// blocks, which is exactly the path the page would use on an old image.
	plan, err := BuildPlan(fs, ExportOptions{})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	var buf bytes.Buffer
	if _, err := WriteZip(fs, plan, &buf, ExportOptions{}, nil); err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	for _, zf := range zr.File {
		if zf.Name != "thoriumos-debug-logs/big.bin" {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			t.Fatalf("open big.bin: %v", err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read big.bin: %v", err)
		}
		want, err := os.ReadFile(filepath.Join(f.src, "thoriumos-debug-logs/big.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("big.bin differs: %d vs %d bytes", len(got), len(want))
		}
		return
	}
	t.Fatal("big.bin is missing from the zip")
}

// --- failure paths ----------------------------------------------------------

func TestExportMissingLogsDirectory(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "var_overlay", "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "var_overlay", "log", "messages"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	image, err := ext4image.Build(src, 8<<20)
	if errors.Is(err, ext4image.ErrNoMkfs) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatalf("build fixture: %v", err)
	}
	defer os.Remove(image)
	dev, err := NewFileReader(image, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	fs, err := ext4.Open(dev, 0, ext4.Options{})
	if err != nil {
		t.Fatalf("ext4.Open: %v", err)
	}
	if _, err := BuildPlan(fs, ExportOptions{}); err == nil {
		t.Fatal("BuildPlan succeeded without /thoriumos-debug-logs")
	} else if KindOf(err) != KindNoLogs {
		t.Fatalf("kind %q, want %q (error: %v)", KindOf(err), KindNoLogs, err)
	}
}

func TestExportCancelled(t *testing.T) {
	f := newFixture(t, 16<<20)
	cancelled := false
	fs, _ := f.open(t, ext4.Options{Cancelled: func() bool { return cancelled }})
	plan, err := BuildPlan(fs, ExportOptions{})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	cancelled = true
	var buf bytes.Buffer
	if _, err := WriteZip(fs, plan, &buf, ExportOptions{}, nil); err == nil {
		t.Fatal("WriteZip succeeded while cancelled")
	} else if KindOf(AsError(err)) != KindCancelled {
		t.Fatalf("kind %q, want %q (error: %v)", KindOf(AsError(err)), KindCancelled, err)
	}
}

func TestDeviceReadRetriesAndEraseFill(t *testing.T) {
	f := newFixture(t, 16<<20)
	flaky := &memReader{data: mustRead(t, f.image), failFirst: 2}
	fs, err := ext4.Open(flaky, 0, ext4.Options{ReadRetries: 2})
	if err != nil {
		t.Fatalf("ext4.Open with two transient failures: %v", err)
	}
	if stats := fs.Stats(); stats.Retries < 2 {
		t.Errorf("retries=%d, want >= 2", stats.Retries)
	}
	if _, err := BuildPlan(fs, ExportOptions{}); err != nil {
		t.Fatalf("BuildPlan after retries: %v", err)
	}

	// A loader that answers READ_LBA outside its window returns the erase
	// fill; the reader must say so instead of "not ext4".
	fill := &memReader{data: bytes.Repeat([]byte{0xCC}, 1<<20)}
	_, err = ext4.Open(fill, 0, ext4.Options{})
	if err == nil {
		t.Fatal("ext4.Open accepted an all-0xCC read")
	}
	if !strings.Contains(err.Error(), "erase fill") {
		t.Errorf("error %v does not name the erase fill", err)
	}
	if kind := KindOf(AsError(err)); kind != KindRead {
		t.Errorf("kind %q, want %q", kind, KindRead)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// --- GPT --------------------------------------------------------------------

func TestLocateStateByLabel(t *testing.T) {
	f := newFixture(t, 16<<20)
	disk := buildGPTDisk(t, f.image, diskOpts{linuxType: true})
	part, err := LocateState(disk.reader)
	if err != nil {
		t.Fatalf("LocateState: %v", err)
	}
	if part.Name != "STATE" || part.FirstLBA != disk.firstLBA || part.LastLBA != disk.lastLBA {
		t.Fatalf("partition %+v, want STATE %d..%d", part, disk.firstLBA, disk.lastLBA)
	}
	if part.Sectors != disk.lastLBA-disk.firstLBA+1 || part.Bytes != part.Sectors*512 {
		t.Fatalf("geometry %+v", part)
	}
	if len(part.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", part.Warnings)
	}
	// The located partition must open as ext4 and export.
	fs, err := ext4.Open(disk.reader, part.FirstLBA, ext4.Options{})
	if err != nil {
		t.Fatalf("ext4.Open at located LBA: %v", err)
	}
	if _, err := BuildPlan(fs, ExportOptions{}); err != nil {
		t.Fatalf("export through the located partition: %v", err)
	}
}

func TestLocateStateLinuxDataFallbackAndNoPartition(t *testing.T) {
	f := newFixture(t, 16<<20)
	// The entry is not called STATE but carries the Linux filesystem GUID, so
	// the ext4 probe should accept it with a warning.
	disk := buildGPTDisk(t, f.image, diskOpts{entryName: "LOGSTATE", linuxType: true})
	part, err := LocateState(disk.reader)
	if err != nil {
		t.Fatalf("LocateState fallback: %v", err)
	}
	if part.Name != "LOGSTATE" || len(part.Warnings) == 0 {
		t.Fatalf("fallback partition %+v, want warnings", part)
	}

	// No STATE label and no Linux-type partition: a clear no-partition error.
	plain := buildGPTDisk(t, f.image, diskOpts{entryName: "LOGSTATE"})
	if _, err := LocateState(plain.reader); err == nil {
		t.Fatal("LocateState found a partition that is not STATE")
	} else if KindOf(err) != KindNoPartition {
		t.Fatalf("kind %q, want %q (%v)", KindOf(err), KindNoPartition, err)
	}
	if msg := AsError(LocateStateError(plain.reader)).Message; !strings.Contains(msg, "STATE") {
		t.Errorf("error message %q does not mention STATE", msg)
	}
}

// LocateStateError is a tiny adapter that keeps the table-driven assertion
// above readable.
func LocateStateError(dev ext4.SectorReader) error {
	_, err := LocateState(dev)
	return err
}

func TestLocateStateFallsBackToBackupHeader(t *testing.T) {
	f := newFixture(t, 16<<20)
	disk := buildGPTDisk(t, f.image, diskOpts{})
	// Break the primary header's CRC; the backup header at the end of the disk
	// must carry the lookup.
	disk.reader.data[1*512+16] ^= 0xFF
	part, err := LocateState(disk.reader)
	if err != nil {
		t.Fatalf("LocateState with broken primary header: %v", err)
	}
	if part.Name != "STATE" {
		t.Fatalf("partition %+v", part)
	}
}

// --- plan ordering ----------------------------------------------------------

func TestPlanOrderIsSortedAndRooted(t *testing.T) {
	f := newFixture(t, 16<<20)
	fs, _ := f.open(t, ext4.Options{})
	plan, err := BuildPlan(fs, ExportOptions{})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan.Entries[0].Path != "thoriumos-debug-logs/" {
		t.Errorf("first entry %q, want the root directory", plan.Entries[0].Path)
	}
	// Within each directory, names must be sorted; that is what makes the zip
	// reproducible across runs and machines.
	sort.SliceIsSorted(plan.Entries, func(i, j int) bool { return plan.Entries[i].Path < plan.Entries[j].Path })
	for i, e := range plan.Entries {
		if i == 0 {
			continue
		}
		prevDir := path.Dir(strings.TrimRight(plan.Entries[i-1].Path, "/"))
		dir := path.Dir(strings.TrimRight(e.Path, "/"))
		if prevDir == dir && plan.Entries[i-1].Path > e.Path {
			t.Errorf("entries under %q are not sorted: %q before %q", dir, plan.Entries[i-1].Path, e.Path)
		}
	}
}

func TestPlanRefusesOversizedFile(t *testing.T) {
	f := newFixture(t, 16<<20)
	fs, _ := f.open(t, ext4.Options{})
	plan, err := BuildPlan(fs, ExportOptions{MaxFileBytes: 1024})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan.Skipped == 0 || len(plan.SkippedPaths) == 0 {
		t.Fatal("an oversized file was not reported as skipped")
	}
	names := make([]string, 0, len(plan.SkippedPaths))
	for _, s := range plan.SkippedPaths {
		names = append(names, s.Path)
	}
	sort.Strings(names)
	if !strings.Contains(strings.Join(names, ","), "big.bin") {
		t.Errorf("big.bin is not in the skip report: %v", names)
	}
}
