package stateful

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
)

// FileReader exposes 512-byte sectors of an image file as an
// ext4.SectorReader. It is what lets the offline tests (and the `logexport`
// CLI) run the exact same reader code that the page runs against READ_LBA:
// same addressing, same block cache, same parsing.
//
// base is the byte offset of the partition inside the file, so the reader can
// be pointed at a whole chromiumos_image.bin (base = STATE FirstLBA*512) or at
// an extracted partition image (base = 0).
type FileReader struct {
	f    *os.File
	base int64
	size int64
	mu   sync.Mutex
	// Reads counts the transfers served, so a test can assert that the block
	// cache really did avoid re-reading.
	reads int
	bytes int64
}

// NewFileReader opens path and exposes the [base, size) range as sectors.
func NewFileReader(path string, base int64) (*FileReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if base < 0 || base > st.Size() {
		f.Close()
		return nil, fmt.Errorf("stateful: base offset %d is outside the %d-byte file", base, st.Size())
	}
	return &FileReader{f: f, base: base, size: st.Size() - base}, nil
}

// ReadLBAs reads sectors*512 bytes starting at sector lba, relative to base.
func (r *FileReader) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	if sectors <= 0 {
		return nil, fmt.Errorf("stateful: sector count %d", sectors)
	}
	off := int64(lba) * ext4.SectorSize
	length := int64(sectors) * ext4.SectorSize
	if off < 0 || off+length > r.size {
		return nil, fmt.Errorf("stateful: read [%d,+%d) is outside the %d-byte image",
			off, length, r.size)
	}
	buf := make([]byte, length)
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.f.ReadAt(buf, r.base+off)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if int64(n) != length {
		return nil, fmt.Errorf("stateful: short read (%d of %d bytes)", n, length)
	}
	r.reads++
	r.bytes += int64(n)
	return buf, nil
}

// Close releases the file.
func (r *FileReader) Close() error { return r.f.Close() }

// Reads returns how many READ_LBA-equivalent transfers were served.
func (r *FileReader) Reads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

// Bytes returns how many bytes were served.
func (r *FileReader) Bytes() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes
}

// OpenStatePartition locates STATE in an image file and returns the partition
// plus an ext4 session over it. The FileReader is closed automatically when
// the caller closes fs? No: fs has no Close. Callers keep the FileReader and
// close it themselves; this helper returns it for that purpose.
func OpenStatePartition(image string) (*Partition, *ext4.FS, *FileReader, error) {
	whole, err := NewFileReader(image, 0)
	if err != nil {
		return nil, nil, nil, err
	}
	part, err := LocateState(whole)
	if err != nil {
		whole.Close()
		return nil, nil, nil, err
	}
	fs, err := ext4.Open(whole, part.FirstLBA, ext4.Options{})
	if err != nil {
		whole.Close()
		return nil, nil, nil, AsError(err)
	}
	return part, fs, whole, nil
}
