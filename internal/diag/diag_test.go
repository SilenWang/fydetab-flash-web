package diag

import (
	"bytes"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
)

func windowDevice(t *testing.T) *memdev.Device {
	t.Helper()
	const diskSectors = 0x20000
	dev := memdev.New(diskSectors)
	err := dev.WriteGPT([]memdev.Part{
		{Name: "uboot", First: 64, Sectors: 8192},
		{Name: "KERN-A", First: 0x11000, Sectors: 300},
		{Name: "STATE", First: 0x12000, Sectors: 0x20000 - 34 - 0x12000 + 1},
	}, diskSectors)
	if err != nil {
		t.Fatalf("WriteGPT: %v", err)
	}
	// One readable LBA right at the window edge carries real data, so the
	// boundary search cannot mistake "all zeroes" for "unreadable".
	dev.FillRange(0xFFFF, 1, 0xAA)
	return dev
}

func TestScanFinds32MiBBoundary(t *testing.T) {
	dev := windowDevice(t)
	dev.Window = 0x10000

	res, err := Scan(dev, ScanOptions{LengthTests: true})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	b := res.Boundary
	if !b.BoundaryFound {
		t.Fatalf("boundary not found: %+v", b)
	}
	if b.LastReadableLBA != 0xFFFF || b.FirstFailingLBA != 0x10000 {
		t.Fatalf("boundary = %d..%d, want 0xffff..0x10000", b.LastReadableLBA, b.FirstFailingLBA)
	}
	if b.FirstFailingStatus != StatusEraseFill {
		t.Fatalf("failing status = %q, want %q", b.FirstFailingStatus, StatusEraseFill)
	}
	if b.WindowSectors != 0x10000 || b.WindowBytes != 0x10000*512 {
		t.Fatalf("window = %d sectors / %d bytes", b.WindowSectors, b.WindowBytes)
	}
	if len(res.Probes) < 10 {
		t.Fatalf("only %d probes were recorded", len(res.Probes))
	}
	if len(res.LengthTests) == 0 {
		t.Fatalf("length tests were not recorded")
	}
	// A read that crosses the boundary returns its readable prefix: starting
	// at 0xffff with 8 sectors, exactly one sector is real data.
	for _, lt := range res.LengthTests {
		if lt.Label != "read-8-sectors-at-last-readable" {
			continue
		}
		if lt.Sectors != 8 || lt.PrefixReadable != 512 {
			t.Errorf("crossing read = %+v, want 512 readable bytes", lt)
		}
	}
}

func TestScanWithoutAWindow(t *testing.T) {
	dev := windowDevice(t) // Window == 0: every LBA reads
	res, err := Scan(dev, ScanOptions{MaxLBA: 0x10000})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if res.Boundary.BoundaryFound {
		t.Fatalf("found a boundary on a device without one: %+v", res.Boundary)
	}
	if res.Boundary.Note == "" {
		t.Fatalf("no note explaining that no boundary was found")
	}
}

func TestProbeClassifiesDataAndFill(t *testing.T) {
	dev := memdev.New(0x10000)
	dev.FillRange(0x10, 1, 0x11)
	dev.FillRange(0x20, 1, 0x00)
	dev.FillRange(0x30, 1, 0xFF)
	dev.Window = 0x10000

	results := Probe(dev, []Spec{
		{Label: "data", LBA: 0x10},
		{Label: "zeros", LBA: 0x20},
		{Label: "ff", LBA: 0x30},
		{Label: "outside", LBA: 0x10000},
	})
	got := map[string]string{}
	for _, r := range results {
		got[r.Label] = r.Status
		if r.Status != StatusError && r.SHA256 == "" {
			t.Errorf("%s has no sha256", r.Label)
		}
	}
	want := map[string]string{
		"data": StatusData, "zeros": StatusAllZero, "ff": StatusAllFF, "outside": StatusEraseFill,
	}
	for label, status := range want {
		if got[label] != status {
			t.Errorf("%s status = %q, want %q", label, got[label], status)
		}
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{"erase fill", bytes.Repeat([]byte{0xCC}, 64), StatusEraseFill},
		{"zero", make([]byte, 64), StatusAllZero},
		{"ff", bytes.Repeat([]byte{0xFF}, 64), StatusAllFF},
		{"data", []byte{1, 2, 3}, StatusData},
		{"cc then data", append(bytes.Repeat([]byte{0xCC}, 16), 1), StatusData},
		{"empty", nil, StatusError},
	}
	for _, tc := range cases {
		if got := Classify(tc.in); got != tc.want {
			t.Errorf("%s: Classify = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDefaultSpecsCoverTheEdges(t *testing.T) {
	var hasEdge, hasOutside, hasState bool
	for _, s := range DefaultSpecs() {
		switch s.LBA {
		case 0xFFFF:
			hasEdge = true
		case 0x10000:
			hasOutside = true
		case 0xB02040, 0x5CC000:
			hasState = true
		}
	}
	if !hasEdge || !hasOutside || !hasState {
		t.Fatalf("default probe list misses an edge/STATE point")
	}
}
