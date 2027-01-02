package uf

// Recovery plan A (SIL-1749): write the image's raw RKNS block back to LBA 64
// and stop, without rebuilding it with a byte model (SIL-515 showed a wrong
// model over a New IDB leaves the board unbootable).

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// rawIDBBlock is a small sector-aligned RKNS block used as the "image's LBA 64"
// bytes. The real image block is 270,336 B; the code only cares that it is a
// multiple of 512 and starts with RKNS.
func rawIDBBlock(sectors int) []byte {
	b := make([]byte, sectors*SectorSize)
	copy(b, "RKNS")
	for i := 4; i < len(b); i++ {
		b[i] = byte(i*17 + 3)
	}
	return b
}

func repairSim(t *testing.T, cfg SimConfig) (*SimConnector, []byte) {
	t.Helper()
	raw := rawIDBBlock(16)
	cfg.Chip = ""
	if cfg.FlashSectors == 0 {
		cfg.FlashSectors = 0x400
	}
	if cfg.BCDUSB == 0 {
		cfg.BCDUSB = 0x0201
	}
	if cfg.IDB == nil {
		// What the device actually held after the P15 dump clobbered LBA 64.
		corrupt := make([]byte, IDBProbeSectors*SectorSize)
		corrupt[0], corrupt[1], corrupt[2], corrupt[3] = 0xb7, 0x09, 0xb8, 0x1d
		cfg.IDB = corrupt
	}
	return NewSimConnector(cfg), raw
}

func repairOptions(raw []byte) Options {
	opts := testOptions()
	opts.IDBRaw = raw
	opts.IDBOnly = true
	opts.RewriteIDB = true
	opts.SkipSignatureCheck = false
	opts.SkipReadback = false
	return opts
}

func TestIDBRepairWritesRawBlockAndStops(t *testing.T) {
	conn, raw := repairSim(t, SimConfig{})
	plan := IDBRepairPlan(raw)
	rep, err := Run(context.Background(), plan, &memSource{data: raw}, conn, repairOptions(raw))
	if err != nil {
		t.Fatalf("repair run: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if rep.IDB == nil || rep.IDB.Model != ModelImageIDBRaw || !rep.IDB.Overwritten {
		t.Fatalf("IDB report = %+v, want model %s overwritten", rep.IDB, ModelImageIDBRaw)
	}
	if rep.IDB.Existing != string(IDBTypeUnknown) || !strings.Contains(rep.IDB.ExistingMagic, "b709b81d") {
		t.Fatalf("existing IDB report = %+v, want the corrupt b709b81d bytes", rep.IDB)
	}
	got, err := conn.FlashAt(IDBDefaultLBA, len(raw))
	if err != nil {
		t.Fatalf("read flash: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("LBA 64 does not hold the raw image IDB block")
	}
	if rep.BytesWritten != int64(len(raw)) || rep.TotalBytes != int64(len(raw)) {
		t.Fatalf("bytes written/total = %d/%d, want only the %d-byte IDB", rep.BytesWritten, rep.TotalBytes, len(raw))
	}
	// Only the gpt phase ran; no partition write, tail erase or reset phase.
	for _, ph := range rep.Phases {
		if ph.Phase == PhaseWrite || ph.Phase == PhaseErase || ph.Phase == PhaseReset {
			t.Fatalf("IDB-only run ran phase %q: %+v", ph.Phase, rep.Phases)
		}
	}
	// The sector right after the block must still be untouched.
	next, err := conn.FlashAt(IDBDefaultLBA+uint32(len(raw)/SectorSize), SectorSize)
	if err != nil {
		t.Fatalf("read after IDB: %v", err)
	}
	for _, b := range next {
		if b != 0 {
			t.Fatalf("IDB-only write touched the sector after the block")
		}
	}
}

func TestIDBRepairRefusesNonRKNSBlock(t *testing.T) {
	conn, _ := repairSim(t, SimConfig{})
	raw := rawIDBBlock(16)
	copy(raw, "RK28") // the SIL-515 mistake: a legacy block on a New IDB device
	plan := IDBRepairPlan(raw)
	rep, err := Run(context.Background(), plan, &memSource{data: raw}, conn, repairOptions(raw))
	if err == nil {
		t.Fatal("repair accepted a non-RKNS block")
	}
	if rep.Error == nil || rep.Error.Code != ErrSignature {
		t.Fatalf("error code = %+v, want %s (%v)", rep.Error, CodeName(ErrSignature), err)
	}
	got, _ := conn.FlashAt(IDBDefaultLBA, 4)
	if !bytes.Equal(got, []byte{0xb7, 0x09, 0xb8, 0x1d}) {
		t.Fatalf("refused repair still changed LBA 64: %x", got)
	}
}

func TestIDBRepairKeepsAValidExistingIDBByDefault(t *testing.T) {
	existing := rawIDBBlock(16)
	conn := NewSimConnector(SimConfig{FlashSectors: 0x400, BCDUSB: 0x0201, IDB: existing})
	raw := rawIDBBlock(16)
	// Different payload so an overwrite would be visible, but still RKNS.
	for i := 8; i < len(raw); i++ {
		raw[i] ^= 0xFF
	}
	opts := repairOptions(raw)
	opts.RewriteIDB = false
	rep, err := Run(context.Background(), IDBRepairPlan(raw), &memSource{data: raw}, conn, opts)
	if err != nil {
		t.Fatalf("repair run: %v", err)
	}
	if rep.IDB == nil || rep.IDB.Overwritten {
		t.Fatalf("IDB report = %+v, want kept", rep.IDB)
	}
	got, _ := conn.FlashAt(IDBDefaultLBA, len(existing))
	if !bytes.Equal(got, existing) {
		t.Fatal("a valid device IDB was overwritten without an explicit rewrite")
	}
}

func TestIDBRepairRefusesMaskrom(t *testing.T) {
	conn, raw := repairSim(t, SimConfig{Mode: rockusb.ModeMaskrom, BCDUSB: 0x0200})
	rep, err := Run(context.Background(), IDBRepairPlan(raw), &memSource{data: raw}, conn, repairOptions(raw))
	if err == nil {
		t.Fatal("repair ran against a MASKROM device")
	}
	if rep.Error == nil || rep.Error.Code != rockusb.ErrDeviceNotSupport {
		t.Fatalf("error code = %+v, want %s (%v)", rep.Error, CodeName(rockusb.ErrDeviceNotSupport), err)
	}
	got, _ := conn.FlashAt(IDBDefaultLBA, 4)
	if !bytes.Equal(got, []byte{0xb7, 0x09, 0xb8, 0x1d}) {
		t.Fatalf("MASKROM repair changed LBA 64: %x", got)
	}
}
