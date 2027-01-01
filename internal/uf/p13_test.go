package uf

import (
	"bytes"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// SIL-1471: official upgrade_tool classifies a device only by bcdUSB bit 0
// (emUsbType = 1 + (bcdUSB & 1)); product/serial strings never add or remove
// the Download Boot step.
func TestDecideBootFollowsOfficialBcdUSBBit0(t *testing.T) {
	cases := []struct {
		name         string
		link         rockusb.Link
		hasLoader    bool
		wantStrategy BootStrategy
		wantDB       bool
		wantType     int
	}{
		{
			name:         "maskrom bcdUSB bit0=0 runs Download Boot",
			link:         rockusb.Link{Mode: rockusb.ModeMaskrom, BCDUSB: 0x0200},
			hasLoader:    true,
			wantStrategy: BootStrategyOfficialMaskromDB,
			wantDB:       true,
			wantType:     1,
		},
		{
			name:         "named loader with bcdUSB bit0=0 still runs Download Boot",
			link:         rockusb.Link{Mode: rockusb.ModeLoader, BCDUSB: 0x0200, ProductName: "USB-MSC", SerialNumber: "rockchip"},
			hasLoader:    true,
			wantStrategy: BootStrategyOfficialLoaderDB,
			wantDB:       true,
			wantType:     1,
		},
		{
			name:         "loader with bcdUSB bit0=1 skips Download Boot",
			link:         rockusb.Link{Mode: rockusb.ModeLoader, BCDUSB: 0x0201, ProductName: "USB-MSC", SerialNumber: "87a72dac1d78fc10"},
			hasLoader:    true,
			wantStrategy: BootStrategyLoaderDirectOfficial,
			wantDB:       false,
			wantType:     2,
		},
		{
			name:         "loader without bcdUSB is recorded and written directly",
			link:         rockusb.Link{Mode: rockusb.ModeLoader},
			hasLoader:    true,
			wantStrategy: BootStrategyLoaderDirectUnknown,
			wantDB:       false,
			wantType:     0,
		},
		{
			name:         "bare rkaf on loader has no loader to transfer",
			link:         rockusb.Link{Mode: rockusb.ModeLoader, BCDUSB: 0x0201},
			hasLoader:    false,
			wantStrategy: BootStrategyNoLoader,
			wantDB:       false,
			wantType:     2,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DecideBoot(c.link, c.hasLoader)
			if got.Strategy != c.wantStrategy || got.DownloadBoot != c.wantDB || got.OfficialEmUsbType != c.wantType {
				t.Fatalf("DecideBoot = %+v, want strategy=%s db=%v type=%d", got, c.wantStrategy, c.wantDB, c.wantType)
			}
		})
	}
}

// A bit0=1 LOADER is the official emUsbType=2 branch: no control transfer, no
// re-enumeration, and the write happens on the same USB instance.
func TestRunLoaderBit0OneSkipsDownloadBootAndWritesDirectly(t *testing.T) {
	layout := newTestLayout(t)
	plan := layout.plan(t)
	cfg := testSimConfig(plan)
	cfg.Mode = rockusb.ModeLoader
	cfg.BCDUSB = 0x0201
	sim := NewSimConnector(cfg)

	var events []Event
	opts := testOptions()
	opts.Event = func(ev Event) { events = append(events, ev) }
	rep, err := runPlan(t, plan, layout, sim, opts)
	if err != nil {
		t.Fatalf("direct LOADER run failed: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if len(sim.Simulators()) != 1 {
		t.Fatalf("simulators = %d, want one instance (no re-enumeration)", len(sim.Simulators()))
	}
	if got := sim.First().Controls(); len(got) != 0 {
		t.Fatalf("controls = %+v, want none for official emUsbType=2", got)
	}
	if len(sim.First().Writes()) == 0 {
		t.Fatal("the bit0=1 LOADER instance received no writes")
	}
	if rep.Device.BootStrategy != string(BootStrategyLoaderDirectOfficial) {
		t.Errorf("bootStrategy = %q, want %q", rep.Device.BootStrategy, BootStrategyLoaderDirectOfficial)
	}
	if rep.Device.BCDUSB != 0x0201 || rep.Device.OfficialEmUsbType != 2 || rep.Device.OfficialMode != "LOADER" {
		t.Errorf("descriptor evidence = bcdUSB 0x%04x official %d/%s", rep.Device.BCDUSB, rep.Device.OfficialEmUsbType, rep.Device.OfficialMode)
	}
	if rep.Device.SerialNumber != "87a72dac1d78fc10" || rep.Device.ProductName != "USB-MSC" {
		t.Errorf("descriptor names = %q/%q", rep.Device.ProductName, rep.Device.SerialNumber)
	}
	found := false
	for _, ev := range events {
		if strings.Contains(ev.Message, "跳过 Download Boot") {
			found = true
		}
	}
	if !found {
		t.Error("the run log should say Download Boot was skipped under official emUsbType=2")
	}
}

// The Vol+ LOADER in SIL-1469 reports bcdUSB 0x0200 (official emUsbType=1) but
// STALLs 0x0471 at index 0. The transport is still a usable LOADER, so the
// runner records the contradiction and continues with a direct write instead of
// failing the only non-disassembly path.
func TestRunLoaderBit0ZeroWithStalledDownloadBootFallsBackToDirectWrite(t *testing.T) {
	layout := newTestLayout(t)
	plan := layout.plan(t)
	cfg := testSimConfig(plan)
	cfg.Mode = rockusb.ModeLoader
	cfg.BCDUSB = 0x0200
	cfg.ControlStall = true
	sim := NewSimConnector(cfg)

	var events []Event
	opts := testOptions()
	opts.Event = func(ev Event) { events = append(events, ev) }
	rep, err := runPlan(t, plan, layout, sim, opts)
	if err != nil {
		t.Fatalf("fallback direct run failed: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if len(sim.Simulators()) != 1 {
		t.Fatalf("simulators = %d, want one instance (fallback must not wait for re-enumeration)", len(sim.Simulators()))
	}
	if len(sim.First().Writes()) == 0 {
		t.Fatal("the fallback transport received no writes")
	}
	if rep.Device.BootStrategy != string(BootStrategyLoaderDirectFallback) {
		t.Errorf("bootStrategy = %q, want %q", rep.Device.BootStrategy, BootStrategyLoaderDirectFallback)
	}
	if rep.DB != nil {
		t.Errorf("dbFailure = %+v, want nil after a successful fallback", rep.DB)
	}
	if len(rep.Notes) == 0 || !strings.Contains(strings.Join(rep.Notes, "\n"), "STALL") {
		t.Errorf("notes = %+v, want the STALL deviation recorded", rep.Notes)
	}
	found := false
	for _, ev := range events {
		if ev.Level == "warn" && strings.Contains(ev.Message, "STALL") {
			found = true
		}
	}
	if !found {
		t.Error("the run log should warn about the STALL and the direct-write fallback")
	}
}

// SIL-1389 comparison under the new branch: a direct LOADER write now includes
// both PR #28 P1 fixes — TYPE: GPT writes no 8 parameter replicas, and the
// chunk size follows the official Test Device CSW residue negotiation.
func TestDirectLoaderWriteCarriesBothPR28P1Fixes(t *testing.T) {
	layout := newTestLayout(t)
	plan := layout.plan(t)
	layout.setPartitionsWithType(t, plan, fixturePartitions(), true)
	extraOff := int64(len(layout.source))
	extraSize := int64(200 * SectorSize)
	layout.source = append(layout.source, bytes.Repeat([]byte{0x5A}, int(extraSize))...)
	layout.sourceLength = int64(len(layout.source))
	plan.Items = append(plan.Items, Item{
		Name: "big", Partition: "state", FileOffset: extraOff, Size: extraSize, PaddedSize: extraSize, TargetLBA: 0x9000,
	})
	cfg := testSimConfig(plan)
	cfg.Mode = rockusb.ModeLoader
	cfg.BCDUSB = 0x0201
	cfg.TestDeviceResidue = 0x03000000 // official shift 3 -> 256 sectors
	sim := NewSimConnector(cfg)

	rep, err := runPlan(t, plan, layout, sim, gptOptions())
	if err != nil {
		t.Fatalf("direct LOADER write failed: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if len(sim.Simulators()) != 1 || len(sim.First().Controls()) != 0 {
		t.Fatalf("direct branch must not send Download Boot: sims=%d controls=%d", len(sim.Simulators()), len(sim.First().Controls()))
	}
	// P1 fix 1: TYPE: GPT writes zero parameter replicas.
	if rep.GPT == nil || !rep.GPT.Verified {
		t.Fatalf("gpt report = %+v", rep.GPT)
	}
	if rep.Parameter == nil || rep.Parameter.Copies != 0 || rep.Parameter.Written != 0 || rep.Parameter.Bytes != 0 {
		t.Fatalf("parameter report = %+v, want zero replicas", rep.Parameter)
	}
	// P1 fix 2: Test Device CSW residue negotiates 256 sectors, so the 200-sector
	// item lands in one WRITE_LBA instead of two 128-sector transfers.
	found := false
	for _, w := range sim.First().Writes() {
		if w.LBA == 0x9000 {
			found = true
			if w.Sectors != 200 {
				t.Fatalf("write at LBA 0x9000 used %d sectors, want one 200-sector write under negotiated 256", w.Sectors)
			}
		}
	}
	if !found {
		t.Fatal("the 200-sector item was not written at LBA 0x9000")
	}
}

// The same fallback path over a recorded trace: control-out STALL then the
// loader session frames on the same transport.
func TestReplayLoaderBit0ZeroStalledDBFallsBackDirectly(t *testing.T) {
	layout := newTestLayout(t)
	plan := layout.plan(t)
	frames := []Frame{{Kind: FrameControlOut, Request: intPtr(int(rockusb.RequestIndex471)), Status: FrameStatusStall}}
	frames = append(frames, loaderSessionFrames(t, plan, nil)...)
	conn := NewReplayConnector(ReplaySession{Mode: rockusb.ModeLoader, BCDUSB: 0x0200, Frames: frames})

	rep, err := runPlan(t, plan, layout, conn, testOptions())
	if err != nil {
		t.Fatalf("replayed fallback failed: %v (report %+v)", err, rep)
	}
	if !rep.OK {
		t.Fatalf("report not ok: %+v", rep)
	}
	if rep.Device.BootStrategy != string(BootStrategyLoaderDirectFallback) {
		t.Errorf("bootStrategy = %q", rep.Device.BootStrategy)
	}
	if len(conn.Transports()) != 1 {
		t.Fatalf("transports = %d, want one transport for the fallback", len(conn.Transports()))
	}
	if err := conn.Err(); err != nil {
		t.Fatalf("replay error: %v", err)
	}
	if !conn.Transports()[0].Done() {
		t.Fatalf("replay left %d frames", conn.Transports()[0].Remaining())
	}
}

// And the bit0=1 direct branch over a recorded trace: only the loader session,
// no control frames.
func TestReplayLoaderBit0OneWritesDirectly(t *testing.T) {
	layout := newTestLayout(t)
	plan := layout.plan(t)
	conn := NewReplayConnector(ReplaySession{Mode: rockusb.ModeLoader, BCDUSB: 0x0201, Frames: loaderSessionFrames(t, plan, nil)})

	rep, err := runPlan(t, plan, layout, conn, testOptions())
	if err != nil {
		t.Fatalf("replayed direct run failed: %v (report %+v)", err, rep)
	}
	if !rep.OK || rep.Device.BootStrategy != string(BootStrategyLoaderDirectOfficial) {
		t.Fatalf("report = %+v", rep)
	}
	if len(conn.Transports()) != 1 || !conn.Transports()[0].Done() {
		t.Fatalf("replayed transports do not match a direct write")
	}
	for _, f := range conn.Transports()[0].Seen() {
		if f.Kind == FrameControlOut {
			t.Fatalf("unexpected control frame on bit0=1 LOADER: %+v", f)
		}
	}
}
