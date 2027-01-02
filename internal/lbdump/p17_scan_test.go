package lbdump

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
)

// writeRawContainer lays a container down without going through Write, so the
// fixture can model a pre-P16 collector that wrote from LBA 34 across the
// BootROM IDB block.
func writeRawContainer(t *testing.T, dev *memdev.Device, lba, capacity uint64, payload []byte, tag string, created int64) Header {
	t.Helper()
	h := Header{
		Version:     Version,
		PayloadLen:  uint64(len(payload)),
		PayloadHash: sha256.Sum256(payload),
		Capacity:    capacity,
		CreatedUnix: uint64(created),
		BuildTag:    tag,
	}
	sector, err := EncodeHeader(h)
	if err != nil {
		t.Fatalf("EncodeHeader: %v", err)
	}
	dev.CopyAt(lba, sector)
	dev.CopyAt(lba+1, payload)
	return h
}

// seedRestoredIDB writes the New IDB block (LBA 64..591) the way the P16
// "restore BootROM IDB" action did, clobbering the payload of a legacy dump
// that started at LBA 34 while leaving its header at LBA 34 intact.
func seedRestoredIDB(dev *memdev.Device) {
	idb := make([]byte, 528*SectorSize)
	copy(idb, []byte("RKNS"))
	for i := 4; i < len(idb); i++ {
		idb[i] = byte(i*31 + 7)
	}
	dev.CopyAt(BootloaderReservedFirstLBA, idb)
}

// TestScanSkipsLegacyCorruptCandidateAndFindsNewDump is the SIL-1756 synthetic
// reproduction: a pre-P16 dump header at LBA 34 whose payload was overwritten
// by the restored IDB (LBA 64..591), plus a valid P16 dump at LBA 640.
//
// Before the fix auto-scan stopped at LBA 34 and Read failed with dump-corrupt;
// Scan must skip the legacy region and land on the P16 container at LBA 640.
func TestScanSkipsLegacyCorruptCandidateAndFindsNewDump(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000

	// The legacy P9/P15 container started at LBA 34 with a payload large enough
	// to span LBA 64..591 (its payload starts at LBA 35).
	oldPayload := bytes.Repeat([]byte("O"), 600*SectorSize)
	writeRawContainer(t, dev, P7bImageFreeLBA, 0x800000, oldPayload, "p9-debug", 1)
	seedRestoredIDB(dev)

	newPayload := []byte("p16 dump payload\nsecond line\n")
	newLBA := BootloaderReservedLastLBA() + 1 // 640
	if _, err := Write(dev, newLBA, 0x4000, newPayload, "p16-debug", 2); err != nil {
		t.Fatalf("Write P16 container: %v", err)
	}

	loc, err := Scan(dev, ScanOptions{Sectors: 0x10000}, nil)
	if err != nil {
		t.Fatalf("Scan: %s: %v", KindOf(err), err)
	}
	// Read at whatever Scan selected, exactly like the page does. Before the
	// fix Scan stops on the legacy header at LBA 34 and this fails with
	// dump-corrupt (its payload was overwritten by the restored IDB).
	var got []byte
	report, err := Read(dev, loc, func(chunk []byte) error {
		got = append(got, chunk...)
		return nil
	})
	if err != nil {
		t.Fatalf("Read after Scan (LBA %d): %s: %v", loc.LBA, KindOf(err), err)
	}
	if loc.LBA != newLBA {
		t.Fatalf("Scan landed on LBA %d, want %d", loc.LBA, newLBA)
	}
	if loc.Method != "scan" || loc.Header.BuildTag != "p16-debug" {
		t.Fatalf("location = %+v", loc)
	}
	if !bytes.Equal(got, newPayload) {
		t.Fatalf("payload = %q, want %q", got, newPayload)
	}
	if report.Bytes != uint64(len(newPayload)) || report.Header.BuildTag != "p16-debug" {
		t.Fatalf("report = %+v", report)
	}
}

// TestScanReportsCorruptWhenOnlyLegacyHeaderExists pins the failure reporting
// for a device that still only has the pre-P16 dump: the legacy header is not
// hidden behind a generic no-dump; the user gets a clear dump-corrupt naming
// LBA 34 and the reserved IDB region.
func TestScanReportsCorruptWhenOnlyLegacyHeaderExists(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	oldPayload := bytes.Repeat([]byte("O"), 600*SectorSize)
	writeRawContainer(t, dev, P7bImageFreeLBA, 0x800000, oldPayload, "p9-debug", 1)
	seedRestoredIDB(dev)

	_, err := Scan(dev, ScanOptions{Sectors: 0x10000}, nil)
	if err == nil {
		t.Fatalf("Scan accepted a legacy dump whose payload was clobbered by the IDB")
	}
	if KindOf(err) != KindCorrupt {
		t.Fatalf("kind = %q, want %q (%v)", KindOf(err), KindCorrupt, err)
	}
	if !strings.Contains(err.Error(), "LBA 34") {
		t.Fatalf("error does not name the legacy header LBA: %v", err)
	}
}

// TestScanSkipsCorruptCandidateInNewRegion covers a corrupt container above the
// reservation too: a header whose payload fails the sha256 check must not stop
// the scan; the next valid container wins.
func TestScanSkipsCorruptCandidateInNewRegion(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	badPayload := bytes.Repeat([]byte("B"), 1024)
	writeRawContainer(t, dev, 640, 0x4000, badPayload, "bad-candidate", 1)
	dev.Data[641*SectorSize] ^= 0xFF // corrupt its payload, header CRC stays valid
	goodPayload := []byte("good candidate payload")
	if _, err := Write(dev, 768, 0x4000, goodPayload, "good-candidate", 2); err != nil {
		t.Fatalf("Write good container: %v", err)
	}
	loc, err := Scan(dev, ScanOptions{Sectors: 0x10000}, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if loc.LBA != 768 || loc.Header.BuildTag != "good-candidate" {
		t.Fatalf("location = %+v, want LBA 768 good-candidate", loc)
	}
}

// TestExplicitReadAtStillReads640 pins the user-side workaround: entering
// Dump LBA 640 directly must keep working without going through Scan.
func TestExplicitReadAtStillReads640(t *testing.T) {
	dev := memdev.New(0x20000)
	dev.Window = 0x10000
	oldPayload := bytes.Repeat([]byte("O"), 600*SectorSize)
	writeRawContainer(t, dev, P7bImageFreeLBA, 0x800000, oldPayload, "p9-debug", 1)
	seedRestoredIDB(dev)
	newPayload := []byte("explicit 640 payload")
	if _, err := Write(dev, 640, 0x4000, newPayload, "p16-debug", 2); err != nil {
		t.Fatalf("Write: %v", err)
	}
	loc, err := ReadAt(dev, 640)
	if err != nil {
		t.Fatalf("ReadAt(640): %v", err)
	}
	if loc.Method != "explicit" || loc.LBA != 640 {
		t.Fatalf("location = %+v", loc)
	}
	report, err := Read(dev, loc, func([]byte) error { return nil })
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if report.Bytes != uint64(len(newPayload)) {
		t.Fatalf("report = %+v", report)
	}
}
