package lbdump

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
)

// deviceShapedDump is the real board's GPT shape (SIL-1749): the largest free
// run in the 32 MiB window is LBA 34..16383 because the device GPT has no
// partition there (uboot starts at LBA 16384). The IDB is not in the GPT, but
// it is at LBA 64.
func deviceShapedDump() *gptdump.Dump {
	return &gptdump.Dump{
		TableSource: "primary",
		WindowSectors: 0x10000,
		Entries: []gptdump.Entry{
			{Index: 10, Name: "uboot", FirstLBA: 16384, LastLBA: 24575, Sectors: 8192},
			{Index: 9, Name: "resource", FirstLBA: 24580, LastLBA: 57347, Sectors: 32768},
		},
		FreeRunsInWindow: []gptdump.Run{
			{FirstLBA: 34, LastLBA: 16383, Sectors: 16350, Bytes: 16350 * 512},
			{FirstLBA: 24579, LastLBA: 24579, Sectors: 1, Bytes: 512},
			{FirstLBA: 57348, LastLBA: 57407, Sectors: 60, Bytes: 60 * 512},
		},
	}
}

// TestSelectRegionNeverCoversIDB is the regression gate for SIL-1749: even
// when the whole LBA 34..16383 run is GPT-free, the chosen region must start
// above the BootROM IDB block (LBA 64..639) and keep the bulk of the run.
func TestSelectRegionNeverCoversIDB(t *testing.T) {
	res, err := SelectRegion(deviceShapedDump(), RegionOptions{})
	if err != nil {
		t.Fatalf("SelectRegion: %v", err)
	}
	resFirst, resLast := BootloaderReservedRange()
	if res.LBA < resLast+1 {
		t.Fatalf("region starts at LBA %d, inside/at the IDB reservation %d..%d", res.LBA, resFirst, resLast)
	}
	if OverlapsBootloader(res.LBA, res.Sectors) {
		t.Fatalf("region LBA %d+%d overlaps the IDB reservation", res.LBA, res.Sectors)
	}
	if res.LBA != resLast+1 {
		t.Fatalf("region starts at LBA %d, want the first usable sector %d", res.LBA, resLast+1)
	}
	// The usable run 640..16383 is 15,744 sectors (~7.7 MiB): large enough for
	// the P15 crash dumps (~6 MiB estimate) without dropping below MinRegionBytes.
	if res.Sectors != 16383-(resLast+1)+1 {
		t.Fatalf("region sectors = %d, want %d", res.Sectors, 16383-(resLast+1)+1)
	}
	if res.Bytes < 7<<20 {
		t.Fatalf("region bytes = %d, want >= 7 MiB (budget must not collapse)", res.Bytes)
	}
	if !strings.Contains(res.Note, "IDB") {
		t.Errorf("region note does not mention the avoided IDB: %q", res.Note)
	}
}

// TestSelectRegionKeepsP7bShape pins the P7b image layout (free run only
// LBA 34..63): the belt below the IDB is still usable, exactly as before.
func TestSelectRegionKeepsP7bShape(t *testing.T) {
	dump := &gptdump.Dump{
		WindowSectors: 0x10000,
		FreeRunsInWindow: []gptdump.Run{
			{FirstLBA: 34, LastLBA: 63, Sectors: 30, Bytes: 30 * 512},
		},
	}
	res, err := SelectRegion(dump, RegionOptions{})
	if err != nil {
		t.Fatalf("SelectRegion: %v", err)
	}
	if res.LBA != 34 || res.Sectors != 30 || res.Bytes != 15360 {
		t.Fatalf("region = %+v, want LBA 34 / 30 sectors / 15360 bytes", res)
	}
}

// TestSelectRegionRejectsRunOnlyInsideIDB: a free run that lies entirely in
// the reserved block must be refused rather than written.
func TestSelectRegionRejectsRunOnlyInsideIDB(t *testing.T) {
	resFirst, resLast := BootloaderReservedRange()
	dump := &gptdump.Dump{
		WindowSectors: 0x10000,
		FreeRunsInWindow: []gptdump.Run{
			{FirstLBA: resFirst, LastLBA: resLast, Sectors: resLast - resFirst + 1, Bytes: (resLast - resFirst + 1) * 512},
		},
	}
	if _, err := SelectRegion(dump, RegionOptions{}); err == nil {
		t.Fatalf("SelectRegion accepted a run entirely inside the IDB reservation")
	} else if KindOf(err) != KindNoRegion {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoRegion, err)
	}
}

// TestSelectRegionSplitsAroundIDB checks that a run starting below and ending
// above the reservation yields the post-IDB segment, not the whole run.
func TestSelectRegionSplitsAroundIDB(t *testing.T) {
	dump := &gptdump.Dump{
		WindowSectors: 0x10000,
		FreeRunsInWindow: []gptdump.Run{
			{FirstLBA: 34, LastLBA: 1023, Sectors: 990, Bytes: 990 * 512},
		},
	}
	res, err := SelectRegion(dump, RegionOptions{})
	if err != nil {
		t.Fatalf("SelectRegion: %v", err)
	}
	if res.LBA != BootloaderReservedLastLBA()+1 {
		t.Fatalf("region LBA = %d, want %d", res.LBA, BootloaderReservedLastLBA()+1)
	}
	if OverlapsBootloader(res.LBA, res.Sectors) {
		t.Fatalf("region overlaps IDB")
	}
}

// TestWriteRefusesIDBOverlap is the write-side belt: even an explicit LBA 34
// with a payload long enough to reach LBA 64 must be refused.
func TestWriteRefusesIDBOverlap(t *testing.T) {
	dev := memdev.New(0x10000)
	payload := make([]byte, 32*1024) // 512 + 32 KiB spans LBA 34..98
	if _, err := Write(dev, 34, 64*1024, payload, "p9-debug", 1); err == nil {
		t.Fatalf("Write accepted a range covering LBA 64")
	} else if KindOf(err) != KindNoRegion {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoRegion, err)
	}
	for _, b := range dev.Data[64*512 : 64*512+512] {
		if b != 0 {
			t.Fatalf("refused Write still modified LBA 64")
		}
	}
	// Starting above the reservation is accepted.
	if _, err := Write(dev, BootloaderReservedLastLBA()+1, 64*1024, payload, "p9-debug", 1); err != nil {
		t.Fatalf("Write above the reservation: %v", err)
	}
}

// TestWriteKeepsP7bPreliminaryRegion: the existing 15 KiB belt below LBA 64
// still works.
func TestWriteKeepsP7bPreliminaryRegion(t *testing.T) {
	dev := memdev.New(0x10000)
	if _, err := Write(dev, 34, 15360, []byte("small"), "p9-debug", 1); err != nil {
		t.Fatalf("Write in LBA 34..63: %v", err)
	}
}

// TestIDBReservationCoversImageIDB pins the numbers the reservation is built
// from: the P15/P16 New IDB is 264 KiB (528 sectors) from LBA 64, so the
// reserved block must be at least that large and must cover LBA 64..531
// (where the image's non-zero IDB bytes end).
func TestIDBReservationCoversImageIDB(t *testing.T) {
	if BootloaderReservedFirstLBA != 64 {
		t.Fatalf("reserved first LBA = %d, want 64", BootloaderReservedFirstLBA)
	}
	const idbBytes = 270336 // FlashHead+FlashData+FlashBoot, 2 KiB aligned (uf --dry-run idbBytes)
	if BootloaderReservedSectors*512 < idbBytes {
		t.Fatalf("reserved %d bytes, want >= %d", BootloaderReservedSectors*512, idbBytes)
	}
	if last := BootloaderReservedLastLBA(); last < 531 {
		t.Fatalf("reserved last LBA = %d, want >= 531 (image IDB non-zero extent)", last)
	}
	if !OverlapsBootloader(64, 1) || !OverlapsBootloader(531, 1) || OverlapsBootloader(640, 1) {
		t.Fatalf("OverlapsBootloader boundaries are wrong")
	}
}

// TestP15BudgetFitsAboveIDB pins the P15 audit concern: giving the IDB its
// space must not make the P15 crash tree overflow. The device-shaped region is
// LBA 640..16383 = 8,060,928 B; a worst-case P15 tree (4 MiB browser dumps,
// the ~2 MB P9 log set and 8 chrome log snapshots) must still keep every
// crash/ file and drop only lower-priority live-log copies first.
func TestP15BudgetFitsAboveIDB(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, n int) {
		t.Helper()
		p := dir + "/" + rel
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, bytes.Repeat([]byte{byte(n % 251)}, n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 4 MiB of crash dumps (the hook's CRASH_MAX_KB cap).
	for i := 0; i < 4; i++ {
		write("crash/daemon_store_crash/hash1/chrome.20270101.00000"+string(rune('0'+i))+".dmp", 1<<20)
	}
	// The P9 log set was 2.0 MB total; approximate it with 1.8 MB of logs.
	write("logs/ui/ui.LATEST", 200<<10)
	write("logs/system/messages", 400<<10)
	write("logs/system/dmesg.log", 300<<10)
	write("logs/chrome/chrome_270101-173610", 300<<10)
	write("logs/chrome/chrome_270101-173620", 300<<10)
	write("logs/chrome/chrome_270101-173645", 300<<10)
	// P15 live-log snapshots (rank 10): 8 x 256 KiB.
	for i := 0; i < 8; i++ {
		write("logs/chrome/user_snap/snap_270101-1737"+string(rune('0'+i))+"/chrome", 256<<10)
	}

	capacity := uint64(15744) * SectorSize // LBA 640..16383 on the real device
	payload, err := BuildPayload(PayloadOptions{StateDir: dir, MaxBytes: capacity - PayloadOffset, BuildTag: "p16-debug"})
	if err != nil {
		t.Fatalf("BuildPayload: %v", err)
	}
	if payload.BytesLen+PayloadOffset > capacity {
		t.Fatalf("payload %d + header exceeds the %d-byte region", payload.BytesLen, capacity)
	}
	kept := map[string]bool{}
	for _, f := range payload.Files {
		kept[f.Path] = true
	}
	for i := 0; i < 4; i++ {
		want := "crash/daemon_store_crash/hash1/chrome.20270101.00000" + string(rune('0'+i)) + ".dmp"
		if !kept[want] {
			t.Errorf("crash dump %s was dropped by the new IDB-safe budget", want)
		}
	}
	// Anything dropped must be lower priority than crash/ (rank 8) and must be
	// listed in the manifest.
	for _, f := range payload.Dropped {
		if fileRank(f.Path) < 8 {
			t.Errorf("high-priority file %s was dropped (rank %d)", f.Path, fileRank(f.Path))
		}
	}
}
