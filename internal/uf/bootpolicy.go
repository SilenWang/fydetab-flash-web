package uf

import (
	"fmt"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// BootStrategy names which branch the runner takes before writing.
const (
	// BootStrategyOfficialMaskromDB is a bare BootROM (bcdUSB bit0=0): the
	// official uf path runs Download Boot.
	BootStrategyOfficialMaskromDB BootStrategy = "official-maskrom-download-boot"
	// BootStrategyOfficialLoaderDB is a device that the name strings call
	// LOADER while bcdUSB bit0 is still 0 (the RK3588 post-DB loader). The
	// official CRKScan classification is MASKROM, so uf sends Download Boot.
	BootStrategyOfficialLoaderDB BootStrategy = "official-loader-download-boot"
	// BootStrategyLoaderDirectOfficial is a LOADER whose bcdUSB bit0=1: the
	// official emUsbType is 2 (RKUSB_LOADER), which skips Download Boot and
	// writes with the running usbplug.
	BootStrategyLoaderDirectOfficial BootStrategy = "official-loader-direct-write"
	// BootStrategyLoaderDirectFallback is used when official semantics asked
	// for Download Boot (bit0=0) but the running LOADER STALLed the BootROM
	// vendor request at index 0 (Vol+ LOADER, SIL-1469). The transport is still
	// a usable LOADER, so the runner records the deviation and writes directly.
	BootStrategyLoaderDirectFallback BootStrategy = "loader-direct-after-db-rejected"
	// BootStrategyLoaderDirectUnknown is a LOADER without a bcdUSB descriptor:
	// official classification cannot be evaluated, so the runner records the
	// gap and avoids sending a BootROM-only request that may be STALLed.
	BootStrategyLoaderDirectUnknown BootStrategy = "loader-direct-descriptor-unknown"
	// BootStrategyNoLoader is a non-MASKROM device and a bare RKAF image with
	// no loader at all; there is nothing to Download Boot.
	BootStrategyNoLoader BootStrategy = "no-loader-direct-write"
)

// BootStrategy labels one boot decision.
type BootStrategy string

// BootDecision is the pre-write classification, derived only from the USB
// descriptor and the plan. It is kept separate from the runner so tests can
// pin both official emUsbType branches without a device.
type BootDecision struct {
	Strategy          BootStrategy `json:"strategy"`
	DownloadBoot      bool         `json:"downloadBoot"`
	OfficialEmUsbType int          `json:"officialEmUsbType"`
	OfficialMode      string       `json:"officialMode"`
	DescriptorKnown   bool         `json:"descriptorKnown"`
	Reason            string       `json:"reason"`
}

// DecideBoot applies upgrade_tool's bcdUSB-bit0 rule (emUsbType = 1 + (bcdUSB
// & 1)) to the starting device. Name strings still decide the page's Mode label
// (a post-DB RK3588 loader reports bcdUSB 0x0200 + "USB-MSC"/"rockchip"), but
// they must not add or remove the Download Boot step: that is the deviation
// that produced the SIL-1389/SIL-1445/1469 regressions. Only bcdUSB bit0 does.
func DecideBoot(link rockusb.Link, hasLoader bool) BootDecision {
	known := link.BCDUSB != 0
	d := BootDecision{DescriptorKnown: known}
	if known {
		d.OfficialEmUsbType = rockusb.OfficialEmUsbType(link.BCDUSB)
		d.OfficialMode = rockusb.OfficialEmUsbTypeLabel(link.BCDUSB)
	} else {
		d.OfficialEmUsbType = 0
		d.OfficialMode = "UNKNOWN"
	}

	if link.Mode == rockusb.ModeMaskrom {
		if !hasLoader {
			d.Strategy = BootStrategyNoLoader
			d.Reason = "MASKROM but the image has no RKFW loader; the runner refuses this before any transfer"
			return d
		}
		d.Strategy = BootStrategyOfficialMaskromDB
		d.DownloadBoot = true
		d.Reason = fmt.Sprintf("bcdUSB 0x%04x -> official emUsbType=%d (%s): Download Boot", link.BCDUSB, d.OfficialEmUsbType, d.OfficialMode)
		return d
	}

	if !hasLoader {
		d.Strategy = BootStrategyNoLoader
		d.Reason = "image has no RKFW loader; use the running LOADER directly"
		return d
	}

	if !known {
		// WebUSB always reports the version; this only happens for synthetic
		// connectors. Never guess a bit0=0 Download Boot that the real Vol+
		// LOADER was observed to STALL.
		d.Strategy = BootStrategyLoaderDirectUnknown
		d.Reason = "descriptor missing bcdUSB; official emUsbType cannot be evaluated"
		return d
	}

	if rockusb.OfficialNeedsDownloadBoot(link.BCDUSB) {
		d.Strategy = BootStrategyOfficialLoaderDB
		d.DownloadBoot = true
		d.Reason = fmt.Sprintf("bcdUSB 0x%04x -> official emUsbType=%d (%s): Download Boot (name-string LOADER does not change the official rule)", link.BCDUSB, d.OfficialEmUsbType, d.OfficialMode)
		return d
	}

	d.Strategy = BootStrategyLoaderDirectOfficial
	d.Reason = fmt.Sprintf("bcdUSB 0x%04x -> official emUsbType=%d (%s): no Download Boot, write directly", link.BCDUSB, d.OfficialEmUsbType, d.OfficialMode)
	return d
}
