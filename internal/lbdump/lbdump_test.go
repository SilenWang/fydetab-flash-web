package lbdump

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
)

func TestContainerRoundTrip(t *testing.T) {
	dev := memdev.New(0x1000)
	payload := []byte("p9 dump payload: hello\nsecond line\n")
	created := int64(1700000000)
	h, err := Write(dev, 34, 15360, payload, "p9-debug", created)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if h.PayloadSHA256() != sha256Hex(payload) {
		t.Fatalf("header sha = %s, want %s", h.PayloadSHA256(), sha256Hex(payload))
	}

	loc, err := ReadAt(dev, 34)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if loc.Header.PayloadLen != uint64(len(payload)) || loc.Header.BuildTag != "p9-debug" {
		t.Fatalf("decoded header = %+v", loc.Header)
	}
	if loc.Header.CreatedUnix != uint64(created) || loc.Header.Capacity != 15360 {
		t.Fatalf("created/capacity not preserved: %+v", loc.Header)
	}
	var got []byte
	report, err := Read(dev, loc, func(chunk []byte) error {
		got = append(got, chunk...)
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
	if report.SHA256 != sha256Hex(payload) || report.Bytes != uint64(len(payload)) {
		t.Fatalf("report = %+v", report)
	}
	if loc.Header.Truncated() {
		t.Fatalf("unexpected truncated flag")
	}
}

func TestScanFindsContainerAtSectorOffset(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	payload := bytes.Repeat([]byte("A"), 3000)
	// 0x300 (LBA 768) is above the BootROM IDB reservation (LBA 64..639); the
	// old fixture used 0x40, which is the IDB sector itself.
	if _, err := Write(dev, 0x300, 0x4000, payload, "p9-debug", 1); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var steps int
	loc, err := Scan(dev, ScanOptions{Sectors: 0x10000}, func(ScanProgress) { steps++ })
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if loc.LBA != 0x300 || loc.Method != "scan" {
		t.Fatalf("location = %+v", loc)
	}
	if steps == 0 {
		t.Fatalf("no scan progress was reported")
	}
	if loc.Header.PayloadLen != uint64(len(payload)) {
		t.Fatalf("payload len = %d", loc.Header.PayloadLen)
	}
}

func TestScanNoDump(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	if _, err := Scan(dev, ScanOptions{Sectors: 0x10000}, nil); err == nil {
		t.Fatalf("Scan found a dump on an empty device")
	} else if KindOf(err) != KindNoDump {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoDump, err)
	}
}

func TestScanRejectsCorruptHeader(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	payload := []byte("data")
	if _, err := Write(dev, 34, 15360, payload, "p9-debug", 1); err != nil {
		t.Fatalf("Write: %v", err)
	}
	// Corrupt the header CRC field.
	dev.Data[34*512+104] ^= 0xFF
	if _, err := Scan(dev, ScanOptions{Sectors: 0x10000}, nil); err == nil {
		t.Fatalf("Scan accepted a corrupt header")
	} else if KindOf(err) != KindCorrupt {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindCorrupt, err)
	}
}

func TestReadDetectsCorruptPayload(t *testing.T) {
	dev := memdev.New(0x1000)
	payload := bytes.Repeat([]byte("x"), 1024)
	if _, err := Write(dev, 34, 15360, payload, "p9-debug", 1); err != nil {
		t.Fatalf("Write: %v", err)
	}
	dev.Data[34*512+PayloadOffset+10] ^= 0xFF
	loc, err := ReadAt(dev, 34)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if _, err := Read(dev, loc, func([]byte) error { return nil }); err == nil {
		t.Fatalf("Read accepted a corrupt payload")
	} else if KindOf(err) != KindCorrupt {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindCorrupt, err)
	}
}

func TestVerifyTruncated(t *testing.T) {
	h := Header{PayloadLen: 100, PayloadHash: sha256.Sum256(make([]byte, 100))}
	if err := Verify(h, make([]byte, 10)); KindOf(err) != KindTruncated {
		t.Fatalf("Verify(short) kind = %q, want %q (%v)", KindOf(err), KindTruncated, err)
	}
}

func TestUnsupportedVersion(t *testing.T) {
	sector, err := EncodeHeader(Header{Version: Version, PayloadLen: 1})
	if err != nil {
		t.Fatalf("EncodeHeader: %v", err)
	}
	sector[8] = 99
	if _, err := DecodeHeader(sector); KindOf(err) != KindUnsupported {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindUnsupported, err)
	}
}

func TestWriteRefusesOversizeRegion(t *testing.T) {
	dev := memdev.New(0x1000)
	if _, err := Write(dev, 34, 512, []byte("too big"), "p9-debug", 1); KindOf(err) != KindNoRegion {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoRegion, err)
	}
}

func TestSelectRegionFromGPT(t *testing.T) {
	// The P7b shape: RWFW/uboot owns LBA 64..65599, so the only free run in
	// the window is LBA 34..63.
	dev := memdev.New(0x20000)
	if err := dev.WriteGPT([]memdev.Part{{Name: "uboot", First: 64, Sectors: 0x10000 - 64}}, 0x20000); err != nil {
		t.Fatalf("WriteGPT: %v", err)
	}
	dump, err := gptdump.DumpGPT(dev, 0x10000)
	if err != nil {
		t.Fatalf("DumpGPT: %v", err)
	}
	region, err := SelectRegion(dump, RegionOptions{})
	if err != nil {
		t.Fatalf("SelectRegion: %v", err)
	}
	if region.LBA != 34 || region.Sectors != 30 || region.Bytes != 15360 {
		t.Fatalf("region = %+v, want LBA 34..63 (15360 bytes)", region)
	}
	if region.LBA < gptdump.ReservedSectors {
		t.Fatalf("region overlaps the GPT reserved area: %+v", region)
	}
}

func TestSelectRegionCapsToMaxBytes(t *testing.T) {
	dev := memdev.New(0x20000)
	if err := dev.WriteGPT([]memdev.Part{{Name: "uboot", First: 8192, Sectors: 0x10000 - 8192}}, 0x20000); err != nil {
		t.Fatalf("WriteGPT: %v", err)
	}
	dump, err := gptdump.DumpGPT(dev, 0x10000)
	if err != nil {
		t.Fatalf("DumpGPT: %v", err)
	}
	region, err := SelectRegion(dump, RegionOptions{MaxBytes: 64 * 1024})
	if err != nil {
		t.Fatalf("SelectRegion: %v", err)
	}
	// The single free run is LBA 34..8191, but it crosses the BootROM IDB at
	// LBA 64..639: the chosen region starts right above the reservation and is
	// then capped to MaxBytes (SIL-1749).
	if region.LBA != BootloaderReservedLastLBA()+1 || region.Bytes != 64*1024 {
		t.Fatalf("region = %+v, want LBA %d with 64 KiB", region, BootloaderReservedLastLBA()+1)
	}
}

func TestSelectRegionRefusesFullWindow(t *testing.T) {
	dev := memdev.New(0x20000)
	if err := dev.WriteGPT([]memdev.Part{{Name: "fills-window", First: 34, Sectors: 0x10000 - 34}}, 0x20000); err != nil {
		t.Fatalf("WriteGPT: %v", err)
	}
	dump, err := gptdump.DumpGPT(dev, 0x10000)
	if err != nil {
		t.Fatalf("DumpGPT: %v", err)
	}
	if _, err := SelectRegion(dump, RegionOptions{}); KindOf(err) != KindNoRegion {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoRegion, err)
	}
}

func TestBuildPayloadDropsByPriorityWhenCramped(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, data []byte) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// chrome is the highest-priority file but far too big for the budget;
	// ui.LATEST and messages are small and must survive.
	write("logs/chrome/chrome", bytes.Repeat([]byte("chrome "), 20000))
	write("logs/ui/ui.LATEST", []byte("ui line\n"))
	write("logs/system/messages", []byte("messages line\n"))
	write("lbdump-status.json", []byte(`{"ok":true}`)) // collector bookkeeping: excluded

	// gzip of the small files is a few hundred bytes; give it room for the
	// manifest plus those two files but not 140 KB of chrome log.
	const budget = 1500
	at := func() time.Time { return time.Unix(1700000000, 0) }
	p, err := BuildPayload(PayloadOptions{StateDir: dir, MaxBytes: budget, Now: at, BuildTag: "p9-test"})
	if err != nil {
		t.Fatalf("BuildPayload: %v", err)
	}
	if !p.Truncated {
		t.Fatalf("payload was not marked truncated")
	}
	if uint64(len(p.Bytes)) > budget {
		t.Fatalf("payload is %d bytes, budget %d", len(p.Bytes), budget)
	}
	paths := map[string]bool{}
	for _, f := range p.Files {
		paths[f.Path] = true
	}
	if !paths["logs/ui/ui.LATEST"] || !paths["logs/system/messages"] {
		t.Fatalf("small high-priority files were dropped: %+v", p.Files)
	}
	if paths["logs/chrome/chrome"] {
		t.Fatalf("the oversized chrome log should have been dropped: %+v", p.Files)
	}
	if paths["lbdump-status.json"] {
		t.Fatalf("collector bookkeeping leaked into the dump")
	}
	if len(p.Dropped) == 0 || p.Dropped[0].Path != "logs/chrome/chrome" {
		t.Fatalf("dropped list = %+v", p.Dropped)
	}

	// The archive must be a valid tar.gz with the manifest and the kept files.
	entries := readTarGz(t, p.Bytes)
	if !strings.Contains(entries["LBDUMP-INFO.txt"], "logs/chrome/chrome") {
		t.Errorf("manifest does not list the dropped file:\n%s", entries["LBDUMP-INFO.txt"])
	}
	if entries["thoriumos-debug-logs/logs/ui/ui.LATEST"] != "ui line\n" {
		t.Errorf("ui.LATEST content = %q", entries["thoriumos-debug-logs/logs/ui/ui.LATEST"])
	}
	if _, ok := entries["thoriumos-debug-logs/logs/chrome/chrome"]; ok {
		t.Errorf("dropped file is present in the archive")
	}
	if p.Sha256 != sha256Hex(p.Bytes) {
		t.Errorf("payload sha mismatch")
	}

	// Same inputs, same timestamp => byte-identical archive.
	again, err := BuildPayload(PayloadOptions{StateDir: dir, MaxBytes: budget, Now: at, BuildTag: "p9-test"})
	if err != nil {
		t.Fatalf("BuildPayload (again): %v", err)
	}
	if !bytes.Equal(again.Bytes, p.Bytes) {
		t.Errorf("payload is not reproducible with a fixed clock")
	}
}

func TestBuildPayloadWithoutLogs(t *testing.T) {
	dir := t.TempDir()
	if _, err := BuildPayload(PayloadOptions{StateDir: dir}); KindOf(err) != KindNoDump {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoDump, err)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func readTarGz(t *testing.T, data []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read: %v", err)
		}
		out[hdr.Name] = string(b)
	}
}
