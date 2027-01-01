//go:build js && wasm

package main

// P9: read-only diagnostics for the loader's 32 MiB READ_LBA window and the
// low-LBA debug dump that the P9 debug image leaves behind.
//
// Two page entry points:
//
//	p9Diag(opts, onEvent)                  -> Promise<JSON report>
//	p9ReadDump(opts, onEvent, onChunk)     -> Promise<JSON report>
//	p9Cancel()                             -> Promise<ack>
//
// Read-only is structural, exactly like the P8 exporter: the only device
// primitives are READ_LBA (through gptdump/diag/lbdump readers) and the
// read-only capability/test-unit-ready commands issued through the same
// session. No write opcode is declared in this file.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall/js"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/device"
	"github.com/SilenWang/fydetab-flash-web/internal/diag"
	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
	"github.com/SilenWang/fydetab-flash-web/internal/lbdump"
	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

var p9CancelFlag atomic.Bool

type p9Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

type p9Device struct {
	Mode  string `json:"mode"`
	DevNo int    `json:"devNo"`
	// Descriptor evidence (SIL-1471): sampled from the same WebUSB listing the
	// core's `ld` just read, so thoriumos-diag.json carries bcdUSB/productName/
	// serialNumber without the user having to read the device row.
	VendorID          uint16 `json:"vendorId,omitempty"`
	ProductID         uint16 `json:"productId,omitempty"`
	BCDUSB            uint32 `json:"bcdUSB,omitempty"`
	BCDUSBHex         string `json:"bcdUSBHex,omitempty"`
	BCDUSBLowBit      int    `json:"bcdUSBLowBit,omitempty"`
	ProductName       string `json:"productName,omitempty"`
	SerialNumber      string `json:"serialNumber,omitempty"`
	OfficialEmUsbType int    `json:"officialEmUsbType,omitempty"`
	OfficialMode      string `json:"officialMode,omitempty"`
}

type p9DiagOptions struct {
	WindowSectors    uint64 `json:"windowSectors"`
	ProbeSectors     int    `json:"probeSectors"`
	MaxSearchSectors uint64 `json:"maxSearchSectors"`
	LengthTests      bool   `json:"lengthTests"`
	SkipSearch       bool   `json:"skipSearch"`
}

type p9DiagPayload struct {
	OK                bool                `json:"ok"`
	Error             *p9Error            `json:"error,omitempty"`
	Device            *p9Device           `json:"device,omitempty"`
	Capability        *rockusb.Capability `json:"capability,omitempty"`
	TestUnitReady     bool                `json:"testUnitReady"`
	GPT               *gptdump.Dump       `json:"gpt,omitempty"`
	GPTError          *p9Error            `json:"gptError,omitempty"`
	Probes            []diag.Result       `json:"probes,omitempty"`
	Scan              *diag.ScanResult    `json:"scan,omitempty"`
	Region            *lbdump.Region      `json:"suggestedRegion,omitempty"`
	RegionError       string              `json:"suggestedRegionError,omitempty"`
	PreliminaryRegion lbdump.Region       `json:"preliminaryRegion"`
	DurationMs        int64               `json:"durationMs"`
}

type p9DumpOptions struct {
	// LBA 0 means "scan the window"; anything else reads that container.
	LBA     uint64 `json:"lba"`
	Sectors uint64 `json:"sectors"`
}

type p9DumpPayload struct {
	OK          bool             `json:"ok"`
	Error       *p9Error         `json:"error,omitempty"`
	Device      *p9Device        `json:"device,omitempty"`
	Location    *lbdump.Location `json:"location,omitempty"`
	Report      *lbdump.Report   `json:"report,omitempty"`
	Region      *lbdump.Region   `json:"suggestedRegion,omitempty"`
	RegionError string           `json:"suggestedRegionError,omitempty"`
	DurationMs  int64            `json:"durationMs"`
}

func p9Diag(_ js.Value, args []js.Value) any {
	opts := p9DiagOptions{}
	if len(args) > 0 && args[0].Type() == js.TypeObject {
		if err := json.Unmarshal([]byte(jsJSON(args[0])), &opts); err != nil {
			return promiseReject(fmt.Errorf("p9Diag: options: %w", err))
		}
	}
	onEvent := js.Undefined()
	if len(args) > 1 && args[1].Type() == js.TypeFunction {
		onEvent = args[1]
	}
	return promise(func() ([]byte, error) {
		p9CancelFlag.Store(false)
		payload := runP9Diag(opts, onEvent)
		return json.Marshal(payload)
	})
}

func p9ReadDump(_ js.Value, args []js.Value) any {
	opts := p9DumpOptions{}
	if len(args) > 0 && args[0].Type() == js.TypeObject {
		if err := json.Unmarshal([]byte(jsJSON(args[0])), &opts); err != nil {
			return promiseReject(fmt.Errorf("p9ReadDump: options: %w", err))
		}
	}
	if len(args) < 3 || args[2].Type() != js.TypeFunction {
		return promiseReject(errors.New("p9ReadDump: onChunk callback is required"))
	}
	onEvent := js.Undefined()
	if args[1].Type() == js.TypeFunction {
		onEvent = args[1]
	}
	onChunk := args[2]
	return promise(func() ([]byte, error) {
		p9CancelFlag.Store(false)
		payload := runP9ReadDump(opts, onEvent, onChunk)
		return json.Marshal(payload)
	})
}

func p9Cancel(_ js.Value, _ []js.Value) any {
	p9CancelFlag.Store(true)
	return promise(func() ([]byte, error) {
		return []byte(`{"ok":true}`), nil
	})
}

func p9Emit(onEvent js.Value, kind string, v any) {
	if onEvent.Type() != js.TypeFunction {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	onEvent.Invoke(kind, string(b))
}

func p9Event(onEvent js.Value, level, tag, message string) {
	p9Emit(onEvent, "event", map[string]any{"level": level, "tag": tag, "message": message})
}

// p9OpenSession resolves the current device and insists on LOADER, where
// READ_LBA is the only way to see anything.
func p9OpenSession() (*rockusb.Session, rockusb.MediaMode, *p9Error) {
	if shell == nil {
		return nil, rockusb.ModeUnknown, &p9Error{Kind: "no-device", Message: "核心还没有绑定 USB 桥"}
	}
	sess, mode, err := shell.ReadSession()
	if err == nil {
		return sess, mode, nil
	}
	switch {
	case errors.Is(err, device.ErrNoDevice):
		return nil, mode, &p9Error{Kind: "no-device",
			Message: "没有连接设备：先用 USB-C 数据线连接平板，并在页面上授权 0x2207 设备", Detail: err.Error()}
	case errors.Is(err, device.ErrNotLoader):
		return nil, mode, &p9Error{Kind: "not-loader",
			Message: "设备当前是 MASKROM，READ_LBA 不可用：关机后按住 Vol+ 点一下电源进入 LOADER，或先做 Download Boot", Detail: err.Error()}
	default:
		return nil, mode, &p9Error{Kind: "device-read", Message: "打开设备失败", Detail: err.Error()}
	}
}

// p9DeviceEvidence fills the descriptor fields from the current `ld` listing.
func p9DeviceEvidence(mode rockusb.MediaMode) *p9Device {
	d := &p9Device{Mode: mode.String()}
	if shell == nil {
		return d
	}
	res := shell.Exec("ld", nil, "")
	if !res.OK {
		return d
	}
	d.DevNo = res.State.Current
	for _, info := range res.State.Devices {
		if d.DevNo != 0 && info.DevNo != d.DevNo {
			continue
		}
		d.DevNo = info.DevNo
		d.VendorID = info.VendorID
		d.ProductID = info.ProductID
		d.BCDUSB = info.BCDUSB
		d.BCDUSBHex = fmt.Sprintf("0x%04x", info.BCDUSB)
		d.BCDUSBLowBit = int(info.BCDUSB & 1)
		d.ProductName = info.ProductName
		d.SerialNumber = info.SerialNumber
		d.OfficialEmUsbType = info.OfficialEmUsbType
		d.OfficialMode = info.OfficialMode
		break
	}
	return d
}

func runP9Diag(opts p9DiagOptions, onEvent js.Value) *p9DiagPayload {
	started := time.Now()
	payload := &p9DiagPayload{PreliminaryRegion: lbdump.PreliminaryRegion()}
	failWith := func(e *p9Error) *p9DiagPayload {
		payload.OK = false
		payload.Error = e
		payload.DurationMs = time.Since(started).Milliseconds()
		p9Event(onEvent, "error", e.Kind, e.Message)
		return payload
	}

	sess, mode, oerr := p9OpenSession()
	if oerr != nil {
		return failWith(oerr)
	}
	defer shell.EndReadSession()

	payload.Device = p9DeviceEvidence(mode)
	p9Event(onEvent, "info", "connected", fmt.Sprintf("已连接设备（%s，bcdUSB %s，productName %q，serialNumber %q，官方 emUsbType %s），开始只读诊断",
		mode.String(), payload.Device.BCDUSBHex, payload.Device.ProductName, payload.Device.SerialNumber, payload.Device.OfficialMode))

	// READ_CAPABILITY says which loaders advertise READ_LBA / DirectLBA /
	// first-4M access; the bits are part of the P9 evidence.
	if cmd, ok := rockusb.CommandFor(rockusb.OpReadCapability); ok {
		r := sess.Exec(cmd)
		if r.OK {
			if cap, isCap := r.Decoded.(rockusb.Capability); isCap {
				payload.Capability = &cap
				p9Event(onEvent, "info", "capability",
					fmt.Sprintf("READ_CAPABILITY: %s [%s]", cap.Raw, joinStrings(cap.Flags)))
			}
		} else {
			p9Event(onEvent, "warn", "capability", fmt.Sprintf("READ_CAPABILITY 失败：%s", r.CodeName))
		}
	}
	if cmd, ok := rockusb.CommandFor(rockusb.OpTestUnitReady); ok {
		r := sess.Exec(cmd)
		payload.TestUnitReady = r.OK
	}

	reader := &sessionReader{session: sess}

	// 1) Probe the known LBAs.
	payload.Probes = diag.Probe(reader, diag.DefaultSpecs())
	for _, p := range payload.Probes {
		level := "info"
		if p.Status == diag.StatusEraseFill || p.Status == diag.StatusError {
			level = "warn"
		}
		p9Event(onEvent, level, "probe", diag.HumanStatus(p))
	}

	// 2) Measure the boundary unless the caller only wants the GPT.
	window := opts.WindowSectors
	if !opts.SkipSearch {
		scan, serr := diag.Scan(reader, diag.ScanOptions{
			MaxLBA:       opts.MaxSearchSectors,
			ProbeSectors: opts.ProbeSectors,
			LengthTests:  opts.LengthTests,
		})
		if serr != nil {
			p9Event(onEvent, "warn", "window", fmt.Sprintf("窗口探测失败：%v", serr))
		} else {
			payload.Scan = scan
			if scan.Boundary.BoundaryFound {
				p9Event(onEvent, "info", "window", fmt.Sprintf(
					"读窗口：LBA 0x%x 可读，LBA 0x%x 起返回 %s（窗口 %d 字节 / %.2f MiB）",
					scan.Boundary.LastReadableLBA, scan.Boundary.FirstFailingLBA,
					scan.Boundary.FirstFailingStatus, scan.Boundary.WindowBytes,
					float64(scan.Boundary.WindowBytes)/(1<<20)))
				if window == 0 || scan.Boundary.WindowSectors < window {
					window = scan.Boundary.WindowSectors
				}
			} else {
				p9Event(onEvent, "warn", "window", scan.Boundary.Note)
			}
		}
	}
	if window == 0 {
		window = gptdump.WindowSectors
	}
	if window < gptdump.ReservedSectors {
		window = gptdump.WindowSectors
	}

	// 3) Full GPT dump and the free runs inside that window.
	dump, gerr := gptdump.DumpGPT(reader, window)
	payload.GPT = dump
	if gerr != nil {
		payload.GPTError = &p9Error{Kind: gptdump.KindOf(gerr), Message: "读取设备 GPT 失败", Detail: gerr.Error()}
		p9Event(onEvent, "error", "gpt", gerr.Error())
	} else {
		p9Event(onEvent, "info", "gpt", fmt.Sprintf("GPT：%d 个分区（表来源 %s），窗口内空闲 %.1f MiB",
			len(dump.Entries), dump.TableSource, float64(dump.FreeBytesInWindow)/(1<<20)))
		if region, rerr := lbdump.SelectRegion(dump, lbdump.RegionOptions{}); rerr != nil {
			payload.RegionError = rerr.Error()
			p9Event(onEvent, "warn", "region", rerr.Error())
		} else {
			payload.Region = region
			p9Event(onEvent, "info", "region", fmt.Sprintf(
				"推荐的转储区间：LBA %d..%d（%d 字节，来源 %s）",
				region.LBA, region.LBA+region.Sectors-1, region.Bytes, region.Source))
		}
	}
	payload.OK = true
	payload.DurationMs = time.Since(started).Milliseconds()
	return payload
}

func runP9ReadDump(opts p9DumpOptions, onEvent, onChunk js.Value) *p9DumpPayload {
	started := time.Now()
	payload := &p9DumpPayload{}
	failWith := func(kind, message string, cause error) *p9DumpPayload {
		e := &p9Error{Kind: kind, Message: message}
		if cause != nil {
			e.Detail = cause.Error()
		}
		payload.OK = false
		payload.Error = e
		payload.DurationMs = time.Since(started).Milliseconds()
		p9Event(onEvent, "error", kind, message)
		return payload
	}

	sess, mode, oerr := p9OpenSession()
	if oerr != nil {
		return failWith(oerr.Kind, oerr.Message, errors.New(oerr.Detail))
	}
	defer shell.EndReadSession()
	payload.Device = p9DeviceEvidence(mode)
	reader := &sessionReader{session: sess}

	// Report where a dump should be (or would have been) so the page can show
	// it even when the read fails.
	window := gptdump.WindowSectors
	if dump, gerr := gptdump.DumpGPT(reader, window); gerr == nil {
		if region, rerr := lbdump.SelectRegion(dump, lbdump.RegionOptions{}); rerr == nil {
			payload.Region = region
		} else {
			payload.RegionError = rerr.Error()
		}
	}

	p9Event(onEvent, "info", "started", "开始读取低 LBA 转储（只读）")

	var loc *lbdump.Location
	var err error
	if opts.LBA > 0 {
		loc, err = lbdump.ReadAt(reader, opts.LBA)
	} else {
		sectors := opts.Sectors
		if sectors == 0 {
			sectors = lbdump.DefaultScanSectors
		}
		lastEmit := time.Time{}
		loc, err = lbdump.Scan(reader, lbdump.ScanOptions{Sectors: sectors, Cancelled: func() bool { return p9CancelFlag.Load() }}, func(p lbdump.ScanProgress) {
			if time.Since(lastEmit) < 200*time.Millisecond && p.Percent < 100 {
				return
			}
			lastEmit = time.Now()
			p9Emit(onEvent, "progress", map[string]any{
				"phase": "scan", "percent": p.Percent, "bytesDone": p.BytesRead,
				"bytesTotal": int64(p.TotalSectors) * lbdump.SectorSize, "current": p.LBA,
			})
		})
	}
	if err != nil {
		if p9CancelFlag.Load() {
			return failWith("cancelled", "已取消", nil)
		}
		return failWith(lbdump.KindOf(err), err.Error(), nil)
	}
	payload.Location = loc
	p9Event(onEvent, "info", "found", fmt.Sprintf(
		"在 LBA %d 找到 P9 转储：版本 %d，payload %d 字节，写入时间 %s",
		loc.LBA, loc.Header.Version, loc.Header.PayloadLen,
		time.Unix(int64(loc.Header.CreatedUnix), 0).UTC().Format(time.RFC3339)))
	if loc.Header.Truncated() {
		p9Event(onEvent, "warn", "truncated", "设备端为适配转储区间丢弃了部分日志；LBDUMP-INFO.txt 里有清单")
	}

	var done int64
	report, err := lbdump.Read(reader, loc, func(chunk []byte) error {
		if p9CancelFlag.Load() {
			return &lbdump.Error{Kind: "cancelled", Message: "已取消读取转储"}
		}
		cp := make([]byte, len(chunk))
		copy(cp, chunk)
		onChunk.Invoke(bytesToJS(cp))
		done += int64(len(cp))
		p9Emit(onEvent, "progress", map[string]any{
			"phase": "read", "percent": float64(done) / float64(loc.Header.PayloadLen) * 100,
			"bytesDone": done, "bytesTotal": int64(loc.Header.PayloadLen),
		})
		return nil
	})
	if err != nil {
		if p9CancelFlag.Load() {
			return failWith("cancelled", "已取消", nil)
		}
		return failWith(lbdump.KindOf(err), err.Error(), nil)
	}
	payload.Report = report
	payload.OK = true
	payload.DurationMs = time.Since(started).Milliseconds()
	p9Event(onEvent, "info", "done", fmt.Sprintf("转储读取完成：%d 字节，sha256 %s", report.Bytes, report.SHA256))
	return payload
}

func joinStrings(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}
