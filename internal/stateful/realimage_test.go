package stateful

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
)

// realP7bImage is the debug image the user actually flashed. The test runs the
// exact reader code the page runs over READ_LBA against it, so the ext4 parser
// and the GPT lookup are validated on real on-disk structures instead of only
// on fixtures.
//
// The golden values below were cross-checked with e2fsprogs on the same image:
//
//	dumpe2fs -h  -> block size 4096, inode 256, desc 64, 1310720 blocks,
//	               40 groups, free blocks 949561, free inodes 272842,
//	               features extent,64bit,flex_bg,metadata_csum, volume STATE
//	debugfs dump /dev_image/bin/screenfetch -> 252913 B,
//	               sha256 1ae10596130505f2249565e11db198dad3d678e86b5275d3f2707b67b98bd278
//	debugfs stat /dev_image/usr -> fast symlink, target "."
//
// Override the path with P7B_IMAGE. When the image is absent (CI, a fresh
// checkout) the test skips: the page must not depend on an 8.5 GiB file.
const (
	defaultP7bImage = "/mnt/openfyde/r138/src/build/images-p7b-debug/fydetab_duo-thoriumos/R144-16503.20.0-d2026_12_26_180812-a1/chromiumos_image.bin"
	screenfetchSHA  = "1ae10596130505f2249565e11db198dad3d678e86b5275d3f2707b67b98bd278"
)

func realImagePath() string {
	if p := os.Getenv("P7B_IMAGE"); p != "" {
		return p
	}
	return defaultP7bImage
}

func openRealImage(t *testing.T) (*Partition, *ext4.FS, *FileReader) {
	t.Helper()
	image := realImagePath()
	if _, err := os.Stat(image); err != nil {
		t.Skipf("real P7b image not available at %s (set P7B_IMAGE to run this test)", image)
	}
	part, fs, dev, err := OpenStatePartition(image)
	if err != nil {
		t.Fatalf("open real image: %v", err)
	}
	t.Cleanup(func() { dev.Close() })
	return part, fs, dev
}

func TestRealP7bStatePartition(t *testing.T) {
	part, fs, dev := openRealImage(t)

	if part.Name != "STATE" || part.FirstLBA != 6078464 || part.LastLBA != 16564332 {
		t.Fatalf("STATE partition %+v, want LBA 6078464..16564332", part)
	}
	if part.Sectors != 10485869 || part.Bytes != 5368764928 {
		t.Fatalf("STATE geometry %d sectors / %d bytes, want 10485869 / 5368764928", part.Sectors, part.Bytes)
	}
	if part.TypeGUID != linuxFSDataType {
		t.Errorf("type GUID %s, want %s", part.TypeGUID, linuxFSDataType)
	}
	if len(part.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", part.Warnings)
	}

	super := fs.Superblock()
	want := map[string]bool{
		"extent": true, "64bit": true, "metadata_csum": true,
		"flex_bg": true, "filetype": true, "has_journal": true,
	}
	names := strings.Join(super.Features.Names, ",")
	for f := range want {
		if !strings.Contains(names, f) {
			t.Errorf("features %v do not include %s", super.Features.Names, f)
		}
	}
	if super.VolumeName != "STATE" || super.UUID != "fcff5448-0398-4172-a708-57c664a4a2cc" {
		t.Errorf("volume %q uuid %q", super.VolumeName, super.UUID)
	}
	if super.BlockSize != 4096 || super.InodeSize != 256 || super.DescSize != 64 {
		t.Errorf("geometry block/inode/desc %d/%d/%d, want 4096/256/64",
			super.BlockSize, super.InodeSize, super.DescSize)
	}
	if super.Blocks != 1310720 || super.Inodes != 327680 || super.GroupCount != 40 {
		t.Errorf("counts blocks/inodes/groups %d/%d/%d, want 1310720/327680/40",
			super.Blocks, super.Inodes, super.GroupCount)
	}
	if super.FreeBlocks != 949561 || super.FreeInodes != 272842 {
		t.Errorf("free blocks/inodes %d/%d, want 949561/272842", super.FreeBlocks, super.FreeInodes)
	}
	if super.State != "clean" {
		t.Errorf("filesystem state %q, want clean", super.State)
	}
	if super.CsumOK == nil || !*super.CsumOK {
		t.Error("metadata_csum superblock checksum did not verify")
	}

	names2, err := fs.DirNames(mustResolve(t, fs, "/"))
	if err != nil {
		t.Fatalf("list /: %v", err)
	}
	wantRoot := []string{"dev_image", "lost+found", "unencrypted", "var_overlay", "vmlinuz_hd.vblock"}
	if strings.Join(names2, ",") != strings.Join(wantRoot, ",") {
		t.Errorf("root listing %v, want %v", names2, wantRoot)
	}

	// Reading one real file end to end is the byte-level check: this hash was
	// produced by debugfs dumping the same inode.
	ino := mustResolve(t, fs, "/dev_image/bin/screenfetch")
	if !ino.IsRegular() || ino.Size != 252913 {
		t.Fatalf("screenfetch inode %+v, want regular 252913 bytes", ino)
	}
	data, err := fs.ReadFile(ino)
	if err != nil {
		t.Fatalf("read screenfetch: %v", err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != screenfetchSHA {
		t.Errorf("screenfetch sha256 %s, want %s", got, screenfetchSHA)
	}
	if ino.Permissions() != 0o755 {
		t.Errorf("screenfetch mode 0%o, want 0755", ino.Permissions())
	}

	// A fast symlink lives in i_block; e2fsprogs says "/dev_image/usr" → ".".
	link := mustResolve(t, fs, "/dev_image/usr")
	if !link.IsSymlink() {
		t.Fatalf("/dev_image/usr is not a symlink")
	}
	target, err := fs.ReadLink(link)
	if err != nil {
		t.Fatalf("ReadLink: %v", err)
	}
	if target != "." {
		t.Errorf("symlink target %q, want %q", target, ".")
	}

	// This image was built before the hook ever ran, so /thoriumos-debug-logs
	// is absent by design; the page must say exactly that instead of failing
	// with a parse error.
	if _, err := BuildPlan(fs, ExportOptions{}); err == nil {
		t.Fatal("BuildPlan found logs in an image that never ran the hook")
	} else if KindOf(err) != KindNoLogs {
		t.Fatalf("kind %q, want %q (%v)", KindOf(err), KindNoLogs, err)
	}

	stats := fs.Stats()
	if stats.BytesRead > 1<<20 {
		t.Errorf("read %d bytes for a handful of inodes: the reader is not reading only what it needs",
			stats.BytesRead)
	}
	if stats.CacheHits == 0 {
		t.Error("no cache hits: repeated metadata blocks were re-read")
	}
	if stats.BlocksRead == 0 {
		t.Error("no blocks counted")
	}
	// The device-level count must match the ext4-level count, modulo the two
	// superblock sectors read before the block layer exists.
	if dev.Bytes() < stats.BytesRead {
		t.Errorf("device served %d bytes but ext4 counted %d", dev.Bytes(), stats.BytesRead)
	}
}

func TestReaderSourcesNeverWrite(t *testing.T) {
	// The read-only promise is structural, but a future edit could still call
	// a write opcode on the session. Pin it: nothing under internal/ext4 or
	// internal/stateful may name a write/erase transfer.
	forbidden := []string{"OpWriteLBA", "WriteLBAs", "OpEraseLBA", "EraseLBAs", "OpDeviceReset", "OpWrite"}
	files, err := filepath.Glob("../ext4/*.go")
	if err != nil {
		t.Fatal(err)
	}
	local, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(files, local...) {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, word := range forbidden {
			if strings.Contains(string(data), word) {
				t.Errorf("%s mentions %s: the export path must stay read-only", name, word)
			}
		}
	}
}

func mustResolve(t *testing.T, fs *ext4.FS, path string) *ext4.Inode {
	t.Helper()
	ino, err := fs.ResolvePath(path)
	if err != nil {
		t.Fatalf("resolve %s: %v", path, err)
	}
	return ino
}
