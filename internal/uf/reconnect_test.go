package uf

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// scriptedConnector is the smallest Connector that can model "the old USB
// instance died and Open is called again": each Open call is answered by a
// test function, so the same-descriptor, changed-descriptor and timed-out
// cases are all plain functions.
type scriptedConnector struct {
	mu     sync.Mutex
	calls  int
	closes int
	open   func(call int) (rockusb.Transport, rockusb.Link, error)
}

func (c *scriptedConnector) Open(ctx context.Context) (rockusb.Transport, rockusb.Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, rockusb.Link{}, err
	}
	c.mu.Lock()
	call := c.calls
	c.calls++
	c.mu.Unlock()
	return c.open(call)
}

func (c *scriptedConnector) Close() error {
	c.mu.Lock()
	c.closes++
	c.mu.Unlock()
	return nil
}

func (c *scriptedConnector) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// reconnectPlan is a single 3 MiB item at LBA 0x8000 across a 32 MiB flash.
// Under the official shift=6 negotiation it becomes three 1 MiB WRITE_LBA
// exchanges, which is exactly the granularity the SIL-1473 recovery must keep.
func reconnectPlan(t *testing.T) (*Plan, *memSource, []byte) {
	t.Helper()
	const sectors = 3 * 1024 * 1024 / SectorSize // 6144 sectors = 3 MiB
	data := make([]byte, sectors*SectorSize)
	for i := range data {
		data[i] = byte((i*13 + 7) % 251)
	}
	plan := &Plan{
		Image:       "synthetic-reconnect.img",
		Chip:        "RK3588",
		Items:       []Item{{Name: "state", Partition: "state", FileOffset: 0, Size: int64(len(data)), PaddedSize: int64(len(data)), TargetLBA: 0x8000}},
		DiskSectors: 0x10000,
		DiskKnown:   true,
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	return plan, &memSource{data: data}, data
}

func reconnectSimConfig() SimConfig {
	return SimConfig{
		Chip:              "RK3588",
		FlashSectors:      0x10000,
		Mode:              rockusb.ModeLoader,
		BCDUSB:            0x0201,
		TestDeviceResidue: 0x06000000, // official 16 KiB<<6 = 2048 sectors (1 MiB)
	}
}

func newReconnectFlash(cfg SimConfig) *simFlash {
	return &simFlash{data: make([]byte, int(cfg.FlashSectors)*SectorSize)}
}

func fakeTransportClock() (func() time.Time, func(time.Duration)) {
	now := time.Unix(1700000000, 0)
	return func() time.Time { return now }, func(d time.Duration) { now = now.Add(d) }
}

func TestWriteReconnectResumesAtFailedChunkAndSkipsConfirmedChunks(t *testing.T) {
	plan, src, want := reconnectPlan(t)
	cfg := reconnectSimConfig()
	failLBA := uint32(0x8000 + 0x800) // second 1 MiB exchange
	firstCfg := cfg
	firstCfg.Faults = []SimFault{{Kind: SimDisconnect, Op: opPtr(OpWriteLBA), LBA: &failLBA, Times: 1}}
	secondCfg := cfg
	secondCfg.Faults = nil
	flash := newReconnectFlash(cfg)

	var sims []*Simulator
	conn := &scriptedConnector{open: func(call int) (rockusb.Transport, rockusb.Link, error) {
		switch call {
		case 0:
			sim := newSimulator(firstCfg, rockusb.ModeLoader, flash)
			sims = append(sims, sim)
			return sim, sim.link, nil
		case 1:
			return nil, rockusb.Link{}, fmt.Errorf("sim: device has not re-enumerated yet")
		default:
			sim := newSimulator(secondCfg, rockusb.ModeLoader, flash)
			sims = append(sims, sim)
			return sim, sim.link, nil
		}
	}}
	now, sleep := fakeTransportClock()
	opts := testOptions()
	opts.ChunkSize = 4 << 20 // one writeItem chunk; writer splits it at the negotiated 1 MiB
	opts.WriteReconnectTimeout = time.Second
	opts.WriteReconnectPoll = 100 * time.Millisecond
	opts.Now = now
	opts.Sleep = sleep

	var events []Event
	opts.Event = func(ev Event) { events = append(events, ev) }
	rep, err := Run(context.Background(), plan, src, conn, opts)
	if err != nil {
		t.Fatalf("run after transient disconnect: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if len(sims) != 2 {
		t.Fatalf("simulator instances = %d, want 2 (original + recovered LOADER)", len(sims))
	}
	if !sims[0].Dead() {
		t.Fatal("the first simulator should be dead after the injected disconnect")
	}
	// The original instance accepted only the first 1 MiB. The failed chunk
	// (0x8800) was not applied because the disconnect happened in its data
	// stage.
	if writes := sims[0].Writes(); len(writes) != 1 || writes[0].LBA != 0x8000 || writes[0].Sectors != 2048 {
		t.Fatalf("first instance writes = %+v, want one 2048-sector write at LBA 0x8000", writes)
	}
	// The recovered instance must start at the failed chunk's start LBA and
	// never resend the already-confirmed first 1 MiB.
	writes := sims[1].Writes()
	if len(writes) != 2 || writes[0].LBA != failLBA || writes[0].Sectors != 2048 || writes[1].LBA != failLBA+0x800 || writes[1].Sectors != 2048 {
		t.Fatalf("recovered instance writes = %+v, want [0x8800, 0x9000]", writes)
	}
	for _, w := range writes {
		if w.LBA < failLBA {
			t.Fatalf("recovery rewrote previously confirmed LBA 0x%x", w.LBA)
		}
	}
	got, err := flashRange(flash, 0x8000, len(want))
	if err != nil {
		t.Fatalf("read recovered flash: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("recovered flash content does not match the source item")
	}
	if rep.BytesWritten != int64(len(want)) {
		t.Fatalf("bytesWritten = %d, want %d", rep.BytesWritten, len(want))
	}
	if rep.WriteRecovery == nil || len(rep.WriteRecovery.Events) != 1 {
		t.Fatalf("writeRecovery = %+v, want one event", rep.WriteRecovery)
	}
	ev := rep.WriteRecovery.Events[0]
	if ev.Outcome != "resumed" || ev.ResumedLBA != failLBA || ev.LBA != failLBA || ev.Sectors != 2048 {
		t.Fatalf("recovery event = %+v", ev)
	}
	if ev.ConfirmedBytes != int64(0x800)*SectorSize {
		t.Fatalf("confirmedBytes = %d, want %d", ev.ConfirmedBytes, int64(0x800)*SectorSize)
	}
	if ev.ReconnectAttempts != 2 || ev.WaitedMs <= 0 {
		t.Fatalf("reconnect timing = attempts %d waited %.1f ms, want 2 attempts after one poll", ev.ReconnectAttempts, ev.WaitedMs)
	}
	found := false
	for _, e := range events {
		if e.Level == "warn" && strings.Contains(e.Message, "设备瞬断恢复") && strings.Contains(e.Message, "从失败块起始 LBA 0x8800 续写") {
			found = true
		}
	}
	if !found {
		t.Errorf("log events = %+v, want a transient-recovery warning naming LBA 0x8800", events)
	}
}

func TestWriteReconnectStopsWhenDeviceReturnsDifferentDescriptor(t *testing.T) {
	cases := []struct {
		name   string
		altCfg func(SimConfig) SimConfig
		mutate func(*Simulator)
		want   string
	}{
		{
			name: "maskrom instead of loader",
			altCfg: func(c SimConfig) SimConfig {
				c.Mode = rockusb.ModeMaskrom
				c.BCDUSB = 0x0200
				return c
			},
			want: "MASKROM",
		},
		{
			name: "adb instead of loader",
			altCfg: func(c SimConfig) SimConfig {
				c.Mode = rockusb.ModeADB
				c.BCDUSB = 0x0210
				return c
			},
			want: "ADB",
		},
		{
			name: "different bcdUSB",
			altCfg: func(c SimConfig) SimConfig {
				c.BCDUSB = 0x0200
				return c
			},
			want: "bcdUSB 0x0200",
		},
		{
			name: "different serial",
			altCfg: func(c SimConfig) SimConfig {
				c.BCDUSB = 0x0201
				return c
			},
			mutate: func(s *Simulator) { s.link.SerialNumber = "not-the-same-board" },
			want:   "not-the-same-board",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, src, _ := reconnectPlan(t)
			cfg := reconnectSimConfig()
			failLBA := uint32(0x8000 + 0x800)
			firstCfg := cfg
			firstCfg.Faults = []SimFault{{Kind: SimDisconnect, Op: opPtr(OpWriteLBA), LBA: &failLBA, Times: 1}}
			altCfg := tc.altCfg(cfg)
			altCfg.Faults = nil
			flash := newReconnectFlash(cfg)
			var alt *Simulator
			conn := &scriptedConnector{open: func(call int) (rockusb.Transport, rockusb.Link, error) {
				if call == 0 {
					sim := newSimulator(firstCfg, rockusb.ModeLoader, flash)
					return sim, sim.link, nil
				}
				alt = newSimulator(altCfg, altCfg.Mode, flash)
				if tc.mutate != nil {
					tc.mutate(alt)
				}
				return alt, alt.link, nil
			}}
			now, sleep := fakeTransportClock()
			opts := testOptions()
			opts.WriteReconnectTimeout = time.Second
			opts.WriteReconnectPoll = 100 * time.Millisecond
			opts.Now = now
			opts.Sleep = sleep

			rep, err := Run(context.Background(), plan, src, conn, opts)
			if err == nil {
				t.Fatalf("a different descriptor must stop the write (report %+v)", rep)
			}
			if rep == nil || rep.Error == nil {
				t.Fatalf("report = %+v, want a classified RunError", rep)
			}
			if rep.Error.Category != CategoryWriteDeviceChanged {
				t.Fatalf("category = %q, want %q (detail %q)", rep.Error.Category, CategoryWriteDeviceChanged, rep.Error.Detail)
			}
			if rep.NextItem != "state" || rep.Error.ResumeLBA != failLBA {
				t.Fatalf("resume info = next %q lba 0x%x", rep.NextItem, rep.Error.ResumeLBA)
			}
			if !strings.Contains(rep.Error.Detail, "不同描述符") || !strings.Contains(rep.Error.Detail, tc.want) {
				t.Fatalf("detail = %q, want the different descriptor (%s) named", rep.Error.Detail, tc.want)
			}
			if !strings.Contains(rep.Error.Hint, "设备瞬断") || !strings.Contains(rep.Error.Hint, "重新进入 LOADER") {
				t.Fatalf("hint = %q, want a transient-vs-fatal user prompt", rep.Error.Hint)
			}
			if conn.Calls() != 2 {
				t.Fatalf("Open calls = %d, want exactly 2 (stop on first mismatched descriptor)", conn.Calls())
			}
			if alt != nil && len(alt.Writes()) != 0 {
				t.Fatalf("mismatched device received writes: %+v", alt.Writes())
			}
			if rep.WriteRecovery == nil || len(rep.WriteRecovery.Events) != 1 || rep.WriteRecovery.Events[0].Outcome != "descriptor-changed" {
				t.Fatalf("writeRecovery = %+v", rep.WriteRecovery)
			}
		})
	}
}

func TestWriteReconnectTimesOutWithDistinguishableError(t *testing.T) {
	plan, src, _ := reconnectPlan(t)
	cfg := reconnectSimConfig()
	failLBA := uint32(0x8000 + 0x800)
	firstCfg := cfg
	firstCfg.Faults = []SimFault{{Kind: SimDisconnect, Op: opPtr(OpWriteLBA), LBA: &failLBA, Times: 1}}
	flash := newReconnectFlash(cfg)
	conn := &scriptedConnector{open: func(call int) (rockusb.Transport, rockusb.Link, error) {
		if call == 0 {
			sim := newSimulator(firstCfg, rockusb.ModeLoader, flash)
			return sim, sim.link, nil
		}
		return nil, rockusb.Link{}, fmt.Errorf("没有处于 LOADER 的 Rockchip 设备")
	}}
	now, sleep := fakeTransportClock()
	opts := testOptions()
	opts.WriteReconnectTimeout = 300 * time.Millisecond
	opts.WriteReconnectPoll = 100 * time.Millisecond
	opts.Now = now
	opts.Sleep = sleep

	rep, err := Run(context.Background(), plan, src, conn, opts)
	if err == nil {
		t.Fatalf("a device that never comes back must fail (report %+v)", rep)
	}
	if rep.Error == nil {
		t.Fatalf("report has no RunError: %+v", rep)
	}
	if rep.Error.Category != CategoryWriteDeviceLost {
		t.Fatalf("category = %q, want %q (detail %q)", rep.Error.Category, CategoryWriteDeviceLost, rep.Error.Detail)
	}
	if rep.NextItem != "state" || rep.Error.ResumeLBA != failLBA {
		t.Fatalf("resume info = next %q lba 0x%x", rep.NextItem, rep.Error.ResumeLBA)
	}
	if !strings.Contains(rep.Error.Detail, "没有以同一 LOADER 描述符回来") || !strings.Contains(rep.Error.Detail, "没有处于 LOADER") {
		t.Fatalf("detail = %q, want timeout window and last seen outcome", rep.Error.Detail)
	}
	if !strings.Contains(rep.Error.Hint, "设备瞬断") || !strings.Contains(rep.Error.Hint, "不是镜像校验") {
		t.Fatalf("hint = %q, want transient-vs-fatal distinction", rep.Error.Hint)
	}
	if rep.WriteRecovery == nil || len(rep.WriteRecovery.Events) != 1 || rep.WriteRecovery.Events[0].Outcome != "device-lost" {
		t.Fatalf("writeRecovery = %+v", rep.WriteRecovery)
	}
	if conn.Calls() < 3 {
		t.Fatalf("Open calls = %d, want several polls inside the window", conn.Calls())
	}
}

func TestFatalWriteErrorDoesNotTriggerReconnect(t *testing.T) {
	plan, src, _ := reconnectPlan(t)
	cfg := reconnectSimConfig()
	failLBA := uint32(0x8000 + 0x800)
	firstCfg := cfg
	firstCfg.Faults = []SimFault{{Kind: SimFailed, Op: opPtr(OpWriteLBA), LBA: &failLBA, Times: 1}}
	flash := newReconnectFlash(cfg)
	conn := &scriptedConnector{open: func(call int) (rockusb.Transport, rockusb.Link, error) {
		if call != 0 {
			t.Fatalf("fatal CSW failure must not call Open again (call %d)", call)
		}
		sim := newSimulator(firstCfg, rockusb.ModeLoader, flash)
		return sim, sim.link, nil
	}}
	opts := testOptions()
	opts.WriteReconnectTimeout = time.Second
	opts.Now, opts.Sleep = fakeTransportClock()

	rep, err := Run(context.Background(), plan, src, conn, opts)
	if err == nil {
		t.Fatalf("CSW failure must abort (report %+v)", rep)
	}
	if rep.Error == nil {
		t.Fatalf("report has no RunError: %+v", rep)
	}
	if rep.Error.Category == CategoryWriteDeviceLost || rep.Error.Category == CategoryWriteDeviceChanged {
		t.Fatalf("fatal CSW error was misclassified as transient: %q", rep.Error.Category)
	}
	if rep.WriteRecovery != nil {
		t.Fatalf("fatal error recorded write recovery: %+v", rep.WriteRecovery)
	}
	if !strings.Contains(strings.ToUpper(rep.Error.Detail), "CSW") {
		t.Fatalf("detail = %q, want the real CSW failure preserved", rep.Error.Detail)
	}
}

func TestReplayWriteReconnectResumesAtFailedChunk(t *testing.T) {
	const chunkSectors = MaxTransferSectors
	const chunkBytes = chunkSectors * SectorSize
	itemBytes := 4 * chunkBytes
	data := make([]byte, itemBytes)
	for i := range data {
		data[i] = byte(i)
	}
	plan := &Plan{
		Image:       "replay-reconnect.img",
		Chip:        "RK3588",
		Items:       []Item{{Name: "state", Partition: "state", FileOffset: 0, Size: int64(itemBytes), PaddedSize: int64(itemBytes), TargetLBA: 0x8000}},
		DiskSectors: 0x10000,
		DiskKnown:   true,
	}
	if err := plan.Validate(); err != nil {
		t.Fatalf("plan: %v", err)
	}

	frames1 := []Frame{
		{Kind: FrameCBW, Op: intPtr(int(rockusb.OpTestUnitReady))}, {Kind: FrameCSW},
		{Kind: FrameCBW, Op: intPtr(int(rockusb.OpReadChipInfo))},
		{Kind: FrameReadData, Length: intPtr(16), RespondHex: hex.EncodeToString(padTo([]byte("3588"), 16))},
		{Kind: FrameCSW},
		{Kind: FrameCBW, Op: intPtr(int(rockusb.OpReadFlashInfo))},
		{Kind: FrameReadData, Length: intPtr(11), RespondHex: hex.EncodeToString(replayFlashInfo(plan.DiskSectors))},
		{Kind: FrameCSW},
	}
	frames1 = append(frames1, replayWriteFrames(0x8000, chunkBytes, FrameStatusOK)...)
	// Second 64 KiB chunk: the data stage disconnects; no CSW follows.
	frames1 = append(frames1, Frame{Kind: FrameCBW, Op: intPtr(int(OpWriteLBA)), LBA: u32Ptr(0x8000 + 0x80), Sectors: intPtr(chunkSectors)})
	frames1 = append(frames1, Frame{Kind: FrameWriteData, Length: intPtr(chunkBytes), Status: FrameStatusDisconnect})

	frames2 := replayWriteFrames(0x8000+0x80, chunkBytes, FrameStatusOK)
	frames2 = append(frames2, replayWriteFrames(0x8000+0x100, chunkBytes, FrameStatusOK)...)
	frames2 = append(frames2, replayWriteFrames(0x8000+0x180, chunkBytes, FrameStatusOK)...)
	frames2 = append(frames2, Frame{Kind: FrameCBW, Op: intPtr(int(OpDeviceReset))}, Frame{Kind: FrameCSW})

	conn := NewReplayConnector(
		ReplaySession{Mode: rockusb.ModeLoader, BCDUSB: 0x0201, Frames: frames1},
		ReplaySession{Mode: rockusb.ModeLoader, BCDUSB: 0x0201, Frames: frames2},
	)
	opts := testOptions()
	opts.ChunkSize = MinChunkSize
	opts.WriteReconnectTimeout = time.Second
	opts.Now, opts.Sleep = fakeTransportClock()

	rep, err := Run(context.Background(), plan, &memSource{data: data}, conn, opts)
	if err != nil {
		t.Fatalf("replay reconnect run: %v (report %+v; replay %v)", err, rep, conn.Err())
	}
	if !rep.OK || rep.WriteRecovery == nil || len(rep.WriteRecovery.Events) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	ev := rep.WriteRecovery.Events[0]
	if ev.Outcome != "resumed" || ev.ResumedLBA != 0x8000+0x80 || ev.ConfirmedBytes != int64(chunkBytes) {
		t.Fatalf("recovery event = %+v", ev)
	}
	if len(conn.Transports()) != 2 {
		t.Fatalf("replay transports = %d, want 2", len(conn.Transports()))
	}
	for i, tr := range conn.Transports() {
		if !tr.Done() {
			t.Fatalf("replay transport %d left %d frames", i, tr.Remaining())
		}
	}
	if err := conn.Err(); err != nil {
		t.Fatalf("replay error: %v", err)
	}
}

func replayFlashInfo(sectors uint64) []byte {
	b := make([]byte, 11)
	binary.LittleEndian.PutUint32(b[0:4], uint32(sectors))
	binary.LittleEndian.PutUint16(b[4:6], 128)
	b[6] = 8
	b[7] = 4
	b[9] = 1
	b[10] = 1
	return b
}

func replayWriteFrames(lba uint32, length int, status string) []Frame {
	return []Frame{
		{Kind: FrameCBW, Op: intPtr(int(OpWriteLBA)), LBA: u32Ptr(lba), Sectors: intPtr(length / SectorSize)},
		{Kind: FrameWriteData, Length: intPtr(length), Status: status},
		{Kind: FrameCSW, Status: status},
	}
}

func flashRange(fl *simFlash, lba uint32, length int) ([]byte, error) {
	off := int64(lba) * SectorSize
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if off < 0 || off+int64(length) > int64(len(fl.data)) {
		return nil, fmt.Errorf("flash range 0x%x+%d outside %d bytes", lba, length, len(fl.data))
	}
	return append([]byte(nil), fl.data[off:off+int64(length)]...), nil
}

func opPtr(op Op) *Op { return &op }
