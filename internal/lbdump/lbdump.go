// Package lbdump reads and writes the P9 low-LBA debug-log dump.
//
// P9 exists because the loader can read only the first 32 MiB of the eMMC but
// holds the stateful logs far outside that window. The P9 debug image therefore
// writes the logs, as a small container, into an unallocated range inside the
// readable window; this package defines that container and the read side the
// page uses.
//
// Container layout (sector aligned, so READ_LBA can stream it):
//
//	byte 0..127   header (magic, version, flags, payload length, sha256, ...)
//	byte 128..511 zero padding
//	byte 512..    payload: gzip-compressed tar of the log tree
//
// Nothing here has a device write path on the reader side: the page only ever
// reads sectors. The write helper is used by the image's own collector
// (cmd/lbdumpd) and by the offline tests.
package lbdump

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strings"
)

const (
	// Magic is the first field of every container.
	Magic = "THORLBD1"
	// Version is the container version this package writes.
	Version = 1
	// HeaderBytes is the header size within the first sector.
	HeaderBytes = 128
	// PayloadOffset is where the payload begins (next sector boundary).
	PayloadOffset = 512
	// SectorSize is the rockusb addressing unit.
	SectorSize = 512
	// MaxPayloadBytes bounds what the reader will accept from a device, so a
	// corrupt length cannot turn into a multi-gigabyte transfer.
	MaxPayloadBytes = 64 << 20
	// FlagTruncated says the collector had to drop log files to fit.
	FlagTruncated uint32 = 1 << 0
)

// Header is the container header.
type Header struct {
	Version     uint32
	Flags       uint32
	PayloadLen  uint64
	PayloadHash [32]byte
	Capacity    uint64
	CreatedUnix uint64
	// BuildTag identifies the image that wrote the dump (e.g. "p9-debug").
	BuildTag string
}

// MarshalJSON renders the header with the payload hash as a hex string, so the
// page's report and the device's status file stay readable.
func (h Header) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version       uint32 `json:"version"`
		Flags         uint32 `json:"flags"`
		Truncated     bool   `json:"truncated"`
		PayloadLen    uint64 `json:"payloadLen"`
		PayloadSha256 string `json:"payloadSha256"`
		Capacity      uint64 `json:"capacity"`
		CreatedUnix   uint64 `json:"createdUnix"`
		BuildTag      string `json:"buildTag"`
	}{
		Version: h.Version, Flags: h.Flags, Truncated: h.Truncated(),
		PayloadLen: h.PayloadLen, PayloadSha256: h.PayloadSHA256(),
		Capacity: h.Capacity, CreatedUnix: h.CreatedUnix, BuildTag: h.BuildTag,
	})
}

// Truncated reports whether the collector dropped files.
func (h Header) Truncated() bool { return h.Flags&FlagTruncated != 0 }

// PayloadSHA256 is the hex sha256 of the payload the header declares.
func (h Header) PayloadSHA256() string { return hex.EncodeToString(h.PayloadHash[:]) }

// TotalBytes is the container size: one header sector plus the payload.
func (h Header) TotalBytes() uint64 { return PayloadOffset + h.PayloadLen }

// Error kinds surfaced to the page.
const (
	KindNoDump      = "no-dump"        // no container magic anywhere in the scanned range
	KindCorrupt     = "dump-corrupt"   // magic found but the header/sha256 does not verify
	KindTruncated   = "dump-truncated" // the payload is shorter than the header says
	KindUnsupported = "dump-unsupported"
	KindNoRegion    = "no-free-region"
	KindRead        = "device-read"
	KindInternal    = "internal"
)

// Error is the classified failure.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Message + ": " + e.Detail
	}
	return e.Message
}

func fail(kind, message string, cause error) *Error {
	e := &Error{Kind: kind, Message: message}
	if cause != nil {
		e.Detail = cause.Error()
	}
	return e
}

// KindOf extracts the error kind ("internal" for unknown errors).
func KindOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := err.(*Error); ok {
		return e.Kind
	}
	return KindInternal
}

// EncodeHeader lays a header into the first 512-byte sector (zero padded).
func EncodeHeader(h Header) ([]byte, error) {
	if h.Version == 0 {
		h.Version = Version
	}
	if len(h.BuildTag) > 32 {
		return nil, fmt.Errorf("lbdump: build tag %q is longer than 32 bytes", h.BuildTag)
	}
	if h.PayloadLen > MaxPayloadBytes {
		return nil, fmt.Errorf("lbdump: payload of %d bytes exceeds the %d byte limit", h.PayloadLen, MaxPayloadBytes)
	}
	sector := make([]byte, SectorSize)
	copy(sector[0:8], Magic)
	binary.LittleEndian.PutUint32(sector[8:12], h.Version)
	binary.LittleEndian.PutUint32(sector[12:16], h.Flags)
	binary.LittleEndian.PutUint64(sector[16:24], h.PayloadLen)
	copy(sector[24:56], h.PayloadHash[:])
	binary.LittleEndian.PutUint64(sector[56:64], h.Capacity)
	binary.LittleEndian.PutUint64(sector[64:72], h.CreatedUnix)
	copy(sector[72:104], []byte(h.BuildTag))
	binary.LittleEndian.PutUint32(sector[104:108], crc32.ChecksumIEEE(sector[0:104]))
	return sector, nil
}

// DecodeHeader parses and validates a header sector.
func DecodeHeader(b []byte) (Header, error) {
	if len(b) < HeaderBytes {
		return Header{}, fail(KindCorrupt, "转储头长度不足", fmt.Errorf("%d bytes", len(b)))
	}
	if string(b[0:8]) != Magic {
		return Header{}, fail(KindNoDump, "这个 LBA 上不是 P9 转储（magic 不符）", fmt.Errorf("got %q", printable(b[0:8])))
	}
	h := Header{
		Version:     binary.LittleEndian.Uint32(b[8:12]),
		Flags:       binary.LittleEndian.Uint32(b[12:16]),
		PayloadLen:  binary.LittleEndian.Uint64(b[16:24]),
		Capacity:    binary.LittleEndian.Uint64(b[56:64]),
		CreatedUnix: binary.LittleEndian.Uint64(b[64:72]),
		BuildTag:    strings.TrimRight(string(b[72:104]), "\x00"),
	}
	copy(h.PayloadHash[:], b[24:56])
	if h.Version != Version {
		return h, fail(KindUnsupported, fmt.Sprintf("不支持的转储版本 %d", h.Version),
			fmt.Errorf("this reader supports version %d", Version))
	}
	stored := binary.LittleEndian.Uint32(b[104:108])
	if got := crc32.ChecksumIEEE(b[:104]); got != stored {
		return h, fail(KindCorrupt, "转储头 CRC 不符（内容被改动或读到了错误的扇区）",
			fmt.Errorf("stored 0x%08X, computed 0x%08X", stored, got))
	}
	if h.PayloadLen > MaxPayloadBytes {
		return h, fail(KindCorrupt, "转储头声明的大小超出读取上限",
			fmt.Errorf("%d bytes > %d", h.PayloadLen, MaxPayloadBytes))
	}
	if h.Capacity > 0 && h.TotalBytes() > h.Capacity {
		return h, fail(KindCorrupt, "转储长度超出写入时声明的区间容量",
			fmt.Errorf("total %d > capacity %d", h.TotalBytes(), h.Capacity))
	}
	return h, nil
}

// Verify checks a fully read payload against the header.
func Verify(h Header, payload []byte) error {
	if uint64(len(payload)) != h.PayloadLen {
		return fail(KindTruncated, "转储内容不完整", fmt.Errorf("got %d of %d bytes", len(payload), h.PayloadLen))
	}
	sum := sha256.Sum256(payload)
	if !bytes.Equal(sum[:], h.PayloadHash[:]) {
		return fail(KindCorrupt, "转储 sha256 校验失败（内容被截断或损坏）",
			fmt.Errorf("stored %s, computed %s", h.PayloadSHA256(), hex.EncodeToString(sum[:])))
	}
	return nil
}

func printable(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c >= 32 && c < 127 {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('.')
		}
	}
	return sb.String()
}
