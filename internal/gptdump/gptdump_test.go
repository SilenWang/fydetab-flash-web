package gptdump

import (
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
)

// p7bLike lays out a table shaped like the P7b image: a 32 MiB RWFW/uboot
// partition right after the GPT, kernels further up and a grown STATE.
func p7bLike(t *testing.T) (*memdev.Device, *Dump) {
	t.Helper()
	const diskSectors = 0x20000
	dev := memdev.New(diskSectors)
	err := dev.WriteGPT([]memdev.Part{
		{Name: "uboot", First: 64, Sectors: 8192},      // 0x40..0x203f
		{Name: "KERN-A", First: 0x11000, Sectors: 300}, // above the window
		{Name: "STATE", First: 0x12000, Sectors: 0x20000 - 34 - 0x12000 + 1},
	}, diskSectors)
	if err != nil {
		t.Fatalf("WriteGPT: %v", err)
	}
	dump, err := DumpGPT(dev, 0x10000)
	if err != nil {
		t.Fatalf("DumpGPT: %v", err)
	}
	return dev, dump
}

func TestDumpGPTPrimaryAndFreeRuns(t *testing.T) {
	_, dump := p7bLike(t)

	if dump.TableSource != "primary" {
		t.Fatalf("table source = %q, want primary", dump.TableSource)
	}
	if dump.Primary == nil || !dump.Primary.CRCOK {
		t.Fatalf("primary header missing or CRC not verified: %+v", dump.Primary)
	}
	if dump.Backup == nil {
		t.Fatalf("backup header was not read")
	}
	if len(dump.Entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(dump.Entries))
	}
	// The first free run is the gap between the GPT entry array and uboot; the
	// second is everything after uboot up to the window end, because KERN-A
	// starts past 32 MiB.
	want := []Run{
		{FirstLBA: 34, LastLBA: 63, Sectors: 30, Bytes: 15360},
		{FirstLBA: 8256, LastLBA: 0xFFFF, Sectors: 0x10000 - 8256, Bytes: (0x10000 - 8256) * 512},
	}
	if len(dump.FreeRunsInWindow) != len(want) {
		t.Fatalf("free runs = %+v, want %+v", dump.FreeRunsInWindow, want)
	}
	for i := range want {
		if dump.FreeRunsInWindow[i] != want[i] {
			t.Errorf("free run %d = %+v, want %+v", i, dump.FreeRunsInWindow[i], want[i])
		}
	}
	if dump.FreeBytesInWindow != 15360+uint64((0x10000-8256)*512) {
		t.Errorf("free bytes = %d", dump.FreeBytesInWindow)
	}
	if dump.Entries[0].InWindow != true {
		t.Errorf("uboot should be marked inside the window")
	}
	if !hasNote(dump.Notes, "KERN-A") {
		t.Logf("notes: %v", dump.Notes)
	}
}

func TestDumpGPTFallsBackToBackupHeader(t *testing.T) {
	dev, _ := p7bLike(t)
	// Corrupt one byte of the primary header's CRC field.
	dev.Data[512+16] ^= 0xFF

	dump, err := DumpGPT(dev, 0x10000)
	if err != nil {
		t.Fatalf("DumpGPT with a broken primary: %v", err)
	}
	if dump.TableSource != "backup" {
		t.Fatalf("table source = %q, want backup", dump.TableSource)
	}
	if dump.PrimaryErr == "" {
		t.Fatalf("primary error was not reported")
	}
	if len(dump.Entries) != 3 {
		t.Fatalf("entries from the backup table = %d, want 3", len(dump.Entries))
	}
	if !hasNote(dump.Notes, "备份表") {
		t.Errorf("notes do not mention the fallback: %v", dump.Notes)
	}
}

func TestDumpGPTWithoutATable(t *testing.T) {
	dev := memdev.New(0x1000)
	if _, err := DumpGPT(dev, 0x10000); err == nil {
		t.Fatalf("DumpGPT accepted a device with no GPT")
	} else if KindOf(err) != KindNoTable {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindNoTable, err)
	}
}

func TestFreeRunsShrinkOnOverlap(t *testing.T) {
	entries := []Entry{
		{Name: "a", FirstLBA: 100, LastLBA: 200},
		{Name: "b", FirstLBA: 150, LastLBA: 300},
	}
	runs := freeRuns(entries, 400)
	// The overlap must not widen the free space: 34..99, 301..399.
	if len(runs) != 2 {
		t.Fatalf("runs = %+v", runs)
	}
	if runs[0].FirstLBA != 34 || runs[0].LastLBA != 99 {
		t.Errorf("first run = %+v", runs[0])
	}
	if runs[1].FirstLBA != 301 || runs[1].LastLBA != 399 {
		t.Errorf("second run = %+v", runs[1])
	}
}

func TestFormatGUID(t *testing.T) {
	// ChromeOS KERN-A type GUID, rendered the EFI mixed-endian way.
	b := [16]byte{0x5d, 0x2a, 0x3a, 0xfe, 0x32, 0x4f, 0xa7, 0x41,
		0xb7, 0x25, 0xac, 0xcc, 0x32, 0x85, 0xa3, 0x09}
	if got := FormatGUID(b); got != "fe3a2a5d-4f32-41a7-b725-accc3285a309" {
		t.Fatalf("FormatGUID = %q", got)
	}
}

func hasNote(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}
