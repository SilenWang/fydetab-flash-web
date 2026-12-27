// Package memdev is an in-memory block device used by the P9 tests.
//
// It models the two properties the loader really has, so the diagnostics and
// the dump reader are tested against them instead of against an array that
// always answers:
//
//   - reads outside Window answer the erase fill byte (0xCC) instead of data;
//   - writes land in the same backing bytes, so a container written by the
//     device-side collector can be read back by the reader.
//
// It is test infrastructure, not part of the page or the image.
package memdev

import (
	"fmt"
	"sync"
)

// SectorSize is the READ_LBA unit.
const SectorSize = 512

// Device is a byte-addressed block device with an optional read window.
type Device struct {
	Data []byte
	// Window is the first unreadable LBA: reads at or above it return Fill.
	// Zero means no window (a local file).
	Window uint64
	// Fill is the byte returned outside the window (0xCC on this loader).
	Fill byte

	mu        sync.Mutex
	reads     int
	readBytes int64
	writes    int
}

// New returns a zeroed device of sizeSectors sectors.
func New(sizeSectors uint64) *Device {
	return &Device{Data: make([]byte, sizeSectors*SectorSize), Fill: 0xCC}
}

// ReadLBAs returns sectors*512 bytes, replacing anything outside Window with
// the fill byte.
func (d *Device) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	if sectors <= 0 {
		return nil, fmt.Errorf("memdev: sector count %d", sectors)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	length := sectors * SectorSize
	out := make([]byte, length)
	off := int64(lba) * int64(SectorSize)
	if off < int64(len(d.Data)) {
		copy(out, d.Data[off:])
	} else if d.Window == 0 {
		return nil, fmt.Errorf("memdev: read [%d,+%d) is outside the %d-byte device", off, length, len(d.Data))
	}
	if d.Window > 0 {
		start := uint64(lba)
		end := start + uint64(sectors)
		if start >= d.Window {
			for i := range out {
				out[i] = d.Fill
			}
		} else if end > d.Window {
			for i := (d.Window - start) * SectorSize; i < uint64(length); i++ {
				out[i] = d.Fill
			}
		}
	}
	d.readBytes += int64(length)
	return out, nil
}

// WriteAt writes p at byte offset off, growing Data as needed.
func (d *Device) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("memdev: negative offset %d", off)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writes++
	need := off + int64(len(p))
	if need > int64(len(d.Data)) {
		grown := make([]byte, need)
		copy(grown, d.Data)
		d.Data = grown
	}
	copy(d.Data[off:], p)
	return len(p), nil
}

// FillRange sets sectors [lba, lba+sectors) to b (e.g. a partition payload).
func (d *Device) FillRange(lba, sectors uint64, b byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	start := lba * SectorSize
	end := (lba + sectors) * SectorSize
	for i := start; i < end && i < uint64(len(d.Data)); i++ {
		d.Data[i] = b
	}
}

// CopyAt copies data into the device at lba.
func (d *Device) CopyAt(lba uint64, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy(d.Data[lba*SectorSize:], data)
}

// Stats reports transfer counters.
func (d *Device) Stats() (reads int, readBytes int64, writes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads, d.readBytes, d.writes
}
