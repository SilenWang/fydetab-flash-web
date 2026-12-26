package uf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

func intPtr(v int) *int       { return &v }
func u32Ptr(v uint32) *uint32 { return &v }

func TestEncodeCommandCBWWriteLBA(t *testing.T) {
	cbw, err := EncodeCommandCBW(0x52534B01, OpWriteLBA, 0x1234, 128, 128*SectorSize, methodImage)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if len(cbw) != rockusb.CBWLength {
		t.Fatalf("CBW is %d bytes, want %d", len(cbw), rockusb.CBWLength)
	}
	le := binary.LittleEndian
	if got := le.Uint32(cbw[0:4]); got != rockusb.CBWSignature {
		t.Fatalf("signature = 0x%08X", got)
	}
	if got := le.Uint32(cbw[4:8]); got != 0x52534B01 {
		t.Fatalf("tag = 0x%08X", got)
	}
	if got := le.Uint32(cbw[8:12]); got != 128*SectorSize {
		t.Fatalf("transfer length = %d", got)
	}
	if cbw[12] != 0x00 { // DIRECTION_OUT
		t.Fatalf("flags = 0x%02X, want 0x00 (host to device)", cbw[12])
	}
	if cbw[13] != 0 {
		t.Fatalf("LUN = %d", cbw[13])
	}
	if cbw[14] != 0x0a { // WRITE_LBA is a 10-byte CDB
		t.Fatalf("cbwcb length = 0x%02X, want 0x0a", cbw[14])
	}
	if cbw[15] != byte(OpWriteLBA) {
		t.Fatalf("opcode = 0x%02X", cbw[15])
	}
	if cbw[16] != methodImage {
		t.Fatalf("subcode = 0x%02X, want RWMETHOD_IMAGE", cbw[16])
	}
	if got := binary.BigEndian.Uint32(cbw[17:21]); got != 0x1234 {
		t.Fatalf("address = 0x%x", got)
	}
	if got := binary.BigEndian.Uint16(cbw[22:24]); got != 128 {
		t.Fatalf("usLength = %d", got)
	}
}

func TestEncodeCommandCBWEraseAndReset(t *testing.T) {
	le := binary.LittleEndian

	erase, err := EncodeCommandCBW(7, OpEraseLBA, 0x2000, 16, 0, methodImage)
	if err != nil {
		t.Fatalf("encode erase: %v", err)
	}
	if le.Uint32(erase[8:12]) != 0 {
		t.Fatalf("ERASE_LBA transfer length = %d, want 0 (no data stage)", le.Uint32(erase[8:12]))
	}
	if erase[14] != 0x0a || erase[15] != byte(OpEraseLBA) {
		t.Fatalf("erase cbwcb length/opcode = 0x%02X/0x%02X", erase[14], erase[15])
	}
	if binary.BigEndian.Uint32(erase[17:21]) != 0x2000 || binary.BigEndian.Uint16(erase[22:24]) != 16 {
		t.Fatalf("erase address/length = 0x%x/%d", binary.BigEndian.Uint32(erase[17:21]), binary.BigEndian.Uint16(erase[22:24]))
	}

	reset, err := EncodeCommandCBW(8, OpDeviceReset, 0, 0, 0, ResetSubcodeNone)
	if err != nil {
		t.Fatalf("encode reset: %v", err)
	}
	if reset[14] != 0x06 || reset[15] != byte(OpDeviceReset) || reset[16] != ResetSubcodeNone {
		t.Fatalf("reset cbwcb length/opcode/subcode = 0x%02X/0x%02X/0x%02X", reset[14], reset[15], reset[16])
	}
}

func TestEncodeCommandCBWRejectsBadShapes(t *testing.T) {
	cases := []struct {
		name string
		op   Op
		lba  uint32
		sec  uint16
		len  uint32
	}{
		{"write with no sectors", OpWriteLBA, 0, 0, 0},
		{"write length mismatch", OpWriteLBA, 0, 2, 1000},
		{"write above the 128-sector transfer limit", OpWriteLBA, 0, MaxTransferSectors + 1, (MaxTransferSectors + 1) * SectorSize},
		{"erase with no sectors", OpEraseLBA, 0, 0, 0},
		{"erase above the 32768-sector limit", OpEraseLBA, 0, MaxEraseSectors + 1, 0},
		{"reset with an address", OpDeviceReset, 1, 0, 0},
		{"unknown write-path opcode", Op(0x05), 0, 1, 512},
	}
	for _, c := range cases {
		if _, err := EncodeCommandCBW(1, c.op, c.lba, c.sec, c.len, 0); err == nil {
			t.Fatalf("%s: expected an error", c.name)
		}
	}
}

func TestWriteLBAsSplitsIntoUpstreamTransfers(t *testing.T) {
	data := bytes.Repeat([]byte{0xA5}, (MaxTransferSectors+1)*SectorSize)
	lba := uint32(0x40)

	frames := []Frame{
		{Kind: FrameCBW, Op: intPtr(int(OpWriteLBA)), LBA: u32Ptr(lba), Sectors: intPtr(MaxTransferSectors)},
		{Kind: FrameWriteData, Length: intPtr(MaxTransferSectors * SectorSize)},
		{Kind: FrameCSW},
		{Kind: FrameCBW, Op: intPtr(int(OpWriteLBA)), LBA: u32Ptr(lba + MaxTransferSectors), Sectors: intPtr(1)},
		{Kind: FrameWriteData, Length: intPtr(SectorSize)},
		{Kind: FrameCSW},
	}
	rt := NewReplayTransport(frames)
	w := newWriter(rt, simLink(rockusb.ModeLoader), testOptions(), &tracer{})
	if err := w.WriteLBAs(context.Background(), lba, data); err != nil {
		t.Fatalf("WriteLBAs: %v", err)
	}
	if !rt.Done() {
		t.Fatalf("%d recorded frames were not consumed", rt.Remaining())
	}
	if err := rt.Err(); err != nil {
		t.Fatalf("replay: %v", err)
	}
}

func TestEraseLBAsSplitsLikeErasePartition(t *testing.T) {
	frames := []Frame{
		{Kind: FrameCBW, Op: intPtr(int(OpEraseLBA)), LBA: u32Ptr(0), Sectors: intPtr(MaxEraseSectors)},
		{Kind: FrameCSW},
		{Kind: FrameCBW, Op: intPtr(int(OpEraseLBA)), LBA: u32Ptr(MaxEraseSectors), Sectors: intPtr(1000)},
		{Kind: FrameCSW},
	}
	rt := NewReplayTransport(frames)
	w := newWriter(rt, simLink(rockusb.ModeLoader), testOptions(), &tracer{})
	if err := w.EraseLBAs(context.Background(), 0, MaxEraseSectors+1000); err != nil {
		t.Fatalf("EraseLBAs: %v", err)
	}
	if !rt.Done() {
		t.Fatalf("%d recorded frames were not consumed", rt.Remaining())
	}
}

func TestWriteRejectsUnalignedAndOutOfRange(t *testing.T) {
	w := newWriter(NewReplayTransport(nil), simLink(rockusb.ModeLoader), testOptions(), &tracer{})
	if err := w.WriteLBAs(context.Background(), 0, make([]byte, 100)); err == nil {
		t.Fatal("expected an error for a 100-byte write")
	}
	if err := w.WriteLBAs(context.Background(), MaxLBA, make([]byte, 2*SectorSize)); err == nil {
		t.Fatal("expected an error for a write past the 32-bit LBA space")
	}
	if err := w.EraseLBAs(context.Background(), MaxLBA, 2); err == nil {
		t.Fatal("expected an error for an erase past the 32-bit LBA space")
	}
}

func TestWriteRetriesTimeoutsOnly(t *testing.T) {
	lba := uint32(0x40)
	sim := newSimulator(SimConfig{
		FlashSectors: 0x1000,
		Faults:       []SimFault{{Kind: SimTimeout, LBA: &lba, Times: 1}},
	}, rockusb.ModeLoader, nil)
	opts := testOptions()
	opts.Retries = 1
	var attempts []int
	opts.Trace = func(tr rockusb.Transfer) {
		if tr.Stage == "data" {
			attempts = append(attempts, tr.Attempt)
		}
	}
	w := newWriter(sim, sim.link, opts, &tracer{fn: opts.Trace})
	if err := w.WriteLBAs(context.Background(), lba, bytes.Repeat([]byte{0x11}, SectorSize)); err != nil {
		t.Fatalf("WriteLBAs after a retried timeout: %v", err)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Fatalf("data transfer attempts = %v, want [1 2]", attempts)
	}
	if len(sim.Writes()) != 1 {
		t.Fatalf("writes applied = %d, want 1 (the timed-out attempt must not apply)", len(sim.Writes()))
	}
}

func TestWriteDoesNotRetryCSWFailure(t *testing.T) {
	lba := uint32(0x80)
	sim := newSimulator(SimConfig{
		FlashSectors: 0x1000,
		Faults:       []SimFault{{Kind: SimFailed, LBA: &lba, Times: -1}},
	}, rockusb.ModeLoader, nil)
	opts := testOptions()
	opts.Retries = 3
	dataAttempts := 0
	opts.Trace = func(tr rockusb.Transfer) {
		if tr.Stage == "data" {
			dataAttempts++
		}
	}
	w := newWriter(sim, sim.link, opts, &tracer{fn: opts.Trace})
	err := w.WriteLBAs(context.Background(), lba, bytes.Repeat([]byte{0x22}, SectorSize))
	if err == nil {
		t.Fatal("a CSW failure must not be reported as success")
	}
	if code := CodeOf(err); code != rockusb.ErrFailed {
		t.Fatalf("error code = %s, want ERR_FAILED", CodeName(code))
	}
	if dataAttempts != 1 {
		t.Fatalf("data attempts = %d, want 1: a failed CSW is a definitive answer", dataAttempts)
	}
	var werr *Error
	if !asError(err, &werr) {
		t.Fatalf("error is %T, want *uf.Error", err)
	}
	if werr.LBA != lba || werr.Stage != "csw" {
		t.Fatalf("error context = %+v", werr)
	}
}

func TestWriteCancellationStopsBeforeSending(t *testing.T) {
	w := newWriter(NewReplayTransport(nil), simLink(rockusb.ModeLoader), testOptions(), &tracer{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := w.WriteLBAs(ctx, 0x40, make([]byte, SectorSize))
	if code := CodeOf(err); code != ErrCancelled {
		t.Fatalf("error code = %s, want ERR_CANCELLED (%v)", CodeName(code), err)
	}
}

func asError(err error, target **Error) bool {
	for err != nil {
		if e, ok := err.(*Error); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// SIL-515: READ_LBA on the write path uses the same big-endian address/length
// and 10-byte CBWCB as WRITE_LBA; otherwise the loader returns phase error and
// zero data, which made the IDB probe look empty and the readback fail.
func TestEncodeCommandCBWReadLBAWireFormat(t *testing.T) {
	cbw, err := EncodeCommandCBW(0x0A0B0C0D, OpReadLBA, 64, 8, 8*SectorSize, methodImage)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if cbw[12] != 0x80 {
		t.Fatalf("flags = 0x%02X, want 0x80 (device to host)", cbw[12])
	}
	if cbw[14] != 0x0a || cbw[15] != byte(OpReadLBA) {
		t.Fatalf("cbwcb length/opcode = 0x%02X/0x%02X", cbw[14], cbw[15])
	}
	if got := binary.BigEndian.Uint32(cbw[17:21]); got != 64 {
		t.Fatalf("dwAddress = 0x%x, want 0x40", got)
	}
	if got := binary.BigEndian.Uint16(cbw[22:24]); got != 8 {
		t.Fatalf("usLength = %d, want 8", got)
	}
	if got := binary.LittleEndian.Uint32(cbw[8:12]); got != 8*SectorSize {
		t.Fatalf("transfer length = %d, want %d", got, 8*SectorSize)
	}
}

// --- per-writer transfer limit and WRITE_LBA probe -------------------------

func TestEncodeCommandCBWPerWriterLimitKeepsDefault(t *testing.T) {
	for _, op := range []Op{OpReadLBA, OpWriteLBA} {
		if _, err := EncodeCommandCBW(1, op, 0, MaxTransferSectors+1, (MaxTransferSectors+1)*SectorSize, methodImage); err == nil {
			t.Fatalf("%s: EncodeCommandCBW must keep the default %d-sector cap", op.Name(), MaxTransferSectors)
		}
		if _, err := EncodeCommandCBW(1, op, 0, MaxTransferSectors, MaxTransferSectors*SectorSize, methodImage); err != nil {
			t.Fatalf("%s: default-size CBW: %v", op.Name(), err)
		}
		if _, err := encodeCommandCBW(1, op, 0, 256, 256*SectorSize, methodImage, 256); err != nil {
			t.Fatalf("%s: raised-limit 256-sector CBW: %v", op.Name(), err)
		}
		if _, err := encodeCommandCBW(1, op, 0, 257, 257*SectorSize, methodImage, 256); err == nil {
			t.Fatalf("%s: a 257-sector CBW must still exceed a 256-sector limit", op.Name())
		}
		if _, err := encodeCommandCBW(1, op, 0, MaxCBWTransferSectors, MaxCBWTransferSectors*SectorSize, methodImage, MaxCBWTransferSectors); err != nil {
			t.Fatalf("%s: largest protocol CBW: %v", op.Name(), err)
		}
	}
}

func TestTransferSectorOptionsNormalizeAndEnv(t *testing.T) {
	t.Setenv(EnvProbeTransferLimit, "")
	t.Setenv(EnvProbeLBA, "")

	opts, warnings := Options{}.normalize()
	if opts.TransferSectors != MaxTransferSectors || len(warnings) != 0 {
		t.Fatalf("default transfer sectors = %d warnings=%v, want %d and no warnings",
			opts.TransferSectors, warnings, MaxTransferSectors)
	}
	if opts.ProbeTransferLimit || opts.ProbeLBA != 0 {
		t.Fatalf("default probe options = %+v, want disabled", opts)
	}

	opts, warnings = Options{TransferSectors: MaxCBWTransferSectors + 1}.normalize()
	if opts.TransferSectors != MaxCBWTransferSectors || len(warnings) == 0 {
		t.Fatalf("oversized transfer limit normalized to %d warnings=%v, want clamped to %d with a warning",
			opts.TransferSectors, warnings, MaxCBWTransferSectors)
	}
	if look := newWriter(NewReplayTransport(nil), simLink(rockusb.ModeLoader), opts, &tracer{}); look.limitSectors() != MaxCBWTransferSectors {
		t.Fatalf("writer limit = %d, want clamped protocol ceiling %d", look.limitSectors(), MaxCBWTransferSectors)
	}

	t.Setenv(EnvProbeTransferLimit, "true")
	t.Setenv(EnvProbeLBA, "0x200")
	opts, warnings = Options{}.normalize()
	if !opts.ProbeTransferLimit || opts.ProbeLBA != 0x200 || len(warnings) != 0 {
		t.Fatalf("env probe options = %+v warnings=%v, want enabled at LBA 0x200", opts, warnings)
	}
}

func TestTransferLimitCanBeRaisedPerWriter(t *testing.T) {
	const lba = uint32(0x100)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	opts := testOptions()
	opts.TransferSectors = 256
	w := newWriter(sim, sim.link, opts, &tracer{})

	data := bytes.Repeat([]byte{0x3C}, 257*SectorSize)
	if err := w.WriteLBAs(context.Background(), lba, data); err != nil {
		t.Fatalf("WriteLBAs: %v", err)
	}
	writes := sim.Writes()
	if len(writes) != 2 || writes[0].Sectors != 256 || writes[1].Sectors != 1 {
		t.Fatalf("writes = %+v, want 256+1 sectors", writes)
	}

	got, err := w.ReadLBAs(context.Background(), lba, 300)
	if err != nil {
		t.Fatalf("ReadLBAs: %v", err)
	}
	if len(got) != 300*SectorSize {
		t.Fatalf("read %d bytes, want %d", len(got), 300*SectorSize)
	}
	if !bytes.Equal(got[:len(data)], data) {
		t.Fatal("readback of the raised-limit write differs")
	}
}

// transferLimitTransport rejects READ_LBA/WRITE_LBA CBWs larger than maxSectors
// before they reach the simulator, modelling a device that accepts only up to a
// certain transfer size.
type transferLimitTransport struct {
	inner      rockusb.Transport
	maxSectors int
}

func (t *transferLimitTransport) ControlOut(requestType, request, value, index uint16, data []byte) (int, error) {
	return t.inner.ControlOut(requestType, request, value, index, data)
}

func (t *transferLimitTransport) BulkOut(endpoint uint8, data []byte) (int, error) {
	if len(data) == rockusb.CBWLength && binary.LittleEndian.Uint32(data[0:4]) == rockusb.CBWSignature {
		op := Op(data[15])
		sectors := int(binary.BigEndian.Uint16(data[22:24]))
		if (op == OpReadLBA || op == OpWriteLBA) && sectors > t.maxSectors {
			return 0, fmt.Errorf("fake device rejects %s of %d sectors (max %d)", op.Name(), sectors, t.maxSectors)
		}
	}
	return t.inner.BulkOut(endpoint, data)
}

func (t *transferLimitTransport) BulkIn(endpoint uint8, length int) ([]byte, error) {
	return t.inner.BulkIn(endpoint, length)
}

func (t *transferLimitTransport) Reset() error { return t.inner.Reset() }

func TestProbeTransferLimitAdoptsLargestSupported(t *testing.T) {
	const probeLBA = uint32(0x100)
	for _, tc := range []struct {
		name       string
		maxSectors int
		want       int
	}{
		{"accepts 1024", 1024, 1024},
		{"accepts up to 512", 512, 512},
		{"accepts up to 256", 256, 256},
		{"accepts only 128", 128, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
			tr := &transferLimitTransport{inner: sim, maxSectors: tc.maxSectors}
			w := newWriter(tr, sim.link, testOptions(), &tracer{})
			selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if selected != tc.want || w.limitSectors() != tc.want {
				t.Fatalf("selected=%d writer limit=%d, want %d (attempts %+v)", selected, w.limitSectors(), tc.want, attempts)
			}
			wantFallback := tc.want == MaxTransferSectors
			if got := selected == MaxTransferSectors; got != wantFallback {
				t.Fatalf("fallback=%t, want %t (attempts %+v)", got, wantFallback, attempts)
			}
			if len(attempts) == 0 {
				t.Fatal("probe made no attempts")
			}
			if tc.want > MaxTransferSectors {
				if last := attempts[len(attempts)-1]; last.Sectors != tc.want || !last.OK {
					t.Fatalf("last attempt = %+v, want accepted %d", last, tc.want)
				}
			} else {
				for _, att := range attempts {
					if att.OK {
						t.Fatalf("attempt %+v unexpectedly accepted on a 128-sector-only device", att)
					}
				}
			}

			// The accepted limit must drive subsequent ordinary writes.
			const followLBA = uint32(0x1000)
			if err := w.WriteLBAs(context.Background(), followLBA, bytes.Repeat([]byte{0x44}, 2*tc.want*SectorSize)); err != nil {
				t.Fatalf("follow-up write: %v", err)
			}
			var follow []SimWrite
			for _, wr := range sim.Writes() {
				if wr.LBA >= followLBA {
					follow = append(follow, wr)
				}
			}
			if len(follow) != 2 || follow[0].Sectors != tc.want || follow[1].Sectors != tc.want {
				t.Fatalf("follow-up writes = %+v, want two chunks of %d sectors", follow, tc.want)
			}
		})
	}
}

func TestProbeTransferLimitCSWRejectFallsBackTo128(t *testing.T) {
	const probeLBA = uint32(0x100)
	opWrite := OpWriteLBA
	sim := newSimulator(SimConfig{
		FlashSectors: 0x4000,
		Faults:       []SimFault{{Kind: SimFailed, LBA: u32Ptr(probeLBA), Op: &opWrite, Times: -1}},
	}, rockusb.ModeLoader, nil)
	w := newWriter(sim, sim.link, testOptions(), &tracer{})

	selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if selected != MaxTransferSectors || w.limitSectors() != MaxTransferSectors {
		t.Fatalf("selected=%d writer limit=%d, want fallback %d", selected, w.limitSectors(), MaxTransferSectors)
	}
	if len(attempts) != 3 {
		t.Fatalf("attempts = %+v, want 1024/512/256 all rejected", attempts)
	}
	for _, att := range attempts {
		if att.OK || att.Detail == "" {
			t.Fatalf("attempt %+v should carry a rejection detail", att)
		}
	}

	// A rejected probe must not poison the writer for later normal writes.
	const followLBA = uint32(0x1000)
	if err := w.WriteLBAs(context.Background(), followLBA, bytes.Repeat([]byte{0x55}, 256*SectorSize)); err != nil {
		t.Fatalf("follow-up write after failed probe: %v", err)
	}
	var follow []SimWrite
	for _, wr := range sim.Writes() {
		if wr.LBA >= followLBA {
			follow = append(follow, wr)
		}
	}
	if len(follow) != 2 || follow[0].Sectors != MaxTransferSectors || follow[1].Sectors != MaxTransferSectors {
		t.Fatalf("follow-up writes = %+v, want two %d-sector chunks", follow, MaxTransferSectors)
	}
}

func TestProbeTransferLimitPersistentMismatchTriesSmallerThenFallsBack(t *testing.T) {
	const probeLBA = uint32(0x100)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	tr := &alwaysCorruptReads{inner: sim, lba: probeLBA}
	w := newWriter(tr, sim.link, testOptions(), &tracer{})

	selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if selected != MaxTransferSectors || w.limitSectors() != MaxTransferSectors {
		t.Fatalf("selected=%d writer limit=%d, want fallback %d", selected, w.limitSectors(), MaxTransferSectors)
	}
	// A persistent mismatch no longer gives up after 1024: 512 and 256 are
	// tried too, each after a confirm re-read and a rewrite+read.
	if len(attempts) != 3 {
		t.Fatalf("attempts = %+v, want 1024/512/256 all rejected", attempts)
	}
	wantSectors := []int{1024, 512, 256}
	for i, att := range attempts {
		if att.Sectors != wantSectors[i] || att.OK {
			t.Fatalf("attempt %d = %+v, want rejected %d", i, att, wantSectors[i])
		}
		for _, marker := range []string{"首个不一致偏移", "sha256 want=", "got=", "复读"} {
			if !strings.Contains(att.Detail, marker) {
				t.Errorf("attempt %d detail missing %q: %q", i, marker, att.Detail)
			}
		}
	}

	const followLBA = uint32(0x1000)
	if err := w.WriteLBAs(context.Background(), followLBA, bytes.Repeat([]byte{0x66}, 256*SectorSize)); err != nil {
		t.Fatalf("follow-up write after read-back mismatch: %v", err)
	}
	var follow []SimWrite
	for _, wr := range sim.Writes() {
		if wr.LBA >= followLBA {
			follow = append(follow, wr)
		}
	}
	if len(follow) != 2 || follow[0].Sectors != MaxTransferSectors || follow[1].Sectors != MaxTransferSectors {
		t.Fatalf("follow-up writes = %+v, want two %d-sector chunks", follow, MaxTransferSectors)
	}
}

func TestProbeTransferLimitMismatchFixedByReread(t *testing.T) {
	const probeLBA = uint32(0x100)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	// One stale read only: the re-read returns the pattern.
	tr := &flakyCorruptReads{inner: sim, lba: probeLBA, left: 1}
	w := newWriter(tr, sim.link, testOptions(), &tracer{})

	selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if selected != probeMaxTransferSectors || w.limitSectors() != probeMaxTransferSectors {
		t.Fatalf("selected=%d limit=%d, want 1024", selected, w.limitSectors())
	}
	if len(attempts) != 1 || !attempts[0].OK {
		t.Fatalf("attempts = %+v, want one accepted 1024", attempts)
	}
	if !strings.Contains(attempts[0].Detail, "复读一致") || !strings.Contains(attempts[0].Detail, "首个不一致偏移") {
		t.Fatalf("detail should record the first mismatch and the confirming re-read: %q", attempts[0].Detail)
	}
}

func TestProbeTransferLimitMismatchFixedByRewrite(t *testing.T) {
	const probeLBA = uint32(0x100)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	// First read and the confirm re-read are both stale; rewriting the pattern
	// and reading once more matches.
	tr := &flakyCorruptReads{inner: sim, lba: probeLBA, left: 2}
	w := newWriter(tr, sim.link, testOptions(), &tracer{})

	selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if selected != probeMaxTransferSectors {
		t.Fatalf("selected=%d, want 1024 (attempts %+v)", selected, attempts)
	}
	if len(attempts) != 1 || !attempts[0].OK || !strings.Contains(attempts[0].Detail, "重写后读回一致") {
		t.Fatalf("attempts = %+v, want one accepted 1024 after a confirming rewrite", attempts)
	}
}

func TestProbeTransferLimitOutsideReadWindowAcceptsOnCSW(t *testing.T) {
	// The real incident: the probe LBA sits above the loader's 32 MiB
	// READ_LBA window, where the device returns the erase fill even though the
	// write landed (SIL-515). That must adopt the size on CSW with a warning,
	// not fail the probe as a data mismatch.
	const probeLBA = uint32(0x1000)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	tr := &eraseFillBeyond{inner: sim, limit: 0x800}
	opts := testOptions()
	opts.ReadLimitSectors = 0x800
	w := newWriter(tr, sim.link, opts, &tracer{})

	selected, attempts, err := w.probeTransferLimit(context.Background(), probeLBA, nil)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if selected != probeMaxTransferSectors || w.limitSectors() != probeMaxTransferSectors {
		t.Fatalf("selected=%d limit=%d, want 1024 adopted on CSW only (attempts %+v)", selected, w.limitSectors(), attempts)
	}
	if len(attempts) != 1 || !attempts[0].OK {
		t.Fatalf("attempts = %+v, want one accepted 1024", attempts)
	}
	for _, marker := range []string{"READ_LBA 窗口", "只按 CSW", "首个不一致偏移", "sha256"} {
		if !strings.Contains(attempts[0].Detail, marker) {
			t.Errorf("detail missing %q: %q", marker, attempts[0].Detail)
		}
	}
}

func TestRunProbeOutsideReadWindowWarnsUnverified(t *testing.T) {
	// A plan whose only item big enough sits above the read window: the probe
	// adopts 1024 on CSW, and the report carries a warning that no read-back
	// verification happened (the log must not claim one).
	payload := bytes.Repeat([]byte{0xA5}, 1024*SectorSize)
	const lba = uint32(0x1000)
	plan := &Plan{
		Chip:        "RK3588",
		Items:       []Item{{Name: "payload", FileOffset: 0, Size: int64(len(payload)), PaddedSize: int64(len(payload)), TargetLBA: lba}},
		DiskSectors: 0x4000,
		DiskKnown:   true,
	}
	sim := newSimulator(SimConfig{Chip: "3588", FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	tr := &eraseFillBeyond{inner: sim, limit: 0x800}
	inner := wrappedSimConnector{sim: sim}
	conn := &transportOverrideConnector{inner: inner, wrap: func(t rockusb.Transport) rockusb.Transport {
		tr.inner = t
		return tr
	}}
	opts := testOptions()
	opts.ProbeTransferLimit = true
	opts.ProbeLBA = lba
	opts.ReadLimitSectors = 0x800
	var events []Event
	opts.Event = func(ev Event) { events = append(events, ev) }

	rep, err := Run(context.Background(), plan, &memSource{data: payload}, conn, opts)
	if err != nil {
		t.Fatalf("run: %v (report %+v)", err, rep)
	}
	if rep.TransferLimit == nil || rep.TransferLimit.SelectedSectors != probeMaxTransferSectors || rep.TransferLimit.Fallback {
		t.Fatalf("transferLimit = %+v, want 1024 on CSW only", rep.TransferLimit)
	}
	foundWarning := false
	for _, w := range rep.Warnings {
		if strings.Contains(w, "只按 CSW") && strings.Contains(w, "READ_LBA 窗口") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("warnings = %v, want the unverified-probe warning", rep.Warnings)
	}
	warnEvents := 0
	for _, ev := range events {
		if ev.Level == "warn" && strings.Contains(ev.Message, "只按 CSW") {
			warnEvents++
		}
	}
	if warnEvents == 0 {
		t.Fatalf("no warn event about the unverified probe: %+v", events)
	}
}

func TestDescribeMismatchNamesOffsetAndHashes(t *testing.T) {
	want := probePattern(1) // 512 bytes
	got := append([]byte(nil), want...)
	got[300] ^= 0xFF
	d := describeMismatch(want, got)
	if !strings.Contains(d, "首个不一致偏移 0x12c") {
		t.Errorf("detail should name the first differing offset: %q", d)
	}
	wantSum := sha256.Sum256(want)
	gotSum := sha256.Sum256(got)
	if !strings.Contains(d, hex.EncodeToString(wantSum[:])) || !strings.Contains(d, hex.EncodeToString(gotSum[:])) {
		t.Errorf("detail should carry both sha256 sums: %q", d)
	}
	if !strings.Contains(d, fmt.Sprintf("want %d B 字节 0x%02x", len(want), want[300])) ||
		!strings.Contains(d, fmt.Sprintf("got %d B 字节 0x%02x", len(got), got[300])) {
		t.Errorf("detail should name the differing bytes (0x%02x vs 0x%02x): %q", want[300], got[300], d)
	}
	if got := describeMismatch(want, want); got != "内容一致" {
		t.Errorf("equal slices => %q, want 内容一致", got)
	}
	short := describeMismatch(want, want[:64])
	if !strings.Contains(short, "首个不一致偏移 0x40") || !strings.Contains(short, "got 64 B") {
		t.Errorf("a short read should report the length difference at 0x40: %q", short)
	}
}

func TestWriteRetriesTransientTransferErrorOnce(t *testing.T) {
	lba := uint32(0x40)
	sim := newSimulator(SimConfig{FlashSectors: 0x1000}, rockusb.ModeLoader, nil)
	tr := &flakyWriteTransfer{
		inner: sim,
		err:   errors.New("Failed to execute 'transferIn' on 'USBDevice': A transfer error has occurred."),
		left:  1,
	}
	opts := testOptions()
	opts.Retries = 1
	var attempts []int
	opts.Trace = func(tr rockusb.Transfer) {
		if tr.Stage == "data" {
			attempts = append(attempts, tr.Attempt)
		}
	}
	w := newWriter(tr, sim.link, opts, &tracer{fn: opts.Trace})
	if err := w.WriteLBAs(context.Background(), lba, bytes.Repeat([]byte{0x11}, SectorSize)); err != nil {
		t.Fatalf("WriteLBAs after a transient transfer error: %v", err)
	}
	if !reflect.DeepEqual(attempts, []int{1, 2}) {
		t.Fatalf("data transfer attempts = %v, want [1 2]", attempts)
	}
}

func TestWriteDoesNotRetryStall(t *testing.T) {
	lba := uint32(0x40)
	sim := newSimulator(SimConfig{FlashSectors: 0x1000}, rockusb.ModeLoader, nil)
	tr := &flakyWriteTransfer{inner: sim, err: errors.New("bulk OUT endpoint 2: stall"), left: 1}
	opts := testOptions()
	opts.Retries = 3
	attempts := 0
	opts.Trace = func(t rockusb.Transfer) {
		if t.Stage == "data" {
			attempts++
		}
	}
	w := newWriter(tr, sim.link, opts, &tracer{fn: opts.Trace})
	if err := w.WriteLBAs(context.Background(), lba, bytes.Repeat([]byte{0x22}, SectorSize)); err == nil {
		t.Fatal("a stalled exchange must not be retried into success")
	}
	if attempts != 1 {
		t.Fatalf("data attempts = %d, want 1: a STALL is a definite answer", attempts)
	}
}

// --- transports used by the probe / retry tests -----------------------------

// alwaysCorruptReads flips the first byte of every data read of lba.
type alwaysCorruptReads struct {
	inner rockusb.Transport
	lba   uint32
	armed bool
}

func (c *alwaysCorruptReads) ControlOut(requestType, request, value, index uint16, data []byte) (int, error) {
	return c.inner.ControlOut(requestType, request, value, index, data)
}

func (c *alwaysCorruptReads) BulkOut(endpoint uint8, data []byte) (int, error) {
	if len(data) == rockusb.CBWLength && binary.LittleEndian.Uint32(data[0:4]) == rockusb.CBWSignature {
		c.armed = Op(data[15]) == OpReadLBA && binary.BigEndian.Uint32(data[17:21]) == c.lba
	}
	return c.inner.BulkOut(endpoint, data)
}

func (c *alwaysCorruptReads) BulkIn(endpoint uint8, length int) ([]byte, error) {
	b, err := c.inner.BulkIn(endpoint, length)
	if err == nil && c.armed && length != rockusb.CSWLength && len(b) > 0 {
		b[0] ^= 0xFF
		c.armed = false
	}
	return b, err
}

func (c *alwaysCorruptReads) Reset() error { return c.inner.Reset() }

// flakyCorruptReads corrupts the next `left` data reads of lba.
type flakyCorruptReads struct {
	inner rockusb.Transport
	lba   uint32
	left  int
	armed bool
}

func (c *flakyCorruptReads) ControlOut(requestType, request, value, index uint16, data []byte) (int, error) {
	return c.inner.ControlOut(requestType, request, value, index, data)
}

func (c *flakyCorruptReads) BulkOut(endpoint uint8, data []byte) (int, error) {
	if len(data) == rockusb.CBWLength && binary.LittleEndian.Uint32(data[0:4]) == rockusb.CBWSignature {
		c.armed = Op(data[15]) == OpReadLBA && binary.BigEndian.Uint32(data[17:21]) == c.lba
	}
	return c.inner.BulkOut(endpoint, data)
}

func (c *flakyCorruptReads) BulkIn(endpoint uint8, length int) ([]byte, error) {
	b, err := c.inner.BulkIn(endpoint, length)
	if err == nil && c.armed && c.left > 0 && length != rockusb.CSWLength && len(b) > 0 {
		b = append([]byte(nil), b...)
		b[0] ^= 0xFF
		c.left--
		c.armed = false
	}
	return b, err
}

func (c *flakyCorruptReads) Reset() error { return c.inner.Reset() }

// eraseFillBeyond answers READ_LBA at or above limit with the erase fill
// (0xCC), which is what the Fydetab Duo loader does outside its 32 MiB
// READ_LBA window (SIL-515).
type eraseFillBeyond struct {
	inner  rockusb.Transport
	limit  uint32
	armed  bool
	length int
}

func (e *eraseFillBeyond) ControlOut(requestType, request, value, index uint16, data []byte) (int, error) {
	return e.inner.ControlOut(requestType, request, value, index, data)
}

func (e *eraseFillBeyond) BulkOut(endpoint uint8, data []byte) (int, error) {
	if len(data) == rockusb.CBWLength && binary.LittleEndian.Uint32(data[0:4]) == rockusb.CBWSignature {
		e.armed = Op(data[15]) == OpReadLBA && binary.BigEndian.Uint32(data[17:21]) >= e.limit
	}
	return e.inner.BulkOut(endpoint, data)
}

func (e *eraseFillBeyond) BulkIn(endpoint uint8, length int) ([]byte, error) {
	b, err := e.inner.BulkIn(endpoint, length)
	if err == nil && e.armed && length != rockusb.CSWLength && len(b) > 0 {
		for i := range b {
			b[i] = 0xCC
		}
		e.armed = false
	}
	return b, err
}

func (e *eraseFillBeyond) Reset() error { return e.inner.Reset() }

// flakyWriteTransfer fails the first `left` WRITE_LBA data-stage transfers
// with err, then lets the exchange through.
type flakyWriteTransfer struct {
	inner rockusb.Transport
	err   error
	left  int
	armed bool
}

func (f *flakyWriteTransfer) ControlOut(requestType, request, value, index uint16, data []byte) (int, error) {
	return f.inner.ControlOut(requestType, request, value, index, data)
}

func (f *flakyWriteTransfer) BulkOut(endpoint uint8, data []byte) (int, error) {
	if len(data) == rockusb.CBWLength && binary.LittleEndian.Uint32(data[0:4]) == rockusb.CBWSignature {
		f.armed = Op(data[15]) == OpWriteLBA
	} else if f.armed && f.left > 0 {
		f.left--
		f.armed = false
		return 0, f.err
	}
	return f.inner.BulkOut(endpoint, data)
}

func (f *flakyWriteTransfer) BulkIn(endpoint uint8, length int) ([]byte, error) {
	return f.inner.BulkIn(endpoint, length)
}

func (f *flakyWriteTransfer) Reset() error { return f.inner.Reset() }

// transportOverrideConnector wraps the transport an inner connector opens.
type transportOverrideConnector struct {
	inner Connector
	wrap  func(rockusb.Transport) rockusb.Transport
}

func (c *transportOverrideConnector) Open(ctx context.Context) (rockusb.Transport, rockusb.Link, error) {
	tr, link, err := c.inner.Open(ctx)
	if err != nil {
		return nil, rockusb.Link{}, err
	}
	return c.wrap(tr), link, nil
}

func (c *transportOverrideConnector) Close() error { return c.inner.Close() }

func TestProbeTransferLimitCancellationResetsLimit(t *testing.T) {
	const probeLBA = uint32(0x100)
	sim := newSimulator(SimConfig{FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	w := newWriter(sim, sim.link, testOptions(), &tracer{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	selected, attempts, err := w.probeTransferLimit(ctx, probeLBA, nil)
	if err == nil {
		t.Fatalf("probe with a cancelled context returned nil error (attempts %+v)", attempts)
	}
	if CodeOf(err) != ErrCancelled {
		t.Fatalf("probe error = %s, want ERR_CANCELLED", CodeName(CodeOf(err)))
	}
	if selected != MaxTransferSectors || w.limitSectors() != MaxTransferSectors {
		t.Fatalf("selected=%d writer limit=%d, want reset to %d", selected, w.limitSectors(), MaxTransferSectors)
	}

	const followLBA = uint32(0x1000)
	if err := w.WriteLBAs(context.Background(), followLBA, bytes.Repeat([]byte{0x77}, 256*SectorSize)); err != nil {
		t.Fatalf("follow-up write after cancelled probe: %v", err)
	}
	var follow []SimWrite
	for _, wr := range sim.Writes() {
		if wr.LBA >= followLBA {
			follow = append(follow, wr)
		}
	}
	if len(follow) != 2 || follow[0].Sectors != MaxTransferSectors || follow[1].Sectors != MaxTransferSectors {
		t.Fatalf("follow-up writes = %+v, want two %d-sector chunks", follow, MaxTransferSectors)
	}
}

func TestRunProbeAdoptsLimitThroughRunner(t *testing.T) {
	payload := bytes.Repeat([]byte{0xA5}, 1024*SectorSize)
	plan := &Plan{
		Chip:        "RK3588",
		Items:       []Item{{Name: "payload", FileOffset: 0, Size: int64(len(payload)), PaddedSize: int64(len(payload)), TargetLBA: 0x100}},
		DiskSectors: 0x4000,
		DiskKnown:   true,
	}
	sim := newSimulator(SimConfig{Chip: "3588", FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	opts := testOptions()
	opts.ProbeTransferLimit = true // ProbeLBA zero derives the first large item's target

	rep, err := Run(context.Background(), plan, &memSource{data: payload}, wrappedSimConnector{sim: sim}, opts)
	if err != nil {
		t.Fatalf("run: %v (report %+v)", err, rep)
	}
	if rep.TransferLimit == nil {
		t.Fatal("report has no transferLimit probe record")
	}
	if got := rep.TransferLimit; got.LBA != 0x100 || got.SelectedSectors != 1024 || got.Fallback {
		t.Fatalf("transferLimit = %+v, want LBA 0x100 selected 1024 without fallback", got)
	}
	if len(rep.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none for an accepted probe", rep.Warnings)
	}
	var writes []SimWrite
	for _, wr := range sim.Writes() {
		if wr.LBA == 0x100 {
			writes = append(writes, wr)
		}
	}
	if len(writes) != 2 || writes[0].Sectors != 1024 || writes[1].Sectors != 1024 {
		t.Fatalf("writes at item LBA = %+v, want probe + item each 1024 sectors", writes)
	}
	got, err := sim.FlashAt(0x100, len(payload))
	if err != nil {
		t.Fatalf("read item flash: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("item flash does not match payload after probe adoption")
	}
}

func TestRunProbeRejectsAndFallsBackWithoutBreakingWrite(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5A}, 1024*SectorSize)
	plan := &Plan{
		Chip:        "RK3588",
		Items:       []Item{{Name: "payload", FileOffset: 0, Size: int64(len(payload)), PaddedSize: int64(len(payload)), TargetLBA: 0x1000}},
		DiskSectors: 0x4000,
		DiskKnown:   true,
	}
	sim := newSimulator(SimConfig{Chip: "3588", FlashSectors: 0x4000}, rockusb.ModeLoader, nil)
	opWrite := OpWriteLBA
	// Probe LBA is separate from the item target so a permanently rejecting
	// probe LBA can prove the item still writes normally afterwards.
	sim.faults = append(sim.faults, SimFault{Kind: SimFailed, LBA: u32Ptr(0x200), Op: &opWrite, Times: -1})
	opts := testOptions()
	opts.ProbeTransferLimit = true
	opts.ProbeLBA = 0x200

	rep, err := Run(context.Background(), plan, &memSource{data: payload}, wrappedSimConnector{inner: nil, sim: sim}, opts)
	if err != nil {
		t.Fatalf("run: %v (report %+v)", err, rep)
	}
	if rep.TransferLimit == nil {
		t.Fatal("report has no transferLimit probe record")
	}
	if rep.TransferLimit.SelectedSectors != MaxTransferSectors || !rep.TransferLimit.Fallback {
		t.Fatalf("transferLimit = %+v, want fallback to %d", rep.TransferLimit, MaxTransferSectors)
	}
	foundWarning := false
	for _, w := range rep.Warnings {
		if bytes.Contains([]byte(w), []byte("回退到 128 扇区")) {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("warnings = %v, want a probe fallback warning", rep.Warnings)
	}
	var itemWrites []SimWrite
	for _, wr := range sim.Writes() {
		if wr.LBA >= 0x1000 {
			itemWrites = append(itemWrites, wr)
		}
	}
	if len(itemWrites) != len(payload)/SectorSize/MaxTransferSectors {
		t.Fatalf("item writes = %+v, want %d chunks of %d sectors",
			itemWrites, len(payload)/SectorSize/MaxTransferSectors, MaxTransferSectors)
	}
	for _, wr := range itemWrites {
		if wr.Sectors != MaxTransferSectors {
			t.Fatalf("item write chunk = %+v, want %d sectors", wr, MaxTransferSectors)
		}
	}
	got, err := sim.FlashAt(0x1000, len(payload))
	if err != nil {
		t.Fatalf("read item flash: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("item flash does not match payload after probe fallback")
	}
}

// wrappedSimConnector adapts a prebuilt simulator to the Connector interface so
// a test can inspect the same instance the runner used.
type wrappedSimConnector struct {
	inner Connector
	sim   *Simulator
}

func (c wrappedSimConnector) Open(ctx context.Context) (rockusb.Transport, rockusb.Link, error) {
	if c.inner != nil {
		return c.inner.Open(ctx)
	}
	return c.sim, c.sim.link, nil
}

func (c wrappedSimConnector) Close() error {
	if c.inner != nil {
		return c.inner.Close()
	}
	return nil
}
