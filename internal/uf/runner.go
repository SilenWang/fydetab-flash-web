package uf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/gpt"
	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// Phase names. "ul", "gpt", "wl" and "rd" are the M2 dry-run stage names; "td",
// "chip" and "flash" are the pre-flight steps upgrade_tool runs before them,
// and "erase" is the explicit tail decision.
const (
	PhaseBoot  = "ul"
	PhaseTest  = "td"
	PhaseChip  = "chip"
	PhaseFlash = "flash"
	PhaseIDB   = "gpt"
	PhaseWrite = "wl"
	PhaseErase = "erase"
	PhaseReset = "rd"
	// PhaseGate is the local pre-write signature check; it is not an
	// upgrade_tool stage.
	PhaseGate = "gate"
)

// Write-recovery error categories. They separate a transient USB drop from a
// fatal device/transport answer so the page can tell the user what happened
// without swallowing the real error.
const (
	// CategoryWriteDeviceLost: the device vanished mid-WRITE_LBA and did not
	// return with the same LOADER descriptor within the short reconnect window.
	CategoryWriteDeviceLost = "write-device-lost"
	// CategoryWriteDeviceChanged: the device came back as a different
	// descriptor/mode (e.g. MASKROM or system ADB), so the write stopped.
	CategoryWriteDeviceChanged = "write-device-changed"
)

// Connector is the device side of a uf run. In the browser it is the WebUSB
// bridge; in tests and `uf --mock` it is an in-memory device. Open is called
// once at the start and again after Download Boot re-enumerates the device.
type Connector interface {
	Open(ctx context.Context) (rockusb.Transport, rockusb.Link, error)
	Close() error
}

// Source supplies image payload bytes at absolute file offsets. An *os.File
// over update.img is the real implementation; tests use a bytes.Reader.
type Source interface {
	ReadAt(p []byte, off int64) (int, error)
}

// Report is the JSON-friendly outcome of one run. It is returned even when the
// run fails, so a caller can log how far it got and where to resume.
type Report struct {
	Schema     string        `json:"schema"`
	Image      string        `json:"image"`
	StartedAt  time.Time     `json:"startedAt"`
	FinishedAt time.Time     `json:"finishedAt"`
	DurationMs float64       `json:"durationMs"`
	OK         bool          `json:"ok"`
	Cancelled  bool          `json:"cancelled,omitempty"`
	Phases     []PhaseReport `json:"phases"`
	Items      []ItemReport  `json:"items"`
	IDB        *IDBReport    `json:"idb,omitempty"`
	// GPT is the partition table this run wrote, Parameter the parameter block
	// replicated for the device to read. Both belong to the gpt stage.
	GPT       *GPTReport       `json:"gpt,omitempty"`
	Parameter *ParameterReport `json:"parameter,omitempty"`
	Erase     *EraseReport     `json:"erase,omitempty"`
	// TransferLimit records the explicit WRITE_LBA size probe when enabled;
	// nil on the default path so the report stays byte-for-byte unchanged.
	TransferLimit *TransferLimitReport `json:"transferLimit,omitempty"`
	// WriteRecovery records automatic reconnect/resume events after a transient
	// WRITE_LBA disconnect (SIL-1473).
	WriteRecovery *WriteRecoveryReport `json:"writeRecovery,omitempty"`
	Device        DeviceReport         `json:"device"`
	// Loader is the Download Boot blob's identity (source, sha256, build
	// date, chip check), recorded whether or not the device needed it.
	Loader *LoaderReport `json:"loader,omitempty"`
	// DB is set when Download Boot failed: the first-block/mid-transfer split
	// the operator needs, with the loader block index the BootROM rejected
	// (or "host-interface" when the call never left the page).
	DB           *DBFailReport `json:"dbFailure,omitempty"`
	Reset        bool          `json:"reset"`
	BytesWritten int64         `json:"bytesWritten"`
	BytesErased  int64         `json:"bytesErased"`
	TotalBytes   int64         `json:"totalBytes"`
	ChunkBytes   int64         `json:"chunkBytes"`
	TimeoutMs    int64         `json:"timeoutMs"`
	Retries      int           `json:"retries"`
	EraseMode    EraseMode     `json:"eraseMode"`
	NoReset      bool          `json:"noReset"`
	StartItem    string        `json:"startItem,omitempty"`
	Resumed      bool          `json:"resumed,omitempty"`
	Completed    []string      `json:"completedItems,omitempty"`
	Skipped      []string      `json:"skippedItems,omitempty"`
	NextItem     string        `json:"nextItem,omitempty"`
	Warnings     []string      `json:"warnings,omitempty"`
	Notes        []string      `json:"notes,omitempty"`
	Hint         string        `json:"hint,omitempty"`
	Error        *RunError     `json:"error,omitempty"`
}

// PhaseReport is one phase's outcome.
type PhaseReport struct {
	Phase      string  `json:"phase"`
	Name       string  `json:"name"`
	Bytes      int64   `json:"bytes"`
	DurationMs float64 `json:"durationMs"`
	Status     string  `json:"status"` // ok | skipped | failed | cancelled
	Note       string  `json:"note,omitempty"`
}

// ItemReport is one `wl` item's outcome.
type ItemReport struct {
	Name       string  `json:"name"`
	Partition  string  `json:"partition,omitempty"`
	TargetLBA  uint32  `json:"targetLba"`
	Bytes      int64   `json:"bytes"`
	Status     string  `json:"status"` // ok | skipped | failed | cancelled
	DurationMs float64 `json:"durationMs"`
}

// IDBReport records which byte model produced the gpt stage.
type IDBReport struct {
	LBA          uint32 `json:"lba"`
	Bytes        int64  `json:"bytes"`
	PlannedBytes int64  `json:"plannedBytes"`
	Model        string `json:"model"`
	Verified     bool   `json:"verified"`
	// Existing is what the device held at LBA 64 before this run: RKNS (New
	// IDB), RK28 (legacy) or empty.
	Existing string `json:"existing"`
	// ExistingMagic is the first four bytes as text/hex, and ExistingHeadHex
	// the first 32 bytes, so the old block can be compared after the fact.
	ExistingMagic    string `json:"existingMagic,omitempty"`
	ExistingHeadHex  string `json:"existingHeadHex,omitempty"`
	ExistingVerified bool   `json:"existingVerified"`
	// Overwritten is false when the run deliberately left the device's IDB
	// alone (the default for an existing, valid block).
	Overwritten bool `json:"overwritten"`
	// BackupPath/BackupHex record where the pre-write bytes went.
	BackupPath string `json:"backupPath,omitempty"`
	BackupHex  string `json:"backupHex,omitempty"`
}

// EraseReport records the explicit tail decision and what actually happened.
type EraseReport struct {
	Mode   EraseMode `json:"mode"`
	Tails  int       `json:"tails"`
	Bytes  int64     `json:"bytes"`
	Status string    `json:"status"`
	Detail string    `json:"detail,omitempty"`
}

// TransferLimitAttempt is one candidate size the WRITE_LBA probe tried.
type TransferLimitAttempt struct {
	Sectors int    `json:"sectors"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail,omitempty"`
}

// TransferLimitReport records how the WRITE_LBA transfer limit was chosen when
// Options.ProbeTransferLimit is enabled.
type TransferLimitReport struct {
	LBA             uint32                 `json:"lba"`
	InitialSectors  int                    `json:"initialSectors"`
	SelectedSectors int                    `json:"selectedSectors"`
	Fallback        bool                   `json:"fallback"`
	Attempts        []TransferLimitAttempt `json:"attempts,omitempty"`
}

// WriteRecoveryReport lists the automatic reconnect attempts made after a
// WRITE_LBA USB disconnect.
type WriteRecoveryReport struct {
	Events []WriteRecoveryEvent `json:"events"`
}

// WriteRecoveryEvent records one disconnect and what happened next. Outcome is
// resumed | device-lost | descriptor-changed | cancelled. ResumedLBA is the
// failed chunk's starting LBA, and ConfirmedBytes is how much of the current
// item the device had already confirmed with a successful CSW before it.
type WriteRecoveryEvent struct {
	Item              string  `json:"item,omitempty"`
	LBA               uint32  `json:"lba"`
	Sectors           int     `json:"sectors"`
	Cause             string  `json:"cause"`
	Outcome           string  `json:"outcome"`
	WaitedMs          float64 `json:"waitedMs"`
	ReconnectAttempts int     `json:"reconnectAttempts,omitempty"`
	Seen              string  `json:"seen,omitempty"`
	ResumedLBA        uint32  `json:"resumedLba,omitempty"`
	ConfirmedBytes    int64   `json:"confirmedBytes,omitempty"`
}

// DeviceReport is what the pre-flight phases learned from the device.
type DeviceReport struct {
	Mode           string            `json:"mode"`
	Chip           string            `json:"chip,omitempty"`
	ChipExpected   string            `json:"chipExpected,omitempty"`
	Flash          rockusb.FlashInfo `json:"flash"`
	FlashKnown     bool              `json:"flashKnown"`
	ReenumAttempts int               `json:"reenumAttempts,omitempty"`
	// Descriptor and boot policy evidence (SIL-1471): the values the official
	// bcdUSB-bit0 decision was made from, so a log is self-contained.
	BCDUSB            uint32 `json:"bcdUSB,omitempty"`
	ProductName       string `json:"productName,omitempty"`
	SerialNumber      string `json:"serialNumber,omitempty"`
	OfficialEmUsbType int    `json:"officialEmUsbType,omitempty"`
	OfficialMode      string `json:"officialMode,omitempty"`
	BootStrategy      string `json:"bootStrategy,omitempty"`
}

// LoaderReport is the identity of the loader a Download Boot would send, so a
// failed attempt can be compared with a known-good file after the fact. The
// build date is the field that separates the official v23 loader (2024-09-06)
// from the SDK's v1.06.111 (2022-06-28).
type LoaderReport struct {
	Source       string `json:"source"` // image | file
	Name         string `json:"name,omitempty"`
	Offset       int64  `json:"offset,omitempty"`
	Length       int64  `json:"length"`
	SHA256       string `json:"sha256,omitempty"`
	Version      string `json:"version,omitempty"`
	BuildTime    string `json:"buildTime,omitempty"`
	Chip         string `json:"chip,omitempty"`
	ChipExpected string `json:"chipExpected,omitempty"`
	// ChipCheck is ok | mismatch | unknown, the same vocabulary imageplan and
	// the page use.
	ChipCheck string `json:"chipCheck"`
	// NonImage marks a loader the user picked instead of the image's own.
	NonImage bool   `json:"nonImage,omitempty"`
	Checked  string `json:"checked,omitempty"`
}

// DBFailReport is the Download Boot failure split the operator sees:
// "first-block" means the BootROM received the loader's first data block and
// refused it (loader/image mismatch or a dirty power-on cycle, in that order),
// "mid-transfer" means the first block was accepted and a later one failed,
// and "host-interface" means the page's WebUSB call itself failed, so nothing
// was sent to the device at all.
type DBFailReport struct {
	Category  string `json:"category"`
	Index     int    `json:"index"`
	BlockName string `json:"blockName,omitempty"`
	Detail    string `json:"detail"`
}

// RunError is a failed run with the recovery information the UI needs: which
// item to resume from and what to tell the user.
type RunError struct {
	Code     rockusb.ErrorCode `json:"code"`
	CodeName string            `json:"codeName"`
	Phase    string            `json:"phase"`
	Item     string            `json:"item,omitempty"`
	// Category is the coarse classification the page switches on, e.g.
	// "first-block" / "mid-transfer" for a Download Boot failure or
	// "loader-chip-mismatch" when the loader was refused before transfer.
	Category  string   `json:"category,omitempty"`
	Op        int      `json:"op,omitempty"`
	LBA       uint32   `json:"lba,omitempty"`
	ResumeLBA uint32   `json:"resumeLba,omitempty"`
	Sectors   int      `json:"sectors,omitempty"`
	Attempt   int      `json:"attempt,omitempty"`
	Detail    string   `json:"detail"`
	Hint      string   `json:"hint,omitempty"`
	Completed []string `json:"completedItems,omitempty"`
	NextItem  string   `json:"nextItem,omitempty"`
	Err       error    `json:"-"`
}

func (e *RunError) Error() string {
	where := e.Phase
	if e.Item != "" {
		where += "/" + e.Item
	}
	if where == "" {
		return fmt.Sprintf("%s: %s", e.CodeName, e.Detail)
	}
	return fmt.Sprintf("%s: %s: %s", e.CodeName, where, e.Detail)
}

func (e *RunError) Unwrap() error { return e.Err }

// device couples the read-only M1 session with the write path over one
// transport. Both share a tracer, so a log has one transfer sequence.
type device struct {
	link  rockusb.Link
	read  *rockusb.Session
	write *writer
}

type runner struct {
	plan   *Plan
	src    Source
	conn   Connector
	opts   Options
	rep    *Report
	tracer *tracer

	dev  *device
	link rockusb.Link
	boot BootDecision

	loader []byte

	total        int64
	done         int64
	completed    []string
	skipped      map[string]bool
	currentItem  string
	phaseBytes   int64
	phaseStarted time.Time
	phaseName    string
	phaseCode    string
	phaseOpen    bool
	notes        []string
}

// Run executes a plan against a device. It returns the report even on failure;
// the error is a *RunError whenever the failure is attributable to a phase.
func Run(ctx context.Context, plan *Plan, src Source, conn Connector, opts Options) (*Report, error) {
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	if src == nil {
		return nil, errors.New("uf: nil image source")
	}
	if conn == nil {
		return nil, errors.New("uf: nil connector")
	}
	opts, warnings := opts.normalize()
	if opts.StartItem != "" {
		if _, ok := plan.Item(opts.StartItem); !ok {
			return nil, fmt.Errorf("uf: --resume-from item %q is not in the plan", opts.StartItem)
		}
	}

	r := &runner{
		plan:    plan,
		src:     src,
		conn:    conn,
		opts:    opts,
		tracer:  &tracer{fn: opts.Trace},
		skipped: map[string]bool{},
	}
	resuming := false
	if opts.StartItem != "" {
		for _, it := range plan.Items {
			if it.Name == opts.StartItem {
				resuming = true
				break
			}
			r.skipped[it.Name] = true
		}
	}

	rep := &Report{
		Schema:     "uf-report/1",
		Image:      plan.Image,
		StartedAt:  opts.now(),
		ChunkBytes: opts.ChunkSize,
		TimeoutMs:  opts.Timeout.Milliseconds(),
		Retries:    opts.Retries,
		EraseMode:  opts.EraseTail,
		NoReset:    opts.NoReset,
		StartItem:  opts.StartItem,
		Resumed:    resuming,
		Warnings:   append([]string(nil), warnings...),
	}
	rep.Warnings = append(rep.Warnings, plan.Warnings...)
	r.rep = rep

	if resuming {
		for _, it := range plan.Items {
			if r.skipped[it.Name] {
				rep.Skipped = append(rep.Skipped, it.Name)
			}
		}
	}

	err := r.run(ctx)

	rep.FinishedAt = opts.now()
	rep.DurationMs = msSince(rep.StartedAt, rep.FinishedAt)
	rep.OK = err == nil
	rep.Completed = append([]string(nil), r.completed...)
	rep.NextItem = ""
	rep.Notes = append(rep.Notes, r.notes...)
	if err != nil {
		var rerr *RunError
		if errors.As(err, &rerr) {
			rep.Error = rerr
			rep.NextItem = rerr.NextItem
			rep.Hint = rerr.Hint
			rep.Cancelled = rerr.Code == ErrCancelled
			rep.Completed = append([]string(nil), rerr.Completed...)
		} else {
			rep.Hint = err.Error()
		}
	}
	r.closeDevice()
	return rep, err
}

func (r *runner) run(ctx context.Context) error {
	// The loader check runs before the device is opened: a wrong loader must
	// be refused without sending a single byte.
	if err := r.checkLoaderPlan(); err != nil {
		return err
	}
	if err := r.checkSignatureGate(); err != nil {
		return err
	}
	if err := r.connect(ctx); err != nil {
		return err
	}
	if err := r.bootIfNeeded(ctx); err != nil {
		return err
	}
	if err := r.testDevice(ctx); err != nil {
		return err
	}
	if err := r.checkChip(ctx); err != nil {
		return err
	}
	if err := r.readFlashInfo(ctx); err != nil {
		return err
	}
	if r.opts.ProbeTransferLimit {
		if err := r.probeTransferLimit(ctx); err != nil {
			return err
		}
	}
	if err := r.gptStage(ctx); err != nil {
		return err
	}
	if r.opts.IDBOnly {
		return nil
	}
	if err := r.writeItems(ctx); err != nil {
		return err
	}
	if err := r.eraseTails(ctx); err != nil {
		return err
	}
	return r.reset(ctx)
}

// --- device plumbing --------------------------------------------------------

func (r *runner) connect(ctx context.Context) error {
	if err := r.openDevice(ctx); err != nil {
		return err
	}
	r.rep.Device.Mode = r.link.Mode.String()
	r.rep.Device.BCDUSB = r.link.BCDUSB
	r.rep.Device.ProductName = r.link.ProductName
	r.rep.Device.SerialNumber = r.link.SerialNumber
	r.boot = DecideBoot(r.link, r.plan.Loader != nil)
	r.rep.Device.OfficialEmUsbType = r.boot.OfficialEmUsbType
	r.rep.Device.OfficialMode = r.boot.OfficialMode
	r.rep.Device.BootStrategy = string(r.boot.Strategy)
	r.event(PhaseTest, "info", "", fmt.Sprintf("设备已连接：%s（VID 0x%04X, PID 0x%04X, bcdUSB 0x%04X, productName %q, serialNumber %q）",
		r.link.Mode, r.link.VendorID, r.link.ProductID, r.link.BCDUSB, r.link.ProductName, r.link.SerialNumber))
	r.event(PhaseBoot, "info", "", fmt.Sprintf("官方 emUsbType 判定：%s（%s）", r.boot.OfficialMode, r.boot.Reason))

	var total int64
	// The loader bytes are only part of the transfer total when the selected
	// strategy actually performs Download Boot.
	if r.plan.Loader != nil && r.boot.DownloadBoot {
		total += r.plan.Loader.Length
	}
	total += r.plan.IDB.Bytes
	total += r.plan.GPTBytes()
	total += r.plan.ParameterBytes()
	for _, it := range r.plan.Items {
		if r.skipped[it.Name] {
			continue
		}
		total += it.PaddedSize
	}
	if r.opts.EraseTail != EraseNone {
		for _, t := range r.plan.Tails {
			total += t.Bytes
		}
	}
	r.total = total
	r.rep.TotalBytes = total
	r.progress(PhaseTest, "", 0, 0, fmt.Sprintf("计划传输 %d 字节", total))
	return nil
}

func (r *runner) openDevice(ctx context.Context) error {
	tr, link, err := r.conn.Open(ctx)
	if err != nil {
		if isCancelled(err) {
			return r.fail("", "", ErrCancelled, "打开设备前被取消", cancelHint(), err)
		}
		return r.fail("", "", rockusb.ErrDeviceOpenFailed, fmt.Sprintf("打开设备失败: %v", err),
			"确认设备已连接并在浏览器里授权（0x2207）；裸 maskrom 需要先 Download Boot。", err)
	}
	r.link = link
	r.dev = r.newDevice(tr, link)
	return nil
}

func (r *runner) readOptions() rockusb.Options {
	readOpts := rockusb.Options{
		Timeout: r.opts.Timeout,
		Retries: r.opts.Retries,
		Trace:   r.tracer.record,
		Sleep:   r.opts.Sleep,
	}
	if r.opts.Now != nil {
		readOpts.Now = r.opts.Now
	}
	return readOpts
}

func (r *runner) newDevice(tr rockusb.Transport, link rockusb.Link) *device {
	return &device{
		link:  link,
		read:  rockusb.NewSession(tr, link, r.readOptions()),
		write: newWriter(tr, link, r.opts, r.tracer),
	}
}

func (r *runner) closeDevice() {
	r.dev = nil
	// Always tell the connector, even when r.dev is nil: it owns the host
	// session, and a run cancelled while waiting for the re-enumeration has
	// no device wrapper left but may still hold one from the last poll. Close
	// is idempotent (BridgeConnector.Close is a no-op without a session), and
	// leaving a session behind could poison the next open (SIL-1383).
	if r.conn != nil {
		_ = r.conn.Close()
	}
}

// --- pre-flight -------------------------------------------------------------

// checkLoaderPlan loads the Download Boot blob and runs the check upstream's
// download_boot() does not have: the loader's supportChip must match the
// image's chip. It touches no device, so a mismatch is refused before the first
// control transfer. On real hardware a mismatched loader is transmitted in full
// and then rejected at index 0, which looks exactly like a cable/port fault —
// that confusion is what this check exists to remove.
func (r *runner) checkLoaderPlan() error {
	if r.opts.IDBOnly && len(r.opts.IDBRaw) > 0 {
		// Recovery plan A writes the image's raw LBA-64 block; there is no
		// loader to parse or Download Boot with.
		return nil
	}
	lp := r.plan.Loader
	if lp == nil {
		return nil
	}
	data := lp.Bytes
	if len(data) == 0 {
		var err error
		data, err = r.readAt(lp.FileOffset, lp.Length)
		if err != nil {
			rerr := r.fail(PhaseBoot, "", rockusb.ErrFailed,
				fmt.Sprintf("读取镜像自带 loader 失败（offset 0x%x, %d B）: %v", lp.FileOffset, lp.Length, err),
				"确认镜像文件完整可读；镜像被移动或截断时不能继续写入。", err)
			rerr.Category = "loader-invalid"
			return rerr
		}
	}
	r.loader = data

	parsed, err := rockusb.ParseLoaderImage(data)
	if err != nil {
		rerr := r.fail(PhaseBoot, "", rockusb.ErrDeviceNotSupport,
			fmt.Sprintf("loader 无法解析: %v", err),
			"确认镜像里的 RKFW loader 是完整的 RKBOOT；镜像损坏时不要继续写入。", err)
		rerr.Category = "loader-invalid"
		return rerr
	}

	source := lp.Source
	if source == "" {
		source = "image"
	}
	report := &LoaderReport{
		Source:       source,
		Name:         lp.Name,
		Offset:       lp.FileOffset,
		Length:       int64(len(data)),
		SHA256:       lp.SHA256,
		Version:      parsed.VersionString(),
		BuildTime:    parsed.BuildTime.String(),
		Chip:         parsed.ChipName(),
		ChipExpected: r.plan.Chip,
		ChipCheck:    "unknown",
		NonImage:     lp.NonImage || source != "image",
	}
	if report.SHA256 == "" {
		sum := sha256.Sum256(data)
		report.SHA256 = hex.EncodeToString(sum[:])
	}

	if r.plan.Chip != "" {
		if err := parsed.CheckChip(r.plan.Chip); err != nil {
			report.ChipCheck = "mismatch"
			report.Checked = "refused before Download Boot"
			r.rep.Loader = report
			hint := "loader 必须与镜像来自同一份 update.img：镜像自带的 loader 在 RKFW 头的 loader offset 处，用它就不会错配。"
			if report.NonImage {
				hint = "当前用的是用户指定的 loader（非镜像自带）。改回“使用镜像自带 loader”再试；错配的 loader 会在 index 0 被 BootROM 拒收。"
			}
			rerr := r.fail(PhaseBoot, "", ErrLoaderMismatch, err.Error(), hint, err)
			rerr.Category = "loader-chip-mismatch"
			return rerr
		}
		report.ChipCheck = "ok"
		report.Checked = fmt.Sprintf("supportChip %s matches image %s", report.Chip, r.plan.Chip)
	} else {
		report.Checked = "image has no chip field; only the RK3588 parse check applied"
	}
	r.rep.Loader = report
	r.event(PhaseBoot, "info", "", fmt.Sprintf("loader 自检：%s · %d B · sha256 %s · 构建 %s · chip %s（%s）",
		source, report.Length, shortSHA(report.SHA256), report.BuildTime, report.Chip, report.ChipCheck))
	return nil
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12] + "…"
	}
	return s
}

func (r *runner) bootIfNeeded(ctx context.Context) error {
	if r.opts.IDBOnly {
		if r.link.Mode == rockusb.ModeMaskrom {
			return r.fail(PhaseBoot, "", rockusb.ErrDeviceNotSupport,
				"恢复 IDB 只能在 LOADER 模式进行（当前设备是 MASKROM）",
				"关机后按住 Vol+ 再点一下电源进入 LOADER，重新连接并授权设备后再点“恢复 IDB”。", nil)
		}
		r.rep.Notes = append(r.rep.Notes, "IDB-only 模式：设备已在 LOADER，跳过 Download Boot，只写 LBA 64 的 IDB")
		r.beginPhase(PhaseBoot, "LOADER direct write (IDB-only)")
		r.endPhase("ok", "IDB-only：不发送 Download Boot")
		return nil
	}
	if r.plan.Loader == nil {
		if r.link.Mode == rockusb.ModeMaskrom {
			return r.fail(PhaseBoot, "", rockusb.ErrDeviceNotSupport,
				"设备处于 MASKROM，但镜像没有 RKFW loader",
				"裸 RKAF 镜像无法从 maskrom 进入 LOADER：请用带 loader 的 update.img 整包。", nil)
		}
		r.event(PhaseBoot, "info", "", "镜像没有 RKFW loader：设备已在 LOADER，直接使用当前 loader 写入")
		return nil
	}

	// Official upgrade_tool classifies by bcdUSB bit 0 only (CRKScan::Wait:
	// emUsbType = 1 + (bcdUSB & 1)). Product/serial strings do not add or
	// remove the Download Boot step. The two branches are:
	//   - bit0=0 (emUsbType=1, MASKROM): Download Boot first;
	//   - bit0=1 (emUsbType=2, LOADER): write directly with the running usbplug.
	// The Vol+ LOADER in SIL-1469 STALLs the BootROM request at 0x0471 even
	// though it is already a LOADER; in that one case the transport is still
	// valid, so the runner records the deviation and falls back to a direct
	// write instead of retrying a known-bad control transfer.
	if !r.boot.DownloadBoot {
		r.rep.Notes = append(r.rep.Notes, r.boot.Reason)
		if r.boot.Strategy == BootStrategyLoaderDirectUnknown {
			r.rep.Warnings = append(r.rep.Warnings, "设备描述符缺少 bcdUSB：无法按官方 emUsbType 判定，已记录并按 LOADER 直接写")
		}
		r.event(PhaseBoot, "info", "", fmt.Sprintf("按官方 bcdUSB 语义跳过 Download Boot（%s）：直接使用当前 LOADER 写入", r.boot.Strategy))
		r.beginPhase(PhaseBoot, "LOADER direct write")
		r.endPhase("ok", r.boot.Reason)
		return nil
	}

	r.event(PhaseBoot, "info", "", fmt.Sprintf("设备当前为 %s：先 Download Boot 加载镜像自带 loader", r.link.Mode))
	r.beginPhase(PhaseBoot, "Download Boot")
	loader := r.loader
	if loader == nil {
		var err error
		loader, err = r.readAt(r.plan.Loader.FileOffset, r.plan.Loader.Length)
		if err != nil {
			return r.fail(PhaseBoot, "", rockusb.ErrFailed, fmt.Sprintf("读取 loader 失败: %v", err), "确认镜像文件完整可读。", err)
		}
		r.loader = loader
	}
	img, err := rockusb.ParseLoaderImage(loader)
	if err != nil {
		return r.fail(PhaseBoot, "", rockusb.ErrDeviceNotSupport, fmt.Sprintf("loader 无法解析: %v", err),
			"确认镜像里的 RKFW loader 是完整的 RKBOOT；工具不分发 loader。", err)
	}

	ulDone := int64(0)
	report, dbErr := r.dev.read.DownloadBoot(img, rockusb.DBOptions{
		Progress: func(ev rockusb.DBEvent) {
			switch ev.Kind {
			case "segment":
				r.event(PhaseBoot, "info", "", fmt.Sprintf("Download Boot 段 %s (0x%04X, %d B)", ev.Name, ev.Request, ev.Length))
			case "packet":
				ulDone += int64(ev.Length)
				if ulDone > r.plan.Loader.Length {
					ulDone = r.plan.Loader.Length
				}
				if r.done < ulDone {
					r.done = ulDone
				}
				r.progress(PhaseBoot, "", ulDone, r.plan.Loader.Length, "Download Boot")
			case "settle":
				r.event(PhaseBoot, "info", "", "等待设备重新枚举为 LOADER")
			}
		},
	})
	if dbErr != nil {
		code := rockusb.CodeOf(dbErr)
		classified := rockusb.AsDBError(dbErr)
		// A LOADER already answered on the bulk endpoints; if it STALLs the
		// BootROM-only 0x0471 at index 0 with zero bytes sent, the control
		// endpoint refuses it but the running usbplug is still usable. Official
		// bcdUSB-bit0 semantics predicted Download Boot here (bit0=0), so record
		// the contradiction and take the direct-write branch rather than
		// failing the user's only non-disassembly path (SIL-1471).
		if r.link.Mode == rockusb.ModeLoader && classified != nil &&
			classified.Category() == "first-block" && classified.Code == rockusb.ErrRequestFail {
			r.boot.DownloadBoot = false
			r.boot.Strategy = BootStrategyLoaderDirectFallback
			r.rep.Device.BootStrategy = string(BootStrategyLoaderDirectFallback)
			note := fmt.Sprintf("官方 emUsbType 判定为 %s（bcdUSB 0x%04X）应先 Download Boot，但运行中的 LOADER 在 0x0471 首包 STALL（0 字节）；已回退为 LOADER 直接写，使用设备当前 usbplug",
				r.boot.OfficialMode, r.link.BCDUSB)
			r.rep.Notes = append(r.rep.Notes, note)
			r.event(PhaseBoot, "warn", "", note)
			// The loader was not transferred, so remove it from the total.
			if r.plan.Loader.Length > 0 {
				r.total -= r.plan.Loader.Length
				r.rep.TotalBytes = r.total
				r.done = 0
				r.progress(PhaseBoot, "", 0, 0, "LOADER direct write")
			}
			r.endPhase("fallback", note)
			return nil
		}
		hint := "Download Boot 失败：确认设备处于 MASKROM 或 LOADER（官方工具对两种 0x0200 模式都先做 Download Boot）、loader 与芯片匹配，然后重新进一次 maskrom 再试。"
		if classified != nil {
			if classified.Hint() != "" {
				hint = classified.Hint()
			}
			// Split the two hardware-observed failures: the BootROM refusing
			// the loader's first data block (index 0) is a loader/power-cycle
			// problem, while a later failure is a transport problem.
			r.rep.DB = &DBFailReport{
				Category:  classified.Category(),
				Index:     classified.Index,
				BlockName: classified.BlockName,
				Detail:    classified.Detail,
			}
			rerr := r.fail(PhaseBoot, "", code, dbErr.Error(), hint, dbErr)
			rerr.Category = classified.Category()
			return rerr
		}
		return r.fail(PhaseBoot, "", code, dbErr.Error(), hint, dbErr)
	}
	// The loader transfer is complete once Download Boot settled: a loader file
	// may carry ENTRYLOADER segments that are not sent over the wire, so the
	// packet progress can be smaller than Loader.Length. Counting the phase as
	// done keeps the overall progress consistent with the planned total.
	if r.done < r.plan.Loader.Length {
		r.done = r.plan.Loader.Length
	}
	r.endPhase("ok", fmt.Sprintf("%d 段 / %d 包 / %d 字节", report.Segments, report.Packets, report.Bytes))

	// The previous transport is dead: the device re-enumerates as LOADER,
	// whether Download Boot started from MASKROM or from LOADER.
	r.closeDevice()
	return r.waitForLoader(ctx)
}

// waitForLoader polls the connector until the device comes back in LOADER mode.
func (r *runner) waitForLoader(ctx context.Context) error {
	// Tell the page immediately: the board has dropped off the bus to
	// re-enumerate, and the browser will need the user to re-authorise the new
	// USB instance before the next poll can open it. Waiting for the timeout
	// (or a disconnect event that may carry the wrong cause) wasted the whole
	// window (SIL-1383).
	r.eventTagged(PhaseBoot, "info", "", EventTagReenumWait,
		"设备正在重新枚举为 LOADER：请在页面提示中重新授权设备（选「Fuzhou Rockchip Electronics Company」的未知设备）")
	deadline := r.opts.now().Add(r.opts.ReenumTimeout)
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return r.fail(PhaseBoot, "", ErrCancelled, "等待设备重新枚举时被取消", cancelHint(), err)
		}
		tr, link, err := r.conn.Open(ctx)
		if err == nil {
			// Official CRKScan::Wait asks for RKUSB_MASKROM, which by its
			// bcdUSB-bit0 classification matches both a named LOADER (0x0200) and
			// a nameless re-enumerated loader. Accept either flashable mode; ADB
			// (2207:0006) is never returned by the connector.
			if link.Mode == rockusb.ModeLoader || link.Mode == rockusb.ModeMaskrom {
				r.link = link
				r.dev = r.newDevice(tr, link)
				r.rep.Device.Mode = link.Mode.String()
				r.rep.Device.ReenumAttempts = attempt
				r.eventTagged(PhaseBoot, "info", "", EventTagReenumDone,
					fmt.Sprintf("设备已重新枚举为 %s（第 %d 次尝试）", link.Mode, attempt))
				return nil
			}
			_ = r.conn.Close()
			if attempt == 1 {
				r.event(PhaseBoot, "warn", "", "设备仍报告 MASKROM：继续等待重新枚举")
			}
		}
		if !r.opts.now().Before(deadline) {
			return r.fail(PhaseBoot, "", rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("Download Boot 之后 %s 内没有看到可刷写的 LOADER/MASKROM 设备", r.opts.ReenumTimeout),
				"浏览器会撤销按实例的 USB 授权：点“授权设备”重新选择，然后重新运行；已写完的 item 不会被重写。如果设备列表里出现 Pid=0x0006、Mode=ADB，说明平板已经正常启动到系统（ADB），不是刷写模式：请彻底关机后重新进 LOADER 或按住主板 MASKROM/恢复键上电。", nil)
		}
		r.opts.sleep(r.opts.ReenumPoll)
	}
}

func (r *runner) testDevice(ctx context.Context) error {
	r.beginPhase(PhaseTest, "Test Device")
	cmd, ok := rockusb.CommandFor(rockusb.OpTestUnitReady)
	if !ok {
		return r.fail(PhaseTest, "", rockusb.ErrDeviceNotSupport, "TEST_UNIT_READY 不在只读命令表里", "", nil)
	}
	res := r.dev.read.Exec(cmd)
	if !res.OK {
		return r.fail(PhaseTest, "", res.Code, "TestDeviceReady 失败: "+res.Detail, readHint(res.Code), nil)
	}
	r.endPhase("ok", "TestDeviceReady")

	// Official upgrade_tool sets m_uiLBATimes=1 and calls RKU_TestDeviceReady;
	// the CSW residue's top byte is the shift it applies to the 16 KiB unit
	// transfer (RKU_TestDeviceReady returns bswap16(residue>>16), and
	// DownloadImage shifts m_uiLBATimes by its low byte = residue>>24). Adopt
	// the negotiated size, never below the upstream 128-sector default.
	if !r.opts.transferLimitExplicit {
		if sectors, ok := negotiatedTransferSectors(res.CSW); ok {
			r.dev.write.maxSectors = sectors
			r.event(PhaseTest, "info", "", fmt.Sprintf(
				"TestDeviceReady CSW residue 0x%08x：WRITE_LBA 块大小按官方 16 KiB<<shift 协商为 %d 扇区",
				res.CSW.Residue, sectors))
		}
	}
	return nil
}

// negotiatedTransferSectors reads the chunk-size shift official upgrade_tool
// takes from CRKUsbComm::RKU_TestDeviceReady's CSW residue. The device encodes
// the 16-bit shift word in residue bytes 2..3, and DownloadImage only uses the
// low byte of the byteswapped value, i.e. residue>>24. A zero residue (or zero
// shift) keeps the default 128 sectors; the result is clamped to the CBW's
// 16-bit sector count and never drops below MaxTransferSectors.
func negotiatedTransferSectors(csw *rockusb.CSW) (int, bool) {
	if csw == nil || csw.Residue == 0 {
		return 0, false
	}
	shift := int(csw.Residue >> 24)
	if shift == 0 {
		return 0, false
	}
	if shift > 15 {
		return MaxCBWTransferSectors, true
	}
	sectors := (16 * 1024 << uint(shift)) / SectorSize
	if sectors > MaxCBWTransferSectors {
		sectors = MaxCBWTransferSectors
	}
	if sectors < MaxTransferSectors {
		sectors = MaxTransferSectors
	}
	return sectors, true
}

func (r *runner) checkChip(ctx context.Context) error {
	r.beginPhase(PhaseChip, "Check Chip")
	cmd, _ := rockusb.CommandFor(rockusb.OpReadChipInfo)
	res := r.dev.read.Exec(cmd)
	if !res.OK {
		return r.fail(PhaseChip, "", res.Code, "读取芯片型号失败: "+res.Detail, readHint(res.Code), nil)
	}
	info, ok := res.Decoded.(rockusb.ChipInfo)
	if !ok {
		return r.fail(PhaseChip, "", rockusb.ErrFailed, fmt.Sprintf("芯片型号数据无法解码: %s", res.DataHex), "", nil)
	}
	r.rep.Device.Chip = info.Text
	r.rep.Device.ChipExpected = r.plan.Chip
	if r.plan.Chip == "" || r.opts.SkipChipCheck {
		r.endPhase("ok", fmt.Sprintf("设备芯片 %q（未与镜像比对）", info.Text))
		return nil
	}
	if !chipMatches(r.plan.Chip, info.Text) {
		return r.fail(PhaseChip, "", rockusb.ErrDeviceNotSupport,
			fmt.Sprintf("镜像芯片 %q 与设备 %q 不匹配", r.plan.Chip, info.Text),
			"换与机型匹配的镜像；不要继续写入。", nil)
	}
	r.endPhase("ok", fmt.Sprintf("设备芯片 %q 匹配镜像 %q", info.Text, r.plan.Chip))
	return nil
}

func (r *runner) readFlashInfo(ctx context.Context) error {
	r.beginPhase(PhaseFlash, "Get FlashInfo")
	cmd, _ := rockusb.CommandFor(rockusb.OpReadFlashInfo)
	res := r.dev.read.Exec(cmd)
	if !res.OK {
		return r.fail(PhaseFlash, "", res.Code, "读取 flash 信息失败: "+res.Detail, readHint(res.Code), nil)
	}
	info, ok := res.Decoded.(rockusb.FlashInfo)
	if !ok {
		return r.fail(PhaseFlash, "", rockusb.ErrFailed, fmt.Sprintf("flash 信息无法解码: %s", res.DataHex), "", nil)
	}
	r.rep.Device.Flash = info
	r.rep.Device.FlashKnown = info.FlashSizeSectors > 0

	if info.FlashSizeSectors == 0 {
		r.rep.Warnings = append(r.rep.Warnings, "设备没有报告 flash 容量：跳过目标 LBA 的边界检查")
		r.endPhase("ok", "设备未报告容量，跳过边界检查")
		return nil
	}

	sectors := flashSectors(info)
	for _, it := range r.plan.Items {
		if r.skipped[it.Name] {
			continue
		}
		end := uint64(it.TargetLBA) + uint64(it.PaddedSize/SectorSize)
		if end > sectors {
			return r.fail(PhaseFlash, it.Name, rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("item %q 写到 LBA 0x%x，超出 flash 容量 %d 扇区", it.Name, end, sectors),
				"检查 --flash-sectors 与镜像的分区表；不要写到容量之外。", nil)
		}
	}
	if r.plan.IDB.Bytes > 0 {
		end := uint64(r.plan.IDB.LBASector) + uint64(r.plan.IDB.Bytes/SectorSize)
		if end > sectors {
			return r.fail(PhaseFlash, "", rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("IDB 写到 LBA 0x%x，超出 flash 容量 %d 扇区", end, sectors),
				"IDB 的 LBA 64 约定待真机核对；确认设备容量。", nil)
		}
	}
	if r.plan.DiskKnown && r.plan.DiskSectors > 0 && r.plan.DiskSectors != sectors {
		warning := fmt.Sprintf("计划的磁盘大小 %d 扇区与设备的 %d 扇区不一致%s",
			r.plan.DiskSectors, sectors, derivedNote(r.plan.DiskDerived))
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseFlash, "warn", "", warning)
	}
	// The partition table itself owns the first and the last sectors of the
	// disk. A payload item there would overwrite the table this run writes, so
	// refuse before the first byte goes out.
	if r.plan.GPT != nil {
		if sectors < gpt.PrimarySectors+gpt.BackupSectors {
			return r.fail(PhaseFlash, "", rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("设备容量 %d 扇区放不下主/备分区表", sectors),
				"确认 Get FlashInfo 的返回值；不要在这种设备上写分区表。", nil)
		}
		primaryEnd := uint64(gpt.PrimarySectors)
		backupStart := sectors - gpt.BackupSectors
		for _, it := range r.plan.Items {
			if r.skipped[it.Name] {
				continue
			}
			start := uint64(it.TargetLBA)
			end := start + uint64(it.PaddedSize/SectorSize)
			if start < primaryEnd {
				return r.fail(PhaseFlash, it.Name, rockusb.ErrDeviceNotSupport,
					fmt.Sprintf("item %q 从 LBA 0x%x 开始，覆盖主分区表", it.Name, start),
					"分区表与数据互相覆盖：检查 parameter 与镜像的分区起点。", nil)
			}
			if end > backupStart {
				return r.fail(PhaseFlash, it.Name, rockusb.ErrDeviceNotSupport,
					fmt.Sprintf("item %q 写到 LBA 0x%x，覆盖备份分区表（LBA 0x%x 起）", it.Name, end, backupStart),
					"分区表与数据互相覆盖：检查 parameter 的分区大小与设备容量。", nil)
			}
		}
	}
	r.endPhase("ok", fmt.Sprintf("flash %d 扇区（%d MiB），目标 LBA 在范围内", sectors, info.FlashSizeBytes>>20))
	return nil
}

// probeTransferLimit negotiates the WRITE_LBA size on an explicitly enabled
// run. The probe writes its pattern to a safe LBA (Options.ProbeLBA, or the
// start of the first planned item large enough for the largest candidate), so
// the normal item write overwrites the probe bytes afterwards. Any rejection
// or cancellation resets the writer to the 128-sector default; a device that
// accepts no larger size simply continues at the default.
func (r *runner) probeTransferLimit(ctx context.Context) error {
	initial := r.dev.write.limitSectors()
	lba, ok := r.probeTransferLBA()
	if !ok {
		warning := fmt.Sprintf("WRITE_LBA 上限探测已开启，但计划里没有至少 %d 扇区的可写 item 作为安全探测区；保持 %d 扇区默认值",
			probeMaxTransferSectors, MaxTransferSectors)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseFlash, "warn", "", warning)
		r.rep.TransferLimit = &TransferLimitReport{InitialSectors: initial, SelectedSectors: initial, Fallback: true}
		return nil
	}
	selected, attempts, err := r.dev.write.probeTransferLimit(ctx, lba, probeTransferCandidates)
	fallback := selected == MaxTransferSectors
	r.rep.TransferLimit = &TransferLimitReport{
		LBA: lba, InitialSectors: initial, SelectedSectors: selected,
		Fallback: fallback, Attempts: attempts,
	}
	if err != nil {
		return r.fail(PhaseFlash, "", ErrCancelled, fmt.Sprintf("探测 WRITE_LBA 上限（LBA 0x%x）时被取消", lba), cancelHint(), err)
	}
	if fallback {
		detail := "没有候选通过 CSW + 读回校验"
		if len(attempts) > 0 {
			last := attempts[len(attempts)-1]
			if last.Detail != "" {
				detail = last.Detail
			}
		}
		warning := fmt.Sprintf("WRITE_LBA 上限探测未通过（LBA 0x%x: %s），已回退到 %d 扇区", lba, detail, selected)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseFlash, "warn", "", warning)
		return nil
	}
	last := TransferLimitAttempt{}
	if len(attempts) > 0 {
		last = attempts[len(attempts)-1]
	}
	if last.OK && last.Detail != "" {
		// Accepted on CSW only (the read-back landed outside the loader's
		// READ_LBA window), or a mismatch that a confirmation re-check fixed:
		// say which, so the log never claims a verification that did not
		// happen.
		warning := fmt.Sprintf("WRITE_LBA 上限探测通过：%d 扇区（LBA 0x%x）——%s", selected, lba, last.Detail)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.notes = append(r.notes, warning)
		r.event(PhaseFlash, "warn", "", warning)
		return nil
	}
	msg := fmt.Sprintf("WRITE_LBA 上限探测通过：%d 扇区（LBA 0x%x），后续写入按此上限分块", selected, lba)
	r.notes = append(r.notes, msg)
	r.event(PhaseFlash, "info", "", msg)
	return nil
}

// probeTransferLBA picks the scratch LBA for the probe: an explicit
// Options.ProbeLBA wins; otherwise the first non-skipped item that can hold the
// largest probe candidate is safe because that item is rewritten after probing.
//
// An item inside the loader's READ_LBA window (ReadLimitSectors, 32 MiB) is
// preferred so the probe can actually verify what it wrote. When no such item
// exists (a plan whose first large item sits above the window, which is the
// common layout for a big STATE partition) the first item that can hold the
// candidate is used anyway: writes there work, and READ_LBA beyond the window
// returns the erase fill, which the probe reports as "accepted on CSW only"
// instead of treating it as corruption (SIL-1383).
func (r *runner) probeTransferLBA() (uint32, bool) {
	if r.opts.ProbeLBA != 0 {
		return r.opts.ProbeLBA, true
	}
	limit := r.opts.ReadLimitSectors
	if limit == 0 {
		limit = DefaultReadLimitSectors
	}
	need := int64(probeMaxTransferSectors) * SectorSize
	var fallback uint32
	fallbackSet := false
	for _, it := range r.plan.Items {
		if r.skipped[it.Name] {
			continue
		}
		if it.PaddedSize < need {
			continue
		}
		if !fallbackSet {
			fallback = it.TargetLBA
			fallbackSet = true
		}
		if uint64(it.TargetLBA)+uint64(probeMaxTransferSectors) <= limit {
			return it.TargetLBA, true
		}
	}
	return fallback, fallbackSet
}

// --- gpt / wl / erase / rd --------------------------------------------------

// gptStage writes everything the partition table needs before the first payload
// sector: the parameter block (replicated), the GUID partition table built from
// it, and — only when the device does not already hold a usable one — the IDB.
//
// All three live in one phase because they are one decision: a device whose
// table cannot be trusted cannot be described by any of them alone.
func (r *runner) gptStage(ctx context.Context) error {
	if r.plan.IDB.Bytes == 0 && r.plan.GPT == nil {
		r.rep.Phases = append(r.rep.Phases, PhaseReport{Phase: PhaseIDB, Name: "Prepare/Download IDB, GPT and parameter", Status: "skipped",
			Note: "镜像没有 loader 也没有 parameter：gpt 阶段不适用"})
		r.notes = append(r.notes, "镜像既没有 RKFW loader 也没有 parameter 项：跳过 gpt 阶段。")
		return nil
	}

	r.beginPhase(PhaseIDB, "Prepare/Download IDB, GPT and parameter")
	idbBytes, err := r.writeIDB(ctx)
	if err != nil {
		return err
	}
	if r.opts.IDBOnly {
		note := "IDB 保留（未覆盖）"
		if idbBytes > 0 {
			note = fmt.Sprintf("IDB %d B", idbBytes)
		}
		r.endPhase("ok", note+"，读回校验通过；IDB-only：跳过 GPT、parameter、分区写入与复位")
		return nil
	}
	gptBytes, err := r.writeGPT(ctx)
	if err != nil {
		return err
	}
	parmBytes, err := r.writeParameter(ctx)
	if err != nil {
		return err
	}

	var done []string
	if idbBytes > 0 {
		done = append(done, fmt.Sprintf("IDB %d B", idbBytes))
	} else if r.plan.IDB.Bytes > 0 {
		done = append(done, "IDB 保留（未覆盖）")
	}
	if gptBytes > 0 {
		done = append(done, fmt.Sprintf("GPT %d B", gptBytes))
	}
	if parmBytes > 0 {
		done = append(done, fmt.Sprintf("parameter %d B", parmBytes))
	}
	r.endPhase("ok", strings.Join(done, "，")+"，读回校验通过")
	return nil
}

// writeIDB is the read-identify-rewrite decision for the block at LBA 64. It
// returns the bytes written (0 when the device's own block is kept).
func (r *runner) writeIDB(ctx context.Context) (int64, error) {
	if r.plan.IDB.Bytes == 0 {
		return 0, nil
	}
	rawIDB := len(r.opts.IDBRaw) > 0
	if rawIDB {
		if len(r.opts.IDBRaw)%IDBBlockSize != 0 {
			return 0, r.fail(PhaseIDB, "", ErrSignature,
				fmt.Sprintf("原始 IDB 长度 %d 不是 %d 的整数倍", len(r.opts.IDBRaw), IDBBlockSize),
				"确认 idb-rkns-lba64.bin 是镜像 LBA 64 起的完整扇区块。", nil)
		}
	} else {
		if r.plan.Loader == nil {
			return 0, r.fail(PhaseIDB, "", rockusb.ErrFailed, "计划有 IDB 阶段但缺少 loader 位置", "", nil)
		}
		if r.loader == nil {
			loader, err := r.readAt(r.plan.Loader.FileOffset, r.plan.Loader.Length)
			if err != nil {
				return 0, r.fail(PhaseIDB, "", rockusb.ErrFailed, fmt.Sprintf("读取 loader 失败: %v", err), "确认镜像文件完整可读。", err)
			}
			r.loader = loader
		}
	}

	lba := r.plan.IDB.LBASector
	if lba == 0 {
		lba = IDBDefaultLBA
	}

	// Read LBA 64 first. The device's own IDB is what its BootROM expects; the
	// two formats are not interchangeable (SIL-515 wrote an rk28-rc4 block over
	// an RKNS one and the board never booted).
	existing := make([]byte, 0, IDBProbeSectors*SectorSize)
	probe, probeErr := r.dev.write.ReadLBAs(ctx, lba, IDBProbeSectors)
	info := IDBInfo{Type: IDBTypeUnknown}
	if probeErr != nil {
		warning := fmt.Sprintf("读取设备 IDB（LBA %d）失败: %v；按“未知”处理", lba, probeErr)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseIDB, "warn", "", warning)
	} else {
		existing = probe
		info = IdentifyIDB(probe)
	}
	rep := &IDBReport{LBA: lba, PlannedBytes: r.plan.IDB.Bytes,
		Existing: string(info.Type), ExistingMagic: info.Magic,
		ExistingHeadHex: info.HeadHex, ExistingVerified: info.Verified}
	r.rep.IDB = rep
	r.event(PhaseIDB, "info", "", fmt.Sprintf(
		"设备现有 IDB：%s（magic %s）%s", info.Type, info.Magic, idbTypeNote(info)))

	// Decide whether to write at all.
	model := r.opts.IDB
	overwrite := r.opts.RewriteIDB
	switch {
	case rawIDB:
		// Recovery plan A (SIL-1749): write the image's own RKNS block back
		// to LBA 64. It never uses a byte model, so the SIL-515 failure (an
		// rk28 block over a New IDB) cannot repeat. An already valid device
		// IDB is still kept unless the caller explicitly asked to overwrite.
		if info.Verified && !r.opts.RewriteIDB {
			r.notes = append(r.notes, fmt.Sprintf(
				"设备 LBA %d 已有有效 IDB（%s）：按默认策略不重写。", lba, info.Type))
			r.event(PhaseIDB, "info", "", fmt.Sprintf(
				"设备已有有效 IDB（%s）：保留，不覆盖", info.Type))
			r.dropIDBBytes()
			return 0, nil
		}
		if info.Type == IDBTypeUnknown && !r.opts.RewriteIDB {
			return 0, r.fail(PhaseIDB, "", rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("LBA %d 有非 IDB 字节（magic %s），既不是 RKNS 也不是 RK28", lba, info.Magic),
				"确需写回镜像 IDB 时需显式确认（恢复操作会先记录原字节）。", nil)
		}
		overwrite = true
	case info.Verified && !r.opts.RewriteIDB:
		// Default: keep what the device already has.
		r.notes = append(r.notes, fmt.Sprintf(
			"设备 LBA %d 已有有效 IDB（%s）：按默认策略不重写，GPT 与 parameter 照常写入。", lba, info.Type))
		r.event(PhaseIDB, "info", "", fmt.Sprintf(
			"设备已有有效 IDB（%s）：保留，不覆盖；需要重建时加 --rewrite-idb", info.Type))
		r.dropIDBBytes()
		return 0, nil
	case info.Type == IDBTypeUnknown && !r.opts.RewriteIDB:
		hint := "先确认 LBA 64 上的内容；确需重建时加 --rewrite-idb（会先备份原字节）。"
		return 0, r.fail(PhaseIDB, "", rockusb.ErrDeviceNotSupport,
			fmt.Sprintf("LBA %d 有非 IDB 字节（magic %s），既不是 RKNS 也不是 RK28", lba, info.Magic), hint, nil)
	case info.Verified && r.opts.RewriteIDB:
		// Rebuild in the format the device uses, not in the model's default.
		m, err := ModelForType(info.Type)
		if err != nil {
			return 0, r.fail(PhaseIDB, "", rockusb.ErrDeviceNotSupport,
				fmt.Sprintf("设备 IDB 是 %s，无法用本工具重建", info.Type),
				"这台设备是 New IDB（RKNS）；本版本没有经过验证的 RKNS 写入实现，不要用 rk28-rc4 覆盖它。保留设备现有 IDB 即可。", err)
		}
		model = m
	}
	if !overwrite && info.Type != IDBTypeEmpty {
		overwrite = true // only reached for unknown+rewrite; keeps the flag honest
	}

	// Back up the bytes about to be overwritten, into the log and optionally a
	// file.
	if len(existing) > 0 {
		rep.BackupHex = info.HeadHex
		if path := r.opts.IDBBackupPath; path != "" {
			if err := os.WriteFile(path, existing, 0o644); err != nil {
				warning := fmt.Sprintf("IDB 备份写入 %s 失败: %v（日志里仍有前 32 字节 hex）", path, err)
				r.rep.Warnings = append(r.rep.Warnings, warning)
				r.event(PhaseIDB, "warn", "", warning)
			} else {
				rep.BackupPath = path
			}
		}
		r.event(PhaseIDB, "info", "", fmt.Sprintf(
			"覆盖前备份 IDB：%d B 原样保存在 %s；前 32 字节 %s",
			len(existing), orBackupFile(rep.BackupPath), info.HeadHex))
	}

	var (
		idb           []byte
		modelName     string
		modelVerified bool
	)
	if rawIDB {
		idb = append([]byte(nil), r.opts.IDBRaw...)
		modelName = ModelImageIDBRaw
		sum := sha256.Sum256(idb)
		r.event(PhaseIDB, "info", "", fmt.Sprintf(
			"方案A（SIL-1749）：写回镜像 LBA 64 的原始 RKNS IDB，%d 字节，sha256 %s，跳过模型重建",
			len(idb), hex.EncodeToString(sum[:8])))
	} else {
		in := LoaderInput{Container: r.loader}
		if parsed, err := rockusb.ParseLoaderImage(r.loader); err == nil {
			in.Parsed = parsed
		}
		var err error
		idb, err = model.Build(in)
		if err != nil {
			return 0, r.fail(PhaseIDB, "", rockusb.ErrFailed, fmt.Sprintf("准备 IDB 失败: %v", err), "", err)
		}
		modelName = model.Name()
		modelVerified = model.Verified()
		r.event(PhaseIDB, "info", "", fmt.Sprintf("Prepare IDB: model=%s verified=%t, %d B -> LBA %d（字节模型待真机核对）",
			model.Name(), model.Verified(), len(idb), lba))
	}
	if int64(len(idb)) != r.plan.IDB.Bytes {
		warning := fmt.Sprintf("IDB 实际 %d 字节，与 dry-run 计划的 %d 字节不一致（模型与计划可能脱节）", len(idb), r.plan.IDB.Bytes)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseIDB, "warn", "", warning)
	}

	rep.Bytes = int64(len(idb))
	rep.Model = modelName
	rep.Verified = modelVerified
	rep.Overwritten = overwrite

	if !r.opts.SkipSignatureCheck {
		if err := checkIDBMagic(idb); err != nil {
			return 0, r.fail(PhaseIDB, "", ErrSignature, err.Error(),
				"IDB 不是 New IDB（RKNS）；确认 ENTRYLOADER/RC4 模型，拒绝写入。", nil)
		}
	}
	itemDone := int64(0)
	if err := r.writeBuffer(ctx, PhaseIDB, "", lba, idb, &itemDone, int64(len(idb))); err != nil {
		return 0, err
	}
	if err := r.verifyReadback(lba, idb, 0, "IDB"); err != nil {
		return 0, err
	}
	r.event(PhaseIDB, "info", "", fmt.Sprintf(
		"%d 字节 IDB 写入 LBA %d（%s，原 IDB %s 已备份），读回一致", len(idb), lba, modelName, info.Type))
	return int64(len(idb)), nil
}

// dropIDBBytes keeps the run accounting honest when the IDB stage is skipped:
// the bytes were projected in connect() before the device was read.
func (r *runner) dropIDBBytes() {
	if r.plan.IDB.Bytes <= 0 {
		return
	}
	r.total -= r.plan.IDB.Bytes
	r.rep.TotalBytes -= r.plan.IDB.Bytes
	if r.total < 0 {
		r.total = 0
	}
	if r.rep.TotalBytes < 0 {
		r.rep.TotalBytes = 0
	}
}

func idbTypeNote(info IDBInfo) string {
	switch info.Type {
	case IDBTypeNew:
		return "（New IDB；本工具不会用 rk28-rc4 覆盖它）"
	case IDBTypeRK28:
		return "（legacy IDB，rk28-rc4 模型与之同源）"
	case IDBTypeEmpty:
		return "（空：没有可保留的块，将按所选模型写入）"
	default:
		return "（既非 RKNS 也非 RK28）"
	}
}

func orBackupFile(path string) string {
	if path == "" {
		return "（仅日志 hex）"
	}
	return path
}

func (r *runner) writeItems(ctx context.Context) error {
	if len(r.plan.Items) == 0 {
		r.rep.Phases = append(r.rep.Phases, PhaseReport{Phase: PhaseWrite, Name: "Download Firmware", Status: "skipped",
			Note: "计划里没有可写 item"})
		return nil
	}
	// Only payload item writes get the transient-disconnect recovery: their
	// chunks are addressed by item-relative LBA, so the exact failed chunk is
	// known and every earlier chunk was confirmed by a successful CSW.
	if r.dev != nil && r.dev.write != nil {
		w := r.dev.write
		w.onLinkLost = r.recoverWriteLink
		defer func() { w.onLinkLost = nil }()
	}
	for _, it := range r.plan.Items {
		if r.skipped[it.Name] {
			r.rep.Items = append(r.rep.Items, ItemReport{Name: it.Name, Partition: it.Partition,
				TargetLBA: it.TargetLBA, Status: "skipped"})
			continue
		}
		if err := ctx.Err(); err != nil {
			return r.fail(PhaseWrite, it.Name, ErrCancelled, fmt.Sprintf("写 item %q 前被取消", it.Name), cancelHint(), err)
		}

		r.currentItem = it.Name
		start := r.opts.now()
		r.beginPhase(PhaseWrite, it.Name)
		r.event(PhaseWrite, "info", it.Name, fmt.Sprintf("wl %s: %d 字节 -> LBA 0x%x (%s)",
			it.Name, it.PaddedSize, it.TargetLBA, partitionOrDash(it.Partition)))

		if err := r.writeItem(ctx, it); err != nil {
			r.rep.Items = append(r.rep.Items, ItemReport{Name: it.Name, Partition: it.Partition,
				TargetLBA: it.TargetLBA, Bytes: r.phaseBytes, Status: statusForErr(err),
				DurationMs: msSince(start, r.opts.now())})
			return err
		}
		r.completed = append(r.completed, it.Name)
		r.rep.Items = append(r.rep.Items, ItemReport{Name: it.Name, Partition: it.Partition,
			TargetLBA: it.TargetLBA, Bytes: it.PaddedSize, Status: "ok",
			DurationMs: msSince(start, r.opts.now())})
		r.endPhase("ok", fmt.Sprintf("%d 字节", it.PaddedSize))
		r.currentItem = ""
	}
	return nil
}

func (r *runner) writeItem(ctx context.Context, it Item) error {
	chunk := r.opts.ChunkSize
	itemDone := int64(0)
	for off := int64(0); off < it.PaddedSize; off += chunk {
		if err := ctx.Err(); err != nil {
			return r.fail(PhaseWrite, it.Name, ErrCancelled, fmt.Sprintf("写 item %q 时被取消（已写 %d/%d 字节）", it.Name, itemDone, it.PaddedSize), cancelHint(), err)
		}
		n := it.PaddedSize - off
		if n > chunk {
			n = chunk
		}
		buf, err := r.readAt(it.FileOffset+off, n)
		if err != nil {
			return r.fail(PhaseWrite, it.Name, rockusb.ErrFailed,
				fmt.Sprintf("读取 item %q 的 %d..%d 字节失败: %v", it.Name, off, off+n, err),
				"镜像文件可能被移动或截断。", err)
		}
		lba := it.TargetLBA + uint32(off/SectorSize)
		if err := r.dev.write.WriteLBAs(ctx, lba, buf); err != nil {
			var rerr *RunError
			if errors.As(err, &rerr) {
				return rerr
			}
			return r.writeFailure(PhaseWrite, it.Name, err)
		}
		r.done += n
		r.phaseBytes += n
		r.rep.BytesWritten += n
		itemDone += n
		r.progress(PhaseWrite, it.Name, itemDone, it.PaddedSize, "")
	}
	if err := r.verifyItemReadback(it); err != nil {
		return err
	}
	return nil
}

// recoverWriteLink waits a short window for the same LOADER descriptor to come
// back after a WRITE_LBA USB disconnect, reopens it, and lets the writer retry
// the exact failed chunk. A different descriptor/mode stops immediately; a
// timeout stops with CategoryWriteDeviceLost instead of swallowing the error.
func (r *runner) recoverWriteLink(ctx context.Context, lba uint32, sectors uint16, cause error) error {
	orig := r.link
	oldWriter := r.dev.write
	item := r.currentItem
	start := r.opts.now()
	timeout := r.opts.WriteReconnectTimeout
	deadline := start.Add(timeout)
	ev := WriteRecoveryEvent{Item: item, LBA: lba, Sectors: int(sectors), Cause: cause.Error()}
	r.event(PhaseWrite, "warn", item, fmt.Sprintf(
		"写入设备瞬断：LBA 0x%x 的 RKU_WriteLBA 失败（%v）。正在 %s 窗口内等待同一 LOADER 描述符（%s）回来；此前已由 CSW 确认的块不会重写",
		lba, cause, timeout, describeWriteLink(orig)))

	// The old USB instance is gone: release it before polling for the return.
	r.closeDevice()
	lastSeen := ""
	attempts := 0
	for {
		if err := ctx.Err(); err != nil {
			ev.Outcome = "cancelled"
			ev.WaitedMs = msSince(start, r.opts.now())
			ev.ReconnectAttempts = attempts
			ev.Seen = lastSeen
			r.recordWriteRecovery(ev)
			return r.fail(PhaseWrite, item, ErrCancelled, fmt.Sprintf("等待设备瞬断恢复时被取消（失败块 LBA 0x%x）", lba), cancelHint(), err)
		}
		attempts++
		tr, link, err := r.conn.Open(ctx)
		if err == nil {
			if !sameWriteDescriptor(orig, link) {
				seen := describeWriteLink(link)
				_ = r.conn.Close()
				ev.Outcome = "descriptor-changed"
				ev.WaitedMs = msSince(start, r.opts.now())
				ev.ReconnectAttempts = attempts
				ev.Seen = seen
				r.recordWriteRecovery(ev)
				detail := fmt.Sprintf("设备瞬断后以不同描述符/模式回来（期望 %s，实际 %s）；已停止写入，不把它当作同一设备继续",
					describeWriteLink(orig), seen)
				hint := "这是设备瞬断后变成了别的模式/描述符（例如 MASKROM 或系统 ADB），不是原来的 LOADER：已立即停止写入以免误刷。请让设备重新进入 LOADER 后再点「开始刷写」；此前已确认的块保持有效。"
				rerr := r.fail(PhaseWrite, item, rockusb.ErrDeviceWriteFailed, detail, hint, cause)
				rerr.Category = CategoryWriteDeviceChanged
				rerr.ResumeLBA = lba
				rerr.Op = int(OpWriteLBA)
				rerr.LBA = lba
				rerr.Sectors = int(sectors)
				return rerr
			}
			ev.Outcome = "resumed"
			ev.WaitedMs = msSince(start, r.opts.now())
			ev.ReconnectAttempts = attempts
			ev.Seen = describeWriteLink(link)
			ev.ResumedLBA = lba
			if it, ok := r.plan.Item(item); ok && lba >= it.TargetLBA {
				ev.ConfirmedBytes = int64(lba-it.TargetLBA) * SectorSize
			}
			r.recordWriteRecovery(ev)
			// Swap the transport under the writer that is currently inside
			// WriteLBAs, and give the read session the same new transport.
			oldWriter.transport = tr
			oldWriter.link = link
			r.link = link
			r.dev = &device{link: link, read: rockusb.NewSession(tr, link, r.readOptions()), write: oldWriter}
			msg := fmt.Sprintf(
				"设备瞬断恢复：同一 LOADER 描述符（%s）在 %.0f ms 后回来；从失败块起始 LBA 0x%x 续写（本项此前 %d 字节已由 RKU_WriteLBA CSW 确认，不重写）",
				describeWriteLink(link), ev.WaitedMs, lba, ev.ConfirmedBytes)
			r.event(PhaseWrite, "warn", item, msg)
			r.rep.Notes = append(r.rep.Notes, msg)
			return nil
		}
		lastSeen = err.Error()
		if !r.opts.now().Before(deadline) {
			break
		}
		r.opts.sleep(r.opts.WriteReconnectPoll)
	}
	ev.Outcome = "device-lost"
	ev.WaitedMs = msSince(start, r.opts.now())
	ev.ReconnectAttempts = attempts
	ev.Seen = lastSeen
	r.recordWriteRecovery(ev)
	if lastSeen == "" {
		lastSeen = "无（Open 没有返回设备）"
	}
	detail := fmt.Sprintf("设备瞬断：写入在 LBA 0x%x 失败后，%s 内没有以同一 LOADER 描述符回来（最后看到：%s）；已停止写入",
		lba, timeout, lastSeen)
	hint := "这是设备瞬断（USB 链接掉线），不是镜像校验或写入逻辑错误；已由 CSW 确认的块保持有效。重新让设备进入 LOADER 后再点「开始刷写」即可继续；不要误以为镜像坏了。"
	rerr := r.fail(PhaseWrite, item, rockusb.ErrDeviceWriteFailed, detail, hint, cause)
	rerr.Category = CategoryWriteDeviceLost
	rerr.ResumeLBA = lba
	rerr.Op = int(OpWriteLBA)
	rerr.LBA = lba
	rerr.Sectors = int(sectors)
	return rerr
}

func (r *runner) recordWriteRecovery(ev WriteRecoveryEvent) {
	if r.rep.WriteRecovery == nil {
		r.rep.WriteRecovery = &WriteRecoveryReport{}
	}
	r.rep.WriteRecovery.Events = append(r.rep.WriteRecovery.Events, ev)
}

// sameWriteDescriptor applies the SIL-1473 automatic-resume rule: the device
// must return as the same LOADER with identical VID/PID/bcdUSB/serial. A
// MASKROM or ADB device never matches.
func sameWriteDescriptor(orig, got rockusb.Link) bool {
	return orig.Mode == rockusb.ModeLoader && got.Mode == rockusb.ModeLoader &&
		orig.VendorID == got.VendorID && orig.ProductID == got.ProductID &&
		orig.BCDUSB == got.BCDUSB && orig.SerialNumber == got.SerialNumber
}

func describeWriteLink(l rockusb.Link) string {
	return fmt.Sprintf("%04x:%04x %s bcdUSB 0x%04x serial %q product %q",
		l.VendorID, l.ProductID, l.Mode, l.BCDUSB, l.SerialNumber, l.ProductName)
}

func (r *runner) eraseTails(ctx context.Context) error {
	if len(r.plan.Tails) == 0 {
		return nil
	}
	mode := r.opts.EraseTail
	var total int64
	for _, t := range r.plan.Tails {
		total += t.Bytes
	}
	if mode == EraseNone {
		r.event(PhaseErase, "warn", "", "擦除语义："+EraseNone.Describe())
		for _, t := range r.plan.Tails {
			r.event(PhaseErase, "warn", "", fmt.Sprintf("%s: LBA 0x%x 起 %d 字节未写入/未擦除，保留原内容", t.Partition, t.FirstLBA, t.Bytes))
		}
		r.rep.Erase = &EraseReport{Mode: mode, Tails: len(r.plan.Tails), Status: "skipped",
			Detail: "未覆盖区间保持原内容；是否擦除待真机核对"}
		r.notes = append(r.notes, fmt.Sprintf("未覆盖的分区尾部共 %d 字节未写入（--erase-tail=none）；STATE 等分区的剩余内容保留。", total))
		return nil
	}

	r.beginPhase(PhaseErase, "Erase uncovered tails")
	r.event(PhaseErase, "warn", "", "擦除语义："+mode.Describe())
	for _, t := range r.plan.Tails {
		if err := ctx.Err(); err != nil {
			return r.fail(PhaseErase, t.Partition, ErrCancelled, "擦除未覆盖区间时被取消", cancelHint(), err)
		}
		lba := uint32(t.FirstLBA)
		if mode == EraseLBA {
			if err := r.dev.write.EraseLBAs(ctx, lba, uint64(t.Bytes/SectorSize)); err != nil {
				return r.writeFailure(PhaseErase, t.Partition, err)
			}
			r.done += t.Bytes
			r.phaseBytes += t.Bytes
			r.rep.BytesErased += t.Bytes
			r.progress(PhaseErase, t.Partition, t.Bytes, t.Bytes, "ERASE_LBA")
			continue
		}
		// EraseFill: write 0xFF, which is what EraseEmmcByWriteLBA does.
		buf := make([]byte, r.opts.ChunkSize)
		for i := range buf {
			buf[i] = 0xFF
		}
		for off := int64(0); off < t.Bytes; off += r.opts.ChunkSize {
			n := t.Bytes - off
			if n > r.opts.ChunkSize {
				n = r.opts.ChunkSize
			}
			if err := r.dev.write.WriteLBAs(ctx, lba+uint32(off/SectorSize), buf[:n]); err != nil {
				return r.writeFailure(PhaseErase, t.Partition, err)
			}
			r.done += n
			r.phaseBytes += n
			r.rep.BytesErased += n
			r.progress(PhaseErase, t.Partition, off+n, t.Bytes, "0xFF fill")
		}
	}
	r.rep.Erase = &EraseReport{Mode: mode, Tails: len(r.plan.Tails), Bytes: total, Status: "ok",
		Detail: mode.Describe()}
	r.endPhase("ok", fmt.Sprintf("%d 字节（%s）", total, mode))
	return nil
}

func (r *runner) reset(ctx context.Context) error {
	if r.opts.NoReset {
		r.rep.Phases = append(r.rep.Phases, PhaseReport{Phase: PhaseReset, Name: "Reset device", Status: "skipped",
			Note: "--noreset: 跳过 rd"})
		r.notes = append(r.notes, "已跳过 rd（--noreset）：设备仍在 LOADER 态，需要手动复位或断电重启。")
		return nil
	}
	r.beginPhase(PhaseReset, "Reset device")
	if err := r.dev.write.Reset(ctx); err != nil {
		return r.writeFailure(PhaseReset, "", err)
	}
	r.rep.Reset = true
	r.endPhase("ok", "DEVICE_RESET (rd) 已发送")
	r.event(PhaseReset, "info", "", "设备会重新枚举（bcdUSB bit0=1 -> LOADER 实例消失）：浏览器授权可能失效，需要重新选择设备。")
	return nil
}

// --- helpers ----------------------------------------------------------------

func (r *runner) readAt(off, length int64) ([]byte, error) {
	if length < 0 {
		return nil, fmt.Errorf("negative length %d", length)
	}
	buf := make([]byte, length)
	n, err := r.src.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if int64(n) != length {
		return nil, fmt.Errorf("short read at offset 0x%x: %d of %d bytes", off, n, length)
	}
	return buf, nil
}

func (r *runner) checkSignatureGate() error {
	if r.opts.SkipSignatureCheck {
		return nil
	}
	r.beginPhase(PhaseGate, "Image signature pre-check")
	checked, err := checkPlanSignatures(r.src, r.plan.Items)
	if err != nil {
		return r.fail(PhaseGate, "", ErrSignature, err.Error(),
			"待写 item 的内容与分区类型不匹配；这通常是镜像偏移解析错误。拒绝写入。", err)
	}
	r.endPhase("ok", fmt.Sprintf("%d 个 item 签名匹配", checked))
	return nil
}

const readbackWindow = 4 << 10

// verifyItemReadback compares the first and last 4 KiB of an item with the
// source. Sending bytes successfully is not the same as the device holding
// them; this is the success criterion the state machine relies on.
func (r *runner) verifyItemReadback(it Item) error {
	if r.opts.SkipReadback {
		return nil
	}
	n := int64(readbackWindow)
	if it.PaddedSize < n {
		n = it.PaddedSize
	}
	ranges := []struct{ off, n int64 }{{0, n}}
	if it.PaddedSize > n {
		ranges = append(ranges, struct{ off, n int64 }{it.PaddedSize - n, n})
	}
	for _, rg := range ranges {
		if err := r.verifyRange(it, rg.off, rg.n); err != nil {
			return err
		}
	}
	r.event(PhaseWrite, "info", it.Name, fmt.Sprintf("读回校验 ok（首/尾 %d B）", n))
	return nil
}

func (r *runner) verifyRange(it Item, off, n int64) error {
	want, err := r.readAt(it.FileOffset+off, n)
	if err != nil {
		return r.fail(PhaseWrite, it.Name, rockusb.ErrFailed,
			fmt.Sprintf("读回校验时读取镜像 %s 失败: %v", it.Name, err), "确认镜像文件可读。", err)
	}
	lba := it.TargetLBA + uint32(off/SectorSize)
	have, clipped := r.readableSectors(uint64(lba), int(n/SectorSize))
	if have == 0 {
		warning := fmt.Sprintf(
			"读回跳过 %s offset=%d（LBA 0x%x）：设备 READ_LBA 在 32 MiB 以上返回擦除态，写入已执行但无法校验",
			it.Name, off, lba)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseWrite, "warn", it.Name, warning)
		return nil
	}
	if clipped {
		warning := fmt.Sprintf(
			"读回跳过 %s offset=%d 的窗口外部分：只校验前 %d 字节",
			it.Name, off, have*SectorSize)
		r.rep.Warnings = append(r.rep.Warnings, warning)
		r.event(PhaseWrite, "warn", it.Name, warning)
		n = int64(have) * int64(SectorSize)
		want = want[:n]
	}
	got, err := r.dev.read.ReadLBAs(lba, int(n/SectorSize))
	if err != nil {
		if CodeOf(err) == rockusb.ErrDeviceNotSupport {
			r.event(PhaseWrite, "warn", it.Name, "设备不支持 READ_LBA，跳过写后读回校验")
			return nil
		}
		return r.fail(PhaseWrite, it.Name, CodeOf(err), fmt.Sprintf("读回 %s 失败: %v", it.Name, err), "读回失败时不要继续写。", err)
	}
	if !bytes.Equal(got, want) {
		return r.fail(PhaseWrite, it.Name, ErrReadback,
			fmt.Sprintf("读回校验失败 %s offset=%d: flash 与镜像不一致", it.Name, off),
			"停止写入；设备内容与镜像不一致，先保留日志再排查。", nil)
	}
	return nil
}

func (r *runner) verifyReadback(lba uint32, data []byte, srcOff int64, label string) error {
	if r.opts.SkipReadback {
		return nil
	}
	if data == nil {
		return nil
	}
	got, err := r.dev.read.ReadLBAs(lba, len(data)/SectorSize)
	if err != nil {
		if CodeOf(err) == rockusb.ErrDeviceNotSupport {
			r.event(PhaseIDB, "warn", "", "设备不支持 READ_LBA，跳过 IDB 读回校验")
			return nil
		}
		return r.fail(PhaseIDB, "", CodeOf(err), fmt.Sprintf("读回 %s 失败: %v", label, err), "读回失败时不要继续写。", err)
	}
	if !bytes.Equal(got, data) {
		return r.fail(PhaseIDB, "", ErrReadback, fmt.Sprintf("读回校验失败 %s", label),
			"停止写入；IDB 写后内容与镜像不一致。", nil)
	}
	return nil
}

func (r *runner) writeBuffer(ctx context.Context, phase, item string, lba uint32, data []byte, itemDone *int64, itemTotal int64) error {
	for off := 0; off < len(data); off += int(r.opts.ChunkSize) {
		if err := ctx.Err(); err != nil {
			return r.fail(phase, item, ErrCancelled, "写入时被取消", cancelHint(), err)
		}
		n := len(data) - off
		if n > int(r.opts.ChunkSize) {
			n = int(r.opts.ChunkSize)
		}
		if err := r.dev.write.WriteLBAs(ctx, lba+uint32(off/SectorSize), data[off:off+n]); err != nil {
			return r.writeFailure(phase, item, err)
		}
		r.done += int64(n)
		r.phaseBytes += int64(n)
		r.rep.BytesWritten += int64(n)
		if itemDone != nil {
			*itemDone += int64(n)
		}
		r.progress(phase, item, *itemDone, itemTotal, "")
	}
	return nil
}

func (r *runner) writeFailure(phase, item string, err error) error {
	code := CodeOf(err)
	hint := writeHint(code)
	var werr *Error
	disconnect := isUSBDisconnect(err)
	if errors.As(err, &werr) && isUSBTransferErrorText(werr.Detail) {
		// The browser bridge reports a failed transferIn/transferOut as the
		// data stage of the merged write exchange, so the generic "bulk OUT"
		// wording would point at the wrong half of the exchange.
		hint = "USB 传输中断（transferIn/transferOut 报 transfer error 或设备已断开）：设备可能已掉线或复位。先检查线材、供电和是否经过 hub；之前完成的 item 不会重写。"
	}
	if disconnect {
		hint = "这是设备瞬断（USB 链接掉线），不是镜像校验或写入逻辑错误（若在 item 写入中已尝试自动重连，则已到窗口上限/设备仍未回到同一 LOADER）。已由 CSW 确认的块保持有效；重新让设备进入 LOADER 后再点「开始刷写」即可继续。"
	}
	rerr := r.fail(phase, item, code, err.Error(), hint, err)
	if disconnect {
		rerr.Category = CategoryWriteDeviceLost
	}
	if werr != nil {
		rerr.Op = int(werr.Op)
		rerr.LBA = werr.LBA
		if disconnect {
			rerr.ResumeLBA = werr.LBA
		}
		rerr.Sectors = werr.Sectors
		rerr.Attempt = werr.Attempt
	}
	return rerr
}

// isUSBTransferErrorText reports whether a stage error came from the browser's
// WebUSB transfer (as opposed to a CSW "no" or a protocol mismatch).
func isUSBTransferErrorText(detail string) bool {
	msg := strings.ToLower(detail)
	for _, marker := range []string{"transfer error", "babble", "device was disconnected", "device disconnected", "no device found"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (r *runner) fail(phase, item string, code rockusb.ErrorCode, detail, hint string, err error) *RunError {
	if r.phaseOpen {
		status := "failed"
		if code == ErrCancelled {
			status = "cancelled"
		}
		r.endPhase(status, shortDetail(detail))
	}
	next := ""
	writing := len(r.completed) > 0 || phase == PhaseWrite || phase == PhaseErase
	if writing {
		next = r.nextItem(item)
	}
	if next != "" && hint != "" {
		hint += " " + fmt.Sprintf("重新连接并重新授权后，用 --resume-from %s 续跑（页面再点「开始刷写」会自动从该项续刷）；已完成的 item 不会重写，失败的那个会从头重写。", next)
	}
	if code == ErrCancelled {
		hint = cancelHint() + "（已完成 " + fmt.Sprintf("%d", len(r.completed)) + " 个 item）"
		if next != "" {
			hint += fmt.Sprintf("；用 --resume-from %s 续跑。", next)
		}
	}
	return &RunError{
		Code: code, CodeName: CodeName(code), Phase: phase, Item: item,
		Detail: detail, Hint: hint, Completed: append([]string(nil), r.completed...),
		NextItem: next, Err: err,
	}
}

// nextItem is the first item that still has to be written: the failed one when
// the failure happened mid-item, otherwise the first uncompleted, unskipped
// item.
func (r *runner) nextItem(failed string) string {
	if failed != "" {
		done := false
		for _, name := range r.completed {
			if name == failed {
				done = true
				break
			}
		}
		if !done {
			return failed
		}
	}
	for _, it := range r.plan.Items {
		if r.skipped[it.Name] {
			continue
		}
		done := false
		for _, name := range r.completed {
			if name == it.Name {
				done = true
				break
			}
		}
		if !done {
			return it.Name
		}
	}
	return ""
}

func (r *runner) beginPhase(phase, name string) {
	r.phaseStarted = r.opts.now()
	r.phaseName = name
	r.phaseCode = phase
	r.phaseBytes = 0
	r.phaseOpen = true
	r.event(phase, "info", "", "开始 "+name)
}

func (r *runner) endPhase(status, note string) {
	if !r.phaseOpen {
		return
	}
	r.phaseOpen = false
	r.rep.Phases = append(r.rep.Phases, PhaseReport{
		Phase:      r.phaseCode,
		Name:       r.phaseName,
		Bytes:      r.phaseBytes,
		DurationMs: msSince(r.phaseStarted, r.opts.now()),
		Status:     status,
		Note:       note,
	})
}

func shortDetail(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

func (r *runner) progress(phase, item string, itemDone, itemTotal int64, note string) {
	p := Progress{
		Phase: phase, Item: item, Done: r.done, Total: r.total,
		ItemDone: itemDone, ItemTotal: itemTotal, Note: note,
	}
	if r.total > 0 {
		p.Percent = float64(r.done) / float64(r.total) * 100
		if p.Percent > 100 {
			p.Percent = 100
		}
	}
	r.opts.progress(p)
}

func (r *runner) event(phase, level, item, message string) {
	r.opts.event(Event{Phase: phase, Level: level, Item: item, Message: message})
}

// eventTagged emits an event the page can switch on by Tag, with the usual
// human-readable message kept for the log.
func (r *runner) eventTagged(phase, level, item, tag, message string) {
	r.opts.event(Event{Phase: phase, Level: level, Item: item, Tag: tag, Message: message})
}

func readHint(code rockusb.ErrorCode) string {
	switch code {
	case rockusb.ErrDeviceUnready:
		return "设备还没准备好：稍等后重试，或重新进入 LOADER。"
	case rockusb.ErrTimeout:
		return "设备没有响应（超时）：检查 USB 线与接口，必要时重新授权设备。"
	case rockusb.ErrDeviceNotSupport:
		return "设备不支持该命令：确认设备已经是 LOADER（先做 Download Boot）。"
	}
	return "设备可能已掉线：重新连接并重新授权后再试。"
}

func writeHint(code rockusb.ErrorCode) string {
	switch code {
	case rockusb.ErrTimeout:
		return "USB 传输超时（已按 --retries 重试）：检查线材/供电；设备可能已掉线。"
	case rockusb.ErrDeviceWriteFailed:
		return "bulk OUT 失败：设备可能拒绝了写入或已经掉线。"
	case rockusb.ErrDeviceReadFailed:
		return "读取 CSW 失败：设备没有回状态，通常表示已经掉线或复位。"
	case rockusb.ErrFailed:
		return "设备返回 CSW failed：该 LBA 不可写（超出分区/flash、只读或需要先擦除）。"
	case rockusb.ErrCmdNotMatch:
		return "CSW 与 CBW 不匹配：设备状态混乱，先复位/重新进入 LOADER 再试。"
	case ErrCancelled:
		return cancelHint()
	}
	return "写入失败：确认设备仍在 LOADER 且镜像与机型匹配。"
}

func cancelHint() string {
	return "运行已取消：设备未复位，仍停在 LOADER；已写入的 item 保持有效"
}

func statusForErr(err error) string {
	if isCancelled(err) {
		return "cancelled"
	}
	return "failed"
}

func partitionOrDash(name string) string {
	if name == "" {
		return "-"
	}
	return name
}

func derivedNote(derived bool) string {
	if derived {
		return "（计划用的是派生值：dry-run 未指定 --flash-sectors）"
	}
	return ""
}
