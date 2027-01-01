package uf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// Op is a rockusb opcode used by the write path. These are declared here, not
// in internal/rockusb, because that package's command table is the read-only
// allow-list that keeps the M1 page from ever writing flash.
//
// Values and CBW shapes are from rkdeveloptool's USB_OPERATION_CODE and
// CRKUsbComm::InitializeCBW (RKComm.h, RKComm.cpp:185-233).
type Op uint8

const (
	// OpTestUnitReady is reused by the state machine's "Test Device" phase.
	OpTestUnitReady Op = 0x00
	// OpReadLBA reads flash sectors: READ_LBA. It is a read command, but it
	// carries an address and a length, so it lives here next to WRITE_LBA
	// rather than in rockusb's address-free info-command table.
	OpReadLBA Op = 0x14
	// OpWriteLBA writes data to flash sectors: WRITE_LBA.
	OpWriteLBA Op = 0x15
	// OpEraseLBA erases flash sectors: ERASE_LBA.
	OpEraseLBA Op = 0x25
	// OpDeviceReset resets the device: DEVICE_RESET.
	OpDeviceReset Op = 0xFF
)

// Name is the rkdeveloptool API name, so a trace can be diffed against an
// upstream log without translation.
func (o Op) Name() string {
	switch o {
	case OpTestUnitReady:
		return "RKU_TestDeviceReady"
	case OpReadLBA:
		return "RKU_ReadLBA"
	case OpWriteLBA:
		return "RKU_WriteLBA"
	case OpEraseLBA:
		return "RKU_EraseLBA"
	case OpDeviceReset:
		return "RKU_DeviceReset"
	default:
		return fmt.Sprintf("UNKNOWN_OP_0x%02X", uint8(o))
	}
}

const (
	// SectorSize is the unit of every LBA in this protocol.
	SectorSize = 512
	// MaxTransferSectors is upstream's DEFAULT_RW_LBA: one WRITE_LBA data
	// stage carries at most 128 sectors (64 KiB). Larger writes are split.
	// It stays the default; Options.TransferSectors can raise the per-writer
	// ceiling up to MaxCBWTransferSectors.
	MaxTransferSectors = 128
	// MaxCBWTransferSectors is the protocol ceiling for one READ_LBA or
	// WRITE_LBA exchange: CBW usLength is a 16-bit field. At SectorSize 512
	// the largest transfer length (65535*512 = 33,553,920 B) still fits the
	// CBW's 32-bit transfer-length field, so this is the only cap needed.
	MaxCBWTransferSectors = 0xFFFF
	// probeMaxTransferSectors is the largest size the probe tries.
	probeMaxTransferSectors = 1024
	// MaxEraseSectors mirrors erase_partition in main.cpp: 1024*32 sectors
	// (16 MiB) per ERASE_LBA command.
	MaxEraseSectors = 1024 * 32
	// MaxLBA is the largest addressable sector: dwAddress is a DWORD.
	MaxLBA = 0xFFFFFFFF
	// ResetSubcodeNone is RST_NONE_SUBCODE.
	ResetSubcodeNone byte = 0
	// methodImage is RWMETHOD_IMAGE, the only write method upgrade_tool uses
	// for uf. RWMETHOD_LBA exists upstream for other flows.
	methodImage byte = 0
)

// EncodeCommandCBW renders the 31-byte CBW for one write-path command using
// the upstream default transfer limit (MaxTransferSectors). The writer uses
// encodeCommandCBW with its configured per-writer limit.
//
// The layout follows RKComm.h's packed CBW and InitializeCBW():
//
//	0..3   signature "USBC"
//	4..7   tag (CSW must echo it)
//	8..11  transfer length in bytes
//	12     flags (0x00 = host-to-device)
//	13     LUN
//	14     cbwcb length: 0x0a for WRITE_LBA/ERASE_LBA, 0x06 for TEST_UNIT_READY
//	       and DEVICE_RESET
//	15     opcode
//	16     ucReserved: RWMETHOD_IMAGE (write) / RST_NONE_SUBCODE (reset)
//	17..20 dwAddress: start LBA, big-endian
//	22..23 usLength: sector count, big-endian
//
// ERASE_LBA carries dwAddress/usLength but no data stage, so its transfer
// length stays zero.
func EncodeCommandCBW(tag uint32, op Op, lba uint32, sectors uint16, dataLength uint32, subCode byte) ([]byte, error) {
	return encodeCommandCBW(tag, op, lba, sectors, dataLength, subCode, MaxTransferSectors)
}

// encodeCommandCBW is EncodeCommandCBW with an explicit per-caller transfer
// ceiling. maxSectors is clamped to the CBW's 16-bit usLength range so a large
// configured value can never wrap or silently truncate a transfer.
func encodeCommandCBW(tag uint32, op Op, lba uint32, sectors uint16, dataLength uint32, subCode byte, maxSectors int) ([]byte, error) {
	if maxSectors <= 0 {
		maxSectors = MaxTransferSectors
	}
	if maxSectors > MaxCBWTransferSectors {
		maxSectors = MaxCBWTransferSectors
	}
	b := make([]byte, rockusb.CBWLength)
	binary.LittleEndian.PutUint32(b[0:4], rockusb.CBWSignature)
	binary.LittleEndian.PutUint32(b[4:8], tag)
	b[13] = 0 // LUN

	switch op {
	case OpReadLBA:
		if sectors == 0 {
			return nil, fmt.Errorf("uf: READ_LBA needs at least one sector")
		}
		if int(sectors) > maxSectors {
			return nil, fmt.Errorf("uf: READ_LBA of %d sectors exceeds the %d-sector transfer limit", sectors, maxSectors)
		}
		if err := validateTransferLength("READ_LBA", sectors, dataLength); err != nil {
			return nil, err
		}
		b[12] = rockusb.DirectionIn
		b[14] = 0x0a
		b[16] = subCode
		binary.LittleEndian.PutUint32(b[8:12], dataLength)
	case OpWriteLBA:
		if sectors == 0 {
			return nil, fmt.Errorf("uf: WRITE_LBA needs at least one sector")
		}
		if err := validateTransferLength("WRITE_LBA", sectors, dataLength); err != nil {
			return nil, err
		}
		if int(sectors) > maxSectors {
			return nil, fmt.Errorf("uf: WRITE_LBA of %d sectors exceeds the %d-sector transfer limit", sectors, maxSectors)
		}
		b[14] = 0x0a
		b[16] = subCode // RWMETHOD_IMAGE
		binary.LittleEndian.PutUint32(b[8:12], dataLength)
	case OpEraseLBA:
		if sectors == 0 {
			return nil, fmt.Errorf("uf: ERASE_LBA needs at least one sector")
		}
		if sectors > MaxEraseSectors {
			return nil, fmt.Errorf("uf: ERASE_LBA of %d sectors exceeds the %d-sector limit", sectors, MaxEraseSectors)
		}
		b[14] = 0x0a
		b[8] = 0 // no data stage
	case OpTestUnitReady, OpDeviceReset:
		if lba != 0 || sectors != 0 || dataLength != 0 {
			return nil, fmt.Errorf("uf: %s takes no address, length or data", op.Name())
		}
		b[14] = 0x06
		b[16] = subCode
	default:
		return nil, fmt.Errorf("uf: opcode 0x%02X is not part of the write path", uint8(op))
	}

	// dwAddress and usLength are big-endian on the wire; the transfer length
	// at b[8:12] stays little-endian. The loader answers CSW phase error (and
	// zero data) when either field is byte-swapped (SIL-515).
	binary.BigEndian.PutUint32(b[17:21], lba)
	binary.BigEndian.PutUint16(b[22:24], sectors)
	b[15] = byte(op) // cbwcb.ucOperCode
	return b, nil
}

// validateTransferLength enforces the two CBW fields a read/write command
// fills: dataLength must equal sectors*SectorSize, and that product must fit
// the 32-bit transfer-length field. The sector count itself is already a
// uint16, so it cannot exceed usLength.
func validateTransferLength(name string, sectors uint16, dataLength uint32) error {
	length := uint64(sectors) * SectorSize
	if length > math.MaxUint32 {
		return fmt.Errorf("uf: %s of %d sectors exceeds the 32-bit CBW transfer length", name, sectors)
	}
	if uint64(dataLength) != length {
		return fmt.Errorf("uf: %s data length %d does not match %d sectors", name, dataLength, sectors)
	}
	return nil
}

// Error is a write-path failure that carries the rkdeveloptool code plus the
// LBA it happened at, so a failed run can say which transfer to retry.
type Error struct {
	Code     rockusb.ErrorCode `json:"code"`
	CodeName string            `json:"codeName"`
	Op       Op                `json:"op"`
	OpName   string            `json:"opName"`
	Stage    string            `json:"stage"`
	LBA      uint32            `json:"lba"`
	Sectors  int               `json:"sectors"`
	Attempt  int               `json:"attempt"`
	Detail   string            `json:"detail"`
	Err      error             `json:"-"`
}

func (e *Error) Error() string {
	name := e.OpName
	if name == "" {
		name = e.Op.Name()
	}
	if e.Sectors > 0 {
		return fmt.Sprintf("%s: %s lba=0x%x sectors=%d (attempt %d): %s",
			CodeName(e.Code), name, e.LBA, e.Sectors, e.Attempt, e.Detail)
	}
	return fmt.Sprintf("%s: %s (attempt %d): %s", CodeName(e.Code), name, e.Attempt, e.Detail)
}

func (e *Error) Unwrap() error { return e.Err }

// CodeOf extracts the write-path error code, defaulting to ErrFailed so an
// unexpected Go error never looks like success.
func CodeOf(err error) rockusb.ErrorCode {
	if err == nil {
		return rockusb.ErrSuccess
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ErrCancelled
	}
	var werr *Error
	if errors.As(err, &werr) {
		return werr.Code
	}
	var terr *rockusb.TimeoutError
	if errors.As(err, &terr) {
		return rockusb.ErrTimeout
	}
	switch {
	case errors.Is(err, errStalled):
		return rockusb.ErrDeviceWriteFailed
	case errors.Is(err, errDisconnected):
		return rockusb.ErrDeviceReadFailed
	}
	return rockusb.ErrFailed
}

var (
	errStalled      = errors.New("usb transfer stalled")
	errDisconnected = errors.New("device disconnected")
)

func isTimeout(err error) bool {
	var terr *rockusb.TimeoutError
	return errors.As(err, &terr)
}

// isTransientTransferError reports whether err is a USB transfer error from
// the browser bridge ("A transfer error has occurred", "babble") that can be a
// one-off link glitch rather than a definitive device answer. STALL and CSW
// failures are device answers and are deliberately not matched here.
func isTransientTransferError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "transfer error") || strings.Contains(msg, "babble")
}

// isRetryableTransferError is the retry policy shared by read and write
// exchanges: timeouts and transient USB transfer errors get the configured
// extra attempts; everything else is returned to the caller immediately.
func isRetryableTransferError(err error) bool {
	return isTimeout(err) || isTransientTransferError(err)
}

// isUSBDisconnect reports whether err is the device disappearing from the bus
// (WebUSB "The device was disconnected." / "A transfer error has occurred.",
// or the simulator/replay disconnect sentinel). A STALL and a failed CSW are
// device answers, not disconnects, and must never trigger reconnect logic.
func isUSBDisconnect(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errDisconnected) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{"device was disconnected", "device disconnected", "transfer error", "babble"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func isCancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// tracer numbers transfers across the read session and the write path, so one
// log has one monotonic seq (the M1 shell does the same for its commands).
type tracer struct {
	seq int
	fn  func(rockusb.Transfer)
}

func (t *tracer) record(tr rockusb.Transfer) {
	if t == nil {
		return
	}
	t.seq++
	tr.Seq = t.seq
	if t.fn != nil {
		t.fn(tr)
	}
}

// writer issues write-path commands over one transport, with a per-transfer
// deadline and a timeout-only retry policy. It is the write counterpart of
// rockusb.Session, which deliberately refuses to send these opcodes.
type writer struct {
	transport  rockusb.Transport
	link       rockusb.Link
	timeout    time.Duration
	retries    int
	maxSectors int
	// readLimitSectors is the first LBA the loader cannot read back: at or
	// above it READ_LBA returns the erase fill even though writes work
	// (SIL-515). The probe uses it to tell a real mismatch from the window.
	readLimitSectors uint64
	tracer           *tracer
	now              func() time.Time
	tag              uint32

	// onLinkLost, when set, is called after a WRITE_LBA exchange fails with a
	// USB disconnect and the normal transfer retries are exhausted. It returns
	// nil once the transport has been replaced with the same device, and the
	// exchange is retried from its exact starting LBA. Only previously
	// confirmed exchanges are skipped.
	onLinkLost    func(ctx context.Context, lba uint32, sectors uint16, cause error) error
	reconnects    int
	maxReconnects int
}

func newWriter(t rockusb.Transport, link rockusb.Link, opts Options, tr *tracer) *writer {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	maxSectors := opts.TransferSectors
	if maxSectors <= 0 {
		maxSectors = MaxTransferSectors
	}
	if maxSectors > MaxCBWTransferSectors {
		maxSectors = MaxCBWTransferSectors
	}
	readLimit := opts.ReadLimitSectors
	if readLimit == 0 {
		readLimit = DefaultReadLimitSectors
	}
	maxReconnects := opts.MaxWriteReconnects
	if maxReconnects == 0 {
		maxReconnects = DefaultMaxWriteReconnects
	}
	return &writer{
		transport:        t,
		link:             link,
		timeout:          opts.Timeout,
		retries:          opts.Retries,
		maxSectors:       maxSectors,
		readLimitSectors: readLimit,
		tracer:           tr,
		now:              now,
		tag:              0x52534B00, // "RSK" + counter, same base as the read session
		maxReconnects:    maxReconnects,
	}
}

// limitSectors is the effective per-transfer sector ceiling. It is always in
// 1..MaxCBWTransferSectors so the uint16 conversion at the CBW boundary cannot
// wrap a large configured value.
func (w *writer) limitSectors() int {
	switch {
	case w.maxSectors <= 0:
		return MaxTransferSectors
	case w.maxSectors > MaxCBWTransferSectors:
		return MaxCBWTransferSectors
	default:
		return w.maxSectors
	}
}

func (w *writer) nextTag() uint32 {
	w.tag++
	return 0x52534B00 | (w.tag & 0xFF)
}

// WriteLBAs writes data at lba. data must be a whole number of sectors and is
// split into WRITE_LBA exchanges of at most the writer's sector limit
// (MaxTransferSectors unless Options.TransferSectors raised it).
func (w *writer) WriteLBAs(ctx context.Context, lba uint32, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if len(data)%SectorSize != 0 {
		return fmt.Errorf("uf: write of %d bytes is not a multiple of %d", len(data), SectorSize)
	}
	if end := uint64(lba) + uint64(len(data)/SectorSize); end > uint64(MaxLBA)+1 {
		return fmt.Errorf("uf: write at LBA 0x%x of %d sectors runs past the 32-bit LBA space", lba, len(data)/SectorSize)
	}

	limit := w.limitSectors()
	for off := 0; off < len(data); {
		n := len(data) - off
		if max := limit * SectorSize; n > max {
			n = max
		}
		sectors := uint16(n / SectorSize)
		start := lba + uint32(off/SectorSize)
		if err := w.command(ctx, OpWriteLBA, start, sectors, data[off:off+n]); err != nil {
			return err
		}
		off += n
	}
	return nil
}

// EraseLBAs erases sectors with ERASE_LBA, split into MaxEraseSectors commands.
func (w *writer) EraseLBAs(ctx context.Context, lba uint32, sectors uint64) error {
	if sectors == 0 {
		return nil
	}
	if end := uint64(lba) + sectors; end > uint64(MaxLBA)+1 {
		return fmt.Errorf("uf: erase at LBA 0x%x of %d sectors runs past the 32-bit LBA space", lba, sectors)
	}
	for done := uint64(0); done < sectors; done += MaxEraseSectors {
		n := sectors - done
		if n > MaxEraseSectors {
			n = MaxEraseSectors
		}
		if err := w.command(ctx, OpEraseLBA, lba+uint32(done), uint16(n), nil); err != nil {
			return err
		}
	}
	return nil
}

// ReadLBAs reads flash sectors with READ_LBA, split into the writer's sector
// limit (MaxTransferSectors by default). The runner uses it to identify the IDB
// already on the device before deciding whether to overwrite it.
func (w *writer) ReadLBAs(ctx context.Context, lba uint32, sectors int) ([]byte, error) {
	if sectors <= 0 {
		return nil, fmt.Errorf("uf: read of %d sectors is empty", sectors)
	}
	if end := uint64(lba) + uint64(sectors); end > uint64(MaxLBA)+1 {
		return nil, fmt.Errorf("uf: read at LBA 0x%x of %d sectors runs past the 32-bit LBA space", lba, sectors)
	}
	limit := w.limitSectors()
	var out []byte
	for done := 0; done < sectors; {
		n := sectors - done
		if n > limit {
			n = limit
		}
		data, err := w.readChunk(ctx, lba+uint32(done), uint16(n))
		if err != nil {
			return nil, err
		}
		out = append(out, data...)
		done += n
	}
	return out, nil
}

// probeTransferCandidates is the descending probe order: one accepted size is
// adopted immediately, and only a rejection makes the next smaller candidate
// worth trying. A read-back mismatch is confirmed first (re-read once, then
// rewrite once and re-read once); if it persists, that size is rejected and the
// next smaller candidate is still tried, so one flaky block cannot cost the
// whole speed-up. Every attempt is reset to MaxTransferSectors unless one is
// accepted, so a failed probe can never leak into later writes.
var probeTransferCandidates = []int{probeMaxTransferSectors, 512, 256}

// readable reports whether the loader can read the range back reliably: at or
// beyond ReadLimitSectors its READ_LBA answers with the erase fill (0xCC) even
// though writes there work (SIL-515).
func (w *writer) readable(lba uint32, sectors int) bool {
	return uint64(lba)+uint64(sectors) <= w.readLimitSectors
}

// probeTransferLimit tries each candidate on lba with a deterministic pattern,
// requiring both a successful CSW and a byte-for-byte read-back. It returns the
// adopted limit and every attempt it made. On rejection it keeps looking for a
// smaller accepted size; when no candidate is accepted, on cancellation, or on
// a read-back mismatch that survives confirmation, the writer is reset to
// MaxTransferSectors (128) so a failed probe can never leak into later writes.
//
// When lba lies outside the loader's READ_LBA window the read-back cannot
// verify the pattern (the device returns the erase fill there, SIL-515): the
// size is adopted on CSW success and the attempt detail says so, with the
// read-back mismatch summary kept for the log.
func (w *writer) probeTransferLimit(ctx context.Context, lba uint32, candidates []int) (int, []TransferLimitAttempt, error) {
	if len(candidates) == 0 {
		candidates = probeTransferCandidates
	}
	attempts := make([]TransferLimitAttempt, 0, len(candidates))
	reset := func() { w.maxSectors = MaxTransferSectors }
	for _, sectors := range candidates {
		if sectors < 1 || sectors > MaxCBWTransferSectors {
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors,
				Detail: fmt.Sprintf("outside the 1..%d sector protocol range", MaxCBWTransferSectors)})
			continue
		}
		w.maxSectors = sectors
		pattern := probePattern(sectors)
		if err := w.WriteLBAs(ctx, lba, pattern); err != nil {
			reset()
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, Detail: err.Error()})
			if isCancelled(err) || CodeOf(err) == ErrCancelled {
				return MaxTransferSectors, attempts, err
			}
			continue
		}
		got, err := w.ReadLBAs(ctx, lba, sectors)
		if err != nil {
			reset()
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, Detail: "read-back: " + err.Error()})
			if isCancelled(err) || CodeOf(err) == ErrCancelled {
				return MaxTransferSectors, attempts, err
			}
			continue
		}
		if bytes.Equal(got, pattern) {
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, OK: true})
			return sectors, attempts, nil
		}
		if !w.readable(lba, sectors) {
			// Known hardware limit, not a data error: READ_LBA outside the
			// window returns the erase fill even though the write landed. The
			// CSW was ok, so adopt the size on CSW only and keep the summary
			// for the log so the next run can tell this from a real mismatch.
			attempts = append(attempts, TransferLimitAttempt{
				Sectors: sectors, OK: true,
				Detail: fmt.Sprintf("读回在 READ_LBA 窗口（前 %d MiB）之外，只按 CSW 成功采用，未做读回校验：%s",
					w.readLimitSectors>>11, describeMismatch(pattern, got)),
			})
			return sectors, attempts, nil
		}
		confirmed, detail, cerr := w.confirmProbePattern(ctx, lba, sectors, pattern, got)
		if cerr != nil {
			reset()
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, Detail: detail})
			return MaxTransferSectors, attempts, cerr
		}
		if confirmed {
			attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, OK: true, Detail: detail})
			return sectors, attempts, nil
		}
		reset()
		attempts = append(attempts, TransferLimitAttempt{Sectors: sectors, Detail: detail})
	}
	reset()
	return MaxTransferSectors, attempts, nil
}

// confirmProbePattern re-checks a read-back mismatch before rejecting a probe
// size: re-read once (a stale answer can come back before the device finishes
// an internal flush), then rewrite the same pattern and read once more. It
// returns whether a later read matched, a detail naming the first mismatch (and
// which confirmation worked), and an error only when the run was cancelled.
func (w *writer) confirmProbePattern(ctx context.Context, lba uint32, sectors int, pattern, first []byte) (bool, string, error) {
	last := first
	detail := "读回不一致：" + describeMismatch(pattern, first)
	if got, err := w.ReadLBAs(ctx, lba, sectors); err != nil {
		if isCancelled(err) || CodeOf(err) == ErrCancelled {
			return false, "复读时被取消：" + err.Error(), err
		}
		detail = "复读失败：" + err.Error() + "；" + detail
	} else if bytes.Equal(got, pattern) {
		return true, "首次" + detail + "；复读一致", nil
	} else {
		last = got
		detail = "复读仍不一致：" + describeMismatch(pattern, got)
	}
	if err := w.WriteLBAs(ctx, lba, pattern); err != nil {
		if isCancelled(err) || CodeOf(err) == ErrCancelled {
			return false, "重写时被取消：" + err.Error(), err
		}
		return false, "重写失败：" + err.Error() + "；" + detail, nil
	}
	got, err := w.ReadLBAs(ctx, lba, sectors)
	if err != nil {
		if isCancelled(err) || CodeOf(err) == ErrCancelled {
			return false, "重写后读回被取消：" + err.Error(), err
		}
		return false, "重写后读回失败：" + err.Error() + "；" + describeMismatch(pattern, last), nil
	}
	if bytes.Equal(got, pattern) {
		return true, "重写后读回一致；首次不一致：" + describeMismatch(pattern, first), nil
	}
	return false, "复读与重写后仍不一致：" + describeMismatch(pattern, got), nil
}

// firstMismatch returns the first byte offset where got differs from want, or
// -1 when the two slices are equal.
func firstMismatch(want, got []byte) int {
	n := len(want)
	if len(got) < n {
		n = len(got)
	}
	for i := 0; i < n; i++ {
		if want[i] != got[i] {
			return i
		}
	}
	if len(want) != len(got) {
		return n
	}
	return -1
}

// describeMismatch renders what differed between the pattern written and the
// bytes read back: the first differing offset (with the two bytes there) and
// the sha256 of both sides. The offset separates a stale read at the start
// from corruption further in, and the hashes make two runs comparable.
func describeMismatch(want, got []byte) string {
	off := firstMismatch(want, got)
	if off < 0 {
		return "内容一致"
	}
	wantByte, gotByte := "eof", "eof"
	if off < len(want) {
		wantByte = fmt.Sprintf("0x%02x", want[off])
	}
	if off < len(got) {
		gotByte = fmt.Sprintf("0x%02x", got[off])
	}
	wsum := sha256.Sum256(want)
	gsum := sha256.Sum256(got)
	return fmt.Sprintf("首个不一致偏移 0x%x（want %d B 字节 %s，got %d B 字节 %s）；sha256 want=%s got=%s",
		off, len(want), wantByte, len(got), gotByte,
		hex.EncodeToString(wsum[:]), hex.EncodeToString(gsum[:]))
}

// probePattern is the deterministic payload the probe writes and reads back. It
// avoids 0xFF so a read-back of erased flash cannot accidentally match.
func probePattern(sectors int) []byte {
	data := make([]byte, sectors*SectorSize)
	for i := range data {
		data[i] = byte((i*7 + 3) % 251)
	}
	return data
}

// readChunk runs one READ_LBA exchange, retrying timeouts and transient USB
// transfer errors.
func (w *writer) readChunk(ctx context.Context, lba uint32, sectors uint16) ([]byte, error) {
	attempts := w.retries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		data, err := w.readExchange(ctx, lba, sectors, attempt)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !isRetryableTransferError(err) || attempt == attempts {
			return nil, err
		}
	}
	return nil, lastErr
}

func (w *writer) readExchange(ctx context.Context, lba uint32, sectors uint16, attempt int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, w.errFor(OpReadLBA, "cancel", lba, sectors, attempt, err)
	}
	length := int(sectors) * SectorSize
	cbw, err := encodeCommandCBW(w.nextTag(), OpReadLBA, lba, sectors, uint32(length), methodImage, w.limitSectors())
	if err != nil {
		return nil, &Error{Code: rockusb.ErrDeviceNotSupport, CodeName: rockusb.ErrDeviceNotSupport.String(),
			Op: OpReadLBA, OpName: OpReadLBA.Name(), Stage: "encode", LBA: lba, Sectors: int(sectors),
			Attempt: attempt, Detail: err.Error(), Err: err}
	}
	tag := binary.LittleEndian.Uint32(cbw[4:8])

	if err := w.bulkOut(ctx, OpReadLBA, "cbw", attempt, lba, sectors, cbw); err != nil {
		return nil, err
	}
	data, err := w.bulkIn(ctx, OpReadLBA, "data", attempt, lba, sectors, length)
	if err != nil {
		return nil, err
	}
	cswBytes, err := w.bulkIn(ctx, OpReadLBA, "csw", attempt, lba, sectors, rockusb.CSWLength)
	if err != nil {
		return nil, err
	}
	csw, err := rockusb.DecodeCSW(cswBytes)
	if err != nil {
		return nil, &Error{Code: rockusb.ErrCmdNotMatch, CodeName: rockusb.ErrCmdNotMatch.String(),
			Op: OpReadLBA, OpName: OpReadLBA.Name(), Stage: "csw", LBA: lba, Sectors: int(sectors),
			Attempt: attempt, Detail: err.Error(), Err: err}
	}
	if code := csw.Validate(tag); code != rockusb.ErrSuccess {
		return nil, &Error{Code: code, CodeName: code.String(),
			Op: OpReadLBA, OpName: OpReadLBA.Name(), Stage: "csw", LBA: lba, Sectors: int(sectors),
			Attempt: attempt, Detail: fmt.Sprintf("CSW tag=0x%08X status=0x%02X (want tag=0x%08X)", csw.Tag, csw.Status, tag)}
	}
	return data, nil
}

// Reset issues DEVICE_RESET (`rd`). The device drops off the bus afterwards.
func (w *writer) Reset(ctx context.Context) error {
	return w.command(ctx, OpDeviceReset, 0, 0, nil)
}

// command runs one exchange, retrying timeouts and transient USB transfer
// errors ("A transfer error has occurred" from the browser bridge). The retry
// repeats the whole CBW/data/CSW sequence: a timed out or interrupted transfer
// leaves the device with a half-consumed command, so re-sending it is the only
// way back to a known state. WRITE_LBA is idempotent for the same LBA and
// bytes. A STALL or a failed CSW is the device answering "no" and is never
// retried.
//
// When a WRITE_LBA still fails with a USB disconnect after those retries, and
// the runner supplied onLinkLost, the device may have reset and come back as
// the same LOADER. The callback waits for that short window; on success the
// same exchange is retried from its exact starting LBA (the failed chunk),
// while every earlier exchange was confirmed by its CSW and is never resent.
func (w *writer) command(ctx context.Context, op Op, lba uint32, sectors uint16, payload []byte) error {
	attempts := w.retries + 1
	if attempts < 1 {
		attempts = 1
	}
	for {
		var lastErr error
		for attempt := 1; attempt <= attempts; attempt++ {
			err := w.exchange(ctx, op, lba, sectors, payload, attempt)
			if err == nil {
				return nil
			}
			lastErr = err
			if !isRetryableTransferError(err) || attempt == attempts {
				break
			}
		}
		if op == OpWriteLBA && w.onLinkLost != nil && isUSBDisconnect(lastErr) {
			if w.reconnects < w.maxReconnects {
				w.reconnects++
				if rerr := w.onLinkLost(ctx, lba, sectors, lastErr); rerr != nil {
					return rerr
				}
				continue
			}
			// The device keeps dropping even after reconnecting the maximum
			// number of times: surface it as a transient failure, not silence.
			var werr *Error
			if errors.As(lastErr, &werr) {
				copy := *werr
				copy.Detail = fmt.Sprintf("%s（已自动重连 %d 次仍掉线，停止重试）", werr.Detail, w.reconnects)
				return &copy
			}
		}
		return lastErr
	}
}

func (w *writer) exchange(ctx context.Context, op Op, lba uint32, sectors uint16, payload []byte, attempt int) error {
	if err := ctx.Err(); err != nil {
		return w.errFor(op, "cancel", lba, sectors, attempt, err)
	}

	subCode := methodImage
	if op == OpDeviceReset {
		subCode = ResetSubcodeNone
	}
	cbw, err := encodeCommandCBW(w.nextTag(), op, lba, sectors, uint32(len(payload)), subCode, w.limitSectors())
	if err != nil {
		return &Error{Code: rockusb.ErrDeviceNotSupport, CodeName: rockusb.ErrDeviceNotSupport.String(),
			Op: op, OpName: op.Name(), Stage: "encode", LBA: lba, Sectors: int(sectors), Attempt: attempt,
			Detail: err.Error(), Err: err}
	}
	tag := binary.LittleEndian.Uint32(cbw[4:8])

	if err := w.bulkOut(ctx, op, "cbw", attempt, lba, sectors, cbw); err != nil {
		return w.errFor(op, "cbw", lba, sectors, attempt, err)
	}
	if len(payload) > 0 {
		if err := w.bulkOut(ctx, op, "data", attempt, lba, sectors, payload); err != nil {
			return w.errFor(op, "data", lba, sectors, attempt, err)
		}
	}
	cswBytes, err := w.bulkIn(ctx, op, "csw", attempt, lba, sectors, rockusb.CSWLength)
	if err != nil {
		return w.errFor(op, "csw", lba, sectors, attempt, err)
	}
	csw, err := rockusb.DecodeCSW(cswBytes)
	if err != nil {
		return &Error{Code: rockusb.ErrCmdNotMatch, CodeName: rockusb.ErrCmdNotMatch.String(),
			Op: op, OpName: op.Name(), Stage: "csw", LBA: lba, Sectors: int(sectors), Attempt: attempt,
			Detail: err.Error(), Err: err}
	}
	if code := csw.Validate(tag); code != rockusb.ErrSuccess {
		// A failed CSW is the device answering "no"; retrying the same bytes
		// cannot help, so this is not routed through the retry loop.
		return &Error{Code: code, CodeName: code.String(),
			Op: op, OpName: op.Name(), Stage: "csw", LBA: lba, Sectors: int(sectors), Attempt: attempt,
			Detail: fmt.Sprintf("CSW tag=0x%08X status=0x%02X (want tag=0x%08X)", csw.Tag, csw.Status, tag)}
	}
	return nil
}

func (w *writer) errFor(op Op, stage string, lba uint32, sectors uint16, attempt int, err error) *Error {
	code := rockusb.ErrDeviceWriteFailed
	switch {
	case isTimeout(err):
		code = rockusb.ErrTimeout
	case isCancelled(err):
		code = ErrCancelled
	case stage == "csw":
		code = rockusb.ErrDeviceReadFailed
	}
	return &Error{Code: code, CodeName: CodeName(code), Op: op, OpName: op.Name(), Stage: stage,
		LBA: lba, Sectors: int(sectors), Attempt: attempt, Detail: err.Error(), Err: err}
}

func (w *writer) bulkOut(ctx context.Context, op Op, stage string, attempt int, lba uint32, sectors uint16, data []byte) error {
	start := w.now()
	n, _, err := w.call(ctx, fmt.Sprintf("%s %s", op.Name(), stage), func() (int, []byte, error) {
		written, werr := w.transport.BulkOut(w.link.BulkOut, data)
		return written, nil, werr
	})
	entry := rockusb.Transfer{
		Kind: "bulk-out", Endpoint: int(w.link.BulkOut), Direction: "out",
		RequestType: -1, Request: -1, Value: -1, Index: -1,
		RequestedLength: len(data), Length: n, DataHex: hexLimit(data, 64),
		DurationMs: msSince(start, w.now()), Op: int(op), OpName: op.Name(),
		Stage: stage, Attempt: attempt,
	}
	if err != nil {
		entry.Status = "error"
		entry.Note = err.Error()
		w.tracer.record(entry)
		return err
	}
	if n != len(data) {
		entry.Status = "short"
		entry.Note = fmt.Sprintf("bytesWritten=%d want %d", n, len(data))
		w.tracer.record(entry)
		return fmt.Errorf("bulk OUT wrote %d of %d bytes", n, len(data))
	}
	entry.Status = "ok"
	if stage == "data" {
		entry.Note = fmt.Sprintf("lba=0x%x sectors=%d", lba, sectors)
	}
	w.tracer.record(entry)
	return nil
}

func (w *writer) bulkIn(ctx context.Context, op Op, stage string, attempt int, lba uint32, sectors uint16, length int) ([]byte, error) {
	start := w.now()
	_, data, err := w.call(ctx, fmt.Sprintf("%s %s", op.Name(), stage), func() (int, []byte, error) {
		b, rerr := w.transport.BulkIn(w.link.BulkIn, length)
		return len(b), b, rerr
	})
	entry := rockusb.Transfer{
		Kind: "bulk-in", Endpoint: int(w.link.BulkIn), Direction: "in",
		RequestType: -1, Request: -1, Value: -1, Index: -1,
		RequestedLength: length, Length: len(data), DataHex: hexLimit(data, 64),
		DurationMs: msSince(start, w.now()), Op: int(op), OpName: op.Name(),
		Stage: stage, Attempt: attempt,
	}
	if err != nil {
		entry.Status = "error"
		entry.Note = err.Error()
		w.tracer.record(entry)
		return nil, err
	}
	if len(data) < length {
		entry.Status = "short"
		entry.Note = fmt.Sprintf("got %d of %d bytes", len(data), length)
		w.tracer.record(entry)
		return nil, fmt.Errorf("bulk IN returned %d of %d bytes", len(data), length)
	}
	entry.Status = "ok"
	w.tracer.record(entry)
	return data, nil
}

// call runs one transport operation under the per-transfer deadline and the
// caller's context. On either timeout the pipe is aborted so the next attempt
// starts clean.
func (w *writer) call(ctx context.Context, what string, fn func() (int, []byte, error)) (int, []byte, error) {
	type outcome struct {
		n   int
		b   []byte
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		n, b, err := fn()
		done <- outcome{n, b, err}
	}()

	timer := time.NewTimer(w.timeout)
	defer timer.Stop()
	select {
	case out := <-done:
		return out.n, out.b, out.err
	case <-ctx.Done():
		_ = w.transport.Reset()
		return 0, nil, ctx.Err()
	case <-timer.C:
		_ = w.transport.Reset()
		return 0, nil, &rockusb.TimeoutError{What: what, Timeout: w.timeout}
	}
}

func hexLimit(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*3)
	for i, v := range b {
		if i > 0 {
			out = append(out, ' ')
		}
		out = append(out, digits[v>>4], digits[v&0x0f])
	}
	return string(out)
}

func msSince(start, end time.Time) float64 {
	return float64(end.Sub(start).Microseconds()) / 1000
}
