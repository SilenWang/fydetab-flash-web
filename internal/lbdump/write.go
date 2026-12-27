package lbdump

import (
	"crypto/sha256"
	"fmt"
)

// WriterAt is the only write primitive: a positioned write into the dump
// region. The page never has one; cmd/lbdumpd gets it from the block device.
type WriterAt interface {
	WriteAt(p []byte, off int64) (int, error)
}

// Write writes a container of one header sector plus payload.
func Write(w WriterAt, lba, capacityBytes uint64, payload []byte, tag string, createdUnix int64) (*Header, error) {
	if capacityBytes < PayloadOffset+uint64(len(payload)) {
		return nil, fail(KindNoRegion, "转储区间容量不足",
			fmt.Errorf("need %d bytes, region has %d", PayloadOffset+len(payload), capacityBytes))
	}
	sum := sha256.Sum256(payload)
	h := Header{
		Version:     Version,
		PayloadLen:  uint64(len(payload)),
		PayloadHash: sum,
		Capacity:    capacityBytes,
		CreatedUnix: uint64(createdUnix),
		BuildTag:    tag,
	}
	sector, err := EncodeHeader(h)
	if err != nil {
		return nil, fail(KindInternal, "编码转储头失败", err)
	}
	off := int64(lba * SectorSize)
	if _, err := w.WriteAt(sector, off); err != nil {
		return nil, fail(KindRead, "写转储头失败", err)
	}
	if _, err := w.WriteAt(payload, off+PayloadOffset); err != nil {
		return nil, fail(KindRead, "写转储 payload 失败", err)
	}
	return &h, nil
}
