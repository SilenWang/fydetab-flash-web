package lbdump

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestP9ReaderSourcesNeverWrite keeps the P9 read path structurally read-only.
//
// The page must only ever see READ_LBA-shaped traffic: the diagnostic probe,
// the GPT dump and the low-LBA dump reader all live in these files, and none
// of them may name a write primitive. The device-side writer is deliberately
// in write.go / cmd/lbdumpd, which this list does not include.
func TestP9ReaderSourcesNeverWrite(t *testing.T) {
	files := []string{
		"read.go",
		"lbdump.go",
		"payload.go",
		"../diag/diag.go",
		"../gptdump/gptdump.go",
		"../../cmd/wasm/p9.go",
		"../../web/app/p9.js",
	}
	forbidden := []string{
		"WRITE_LBA", "OpWriteLBA", "WriteLBAs", "EraseLBA", "DownloadBoot",
		"bulkOut", "controlOut", "ufRun", "WriteAt(",
	}
	for _, name := range files {
		path := filepath.Join(name)
		data, err := os.ReadFile(path)
		if err != nil {
			// web/app/p9.js is written with the page work; a missing file is a
			// real failure once the module exists.
			if os.IsNotExist(err) {
				t.Fatalf("expected reader source %s: %v", path, err)
			}
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		for _, bad := range forbidden {
			if strings.Contains(text, bad) {
				t.Errorf("%s names the write primitive %q", name, bad)
			}
		}
	}
}
