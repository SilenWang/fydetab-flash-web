package device

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// realDescriptor is the subset of a probe-export device fixture RawInfo.Info
// needs. The two fixtures are the hardware samples the mode rule was derived
// from (SIL-1383): bare MASKROM with no name strings and bcdUSB 0x0200, and
// the post-Download-Boot LOADER which still reports bcdUSB 0x0200 and is only
// told apart by product "USB-MSC" / serial "rockchip".
type realDescriptor struct {
	Mode          string `json:"mode"`
	USBDescriptor struct {
		VendorID        string  `json:"vendorId"`
		ProductID       string  `json:"productId"`
		ProductName     *string `json:"productName"`
		SerialNumber    *string `json:"serialNumber"`
		BCDUSB          string  `json:"bcdUSB"`
		USBVersion      string  `json:"usbVersion"`
		Mode            string  `json:"mode"`
		DeviceVersion   string  `json:"deviceVersion"`
		InterfaceNumber *int    `json:"interfaceNumber"`
	} `json:"usbDescriptor"`
	Link struct {
		InterfaceNumber int   `json:"interfaceNumber"`
		InterfaceClass  int   `json:"interfaceClass"`
		BulkIn          uint8 `json:"bulkIn"`
		BulkOut         uint8 `json:"bulkOut"`
	} `json:"link"`
}

func loadRealDescriptor(t *testing.T, name string) (realDescriptor, RawInfo) {
	t.Helper()
	raw, err := os.ReadFile("../rockusb/testdata/" + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var f realDescriptor
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	parseHex := func(s string) uint16 {
		v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 16)
		if err != nil {
			t.Fatalf("%s: bad hex %q: %v", name, s, err)
		}
		return uint16(v)
	}
	ver := strings.Split(f.USBDescriptor.USBVersion, ".")
	if len(ver) != 3 {
		t.Fatalf("%s: usbVersion = %q, want major.minor.subminor", name, f.USBDescriptor.USBVersion)
	}
	part := func(i int) uint8 {
		v, err := strconv.Atoi(strings.TrimSpace(ver[i]))
		if err != nil {
			t.Fatalf("%s: usbVersion %q: %v", name, f.USBDescriptor.USBVersion, err)
		}
		return uint8(v)
	}
	raw0 := RawInfo{
		VendorID:           parseHex(f.USBDescriptor.VendorID),
		ProductID:          parseHex(f.USBDescriptor.ProductID),
		USBVersionMajor:    part(0),
		USBVersionMinor:    part(1),
		USBVersionSubminor: part(2),
		BulkIn:             f.Link.BulkIn,
		BulkOut:            f.Link.BulkOut,
		InterfaceNumber:    f.Link.InterfaceNumber,
		InterfaceClass:     uint16(f.Link.InterfaceClass),
	}
	if f.USBDescriptor.ProductName != nil {
		raw0.ProductName = *f.USBDescriptor.ProductName
	}
	if f.USBDescriptor.SerialNumber != nil {
		raw0.SerialNumber = *f.USBDescriptor.SerialNumber
	}
	return f, raw0
}

func TestRawInfoInfoOnRealDescriptors(t *testing.T) {
	t.Run("maskrom sample: bcdUSB 0x0200 with no names is MASKROM", func(t *testing.T) {
		f, raw := loadRealDescriptor(t, "maskrom.device.json")
		if f.Mode != "MASKROM" {
			t.Fatalf("fixture mode = %q", f.Mode)
		}
		info := raw.Info(1)
		if info.Mode != rockusb.ModeMaskrom || info.ModeLabel != "Maskrom" {
			t.Errorf("mode/modeLabel = %v/%q, want MASKROM/Maskrom", info.Mode, info.ModeLabel)
		}
		if info.BCDUSB != 0x0200 {
			t.Errorf("bcdUSB = 0x%04x, want 0x0200", info.BCDUSB)
		}
		if info.Line() != "DevNo=1 Vid=0x2207,Pid=0x350b,Mode=Maskrom" {
			t.Errorf("line = %q", info.Line())
		}
	})

	t.Run("post-db loader sample: bcdUSB 0x0200 with USB-MSC/rockchip is LOADER", func(t *testing.T) {
		f, raw := loadRealDescriptor(t, "loader.device.json")
		if f.Mode != "LOADER" {
			t.Fatalf("fixture mode = %q", f.Mode)
		}
		if raw.ProductName != "USB-MSC" || raw.SerialNumber != "rockchip" {
			t.Fatalf("fixture names = %q/%q, want USB-MSC/rockchip", raw.ProductName, raw.SerialNumber)
		}
		info := raw.Info(1)
		if info.Mode != rockusb.ModeLoader || info.ModeLabel != "Loader" {
			t.Errorf("mode/modeLabel = %v/%q, want LOADER/Loader", info.Mode, info.ModeLabel)
		}
		if info.BCDUSB != 0x0200 {
			t.Errorf("bcdUSB = 0x%04x, want 0x0200 (bit0 alone cannot tell this board apart)", info.BCDUSB)
		}
		if info.Line() != "DevNo=1 Vid=0x2207,Pid=0x350b,Mode=Loader" {
			t.Errorf("line = %q", info.Line())
		}
		if !strings.Contains(strings.Join(Describe(info), "\n"), "-> Loader") {
			t.Errorf("desc should report Loader: %v", Describe(info))
		}
	})
}

func TestRawInfoInfoModeRule(t *testing.T) {
	base := RawInfo{VendorID: rockusb.RockchipVendorID, USBVersionMajor: 2}
	cases := []struct {
		name string
		raw  RawInfo
		want rockusb.MediaMode
	}{
		{"bit0 set is LOADER", RawInfo{VendorID: 0x2207, USBVersionMajor: 2, USBVersionSubminor: 1}, rockusb.ModeLoader},
		{"bit0 clear no names is MASKROM", base, rockusb.ModeMaskrom},
		{"bit0 clear with product is LOADER", RawInfo{VendorID: 0x2207, USBVersionMajor: 2, ProductName: "USB-MSC"}, rockusb.ModeLoader},
		{"bit0 clear with serial is LOADER", RawInfo{VendorID: 0x2207, USBVersionMajor: 2, SerialNumber: "rockchip"}, rockusb.ModeLoader},
		{"blank names stay MASKROM", RawInfo{VendorID: 0x2207, USBVersionMajor: 2, ProductName: " ", SerialNumber: "\t"}, rockusb.ModeMaskrom},
		{"2207:0006 ADB gadget stays ADB", RawInfo{VendorID: 0x2207, ProductID: 0x0006, USBVersionMajor: 2, ProductName: "rk3xxx", SerialNumber: "16EM84955F"}, rockusb.ModeADB},
		{"2207:350b loader with names is LOADER", RawInfo{VendorID: 0x2207, ProductID: 0x350b, USBVersionMajor: 2, ProductName: "USB-MSC", SerialNumber: "rockchip"}, rockusb.ModeLoader},
		{"foreign vendor stays UNKNOWN", RawInfo{VendorID: 0x1234, USBVersionMajor: 2, ProductName: "USB-MSC"}, rockusb.ModeUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.raw.Info(1).Mode; got != tc.want {
				t.Errorf("mode = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRegistryReenumerationFromMaskromToLoader(t *testing.T) {
	_, maskrom := loadRealDescriptor(t, "maskrom.device.json")
	_, loader := loadRealDescriptor(t, "loader.device.json")

	var r Registry
	first := r.Replace([]RawInfo{maskrom})
	if len(first) != 1 || first[0].Mode != rockusb.ModeMaskrom || first[0].DevNo != 1 {
		t.Fatalf("initial listing = %+v", first)
	}
	// The board re-enumerates as LOADER with a serial it did not have before:
	// it must show up as LOADER, not as the same MASKROM it used to be.
	second := r.Replace([]RawInfo{loader})
	if len(second) != 1 {
		t.Fatalf("after re-enumeration: %+v", second)
	}
	if second[0].Mode != rockusb.ModeLoader || second[0].ModeLabel != "Loader" {
		t.Errorf("re-enumerated mode = %v/%q, want LOADER/Loader", second[0].Mode, second[0].ModeLabel)
	}
	if second[0].ProductName != "USB-MSC" || second[0].SerialNumber != "rockchip" {
		t.Errorf("re-enumerated names = %q/%q", second[0].ProductName, second[0].SerialNumber)
	}
}
