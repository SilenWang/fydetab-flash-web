// Package ext4image builds small, real ext4 images for the P8 tests.
//
// The P8 reader is only worth trusting if it parses filesystems made by
// e2fsprogs, not filesystems written by the test that also reads them. These
// fixtures are created with mke2fs from the pixi environment (conda-forge
// puts it on Linux; on macOS the caller skips with a clear message) and copied
// from a source directory with `mke2fs -d`, which exercises nested
// directories, empty directories, symlinks, large files and names with spaces
// the same way a real mkfs would.
//
// Test-only by intent: nothing in the page imports this package.
package ext4image

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNoMkfs means mke2fs is not installed in this environment; tests should
// skip rather than fail.
var ErrNoMkfs = errors.New("ext4image: mke2fs is not available (install e2fsprogs; pixi provides it on linux-64)")

// Spec describes one fixture.
type Spec struct {
	// Dir is the source tree copied into the new filesystem.
	Dir string
	// SizeBytes is the filesystem size; it is rounded up to a whole block.
	SizeBytes int64
	// BlockSize defaults to 4096.
	BlockSize int
	// Features is passed to mke2fs -O, e.g. "^extent,^64bit,^metadata_csum"
	// for a legacy indirect-mapped filesystem.
	Features string
	// Label defaults to "STATE".
	Label string
	// UUID defaults to a fixed value so repeated builds are identical.
	UUID string
}

// Build writes one ext4 image into a temp file and returns its path.
func Build(dir string, sizeBytes int64, opts ...func(*Spec)) (string, error) {
	spec := Spec{Dir: dir, SizeBytes: sizeBytes, BlockSize: 4096, Label: "STATE", UUID: "12345678-1234-1234-1234-1234567890ab"}
	for _, opt := range opts {
		opt(&spec)
	}
	mkfs, err := exec.LookPath("mke2fs")
	if err != nil {
		return "", ErrNoMkfs
	}
	if spec.BlockSize < 1024 || spec.BlockSize > 65536 || spec.BlockSize&(spec.BlockSize-1) != 0 {
		return "", fmt.Errorf("ext4image: block size %d", spec.BlockSize)
	}
	blocks := (spec.SizeBytes + int64(spec.BlockSize) - 1) / int64(spec.BlockSize)
	if blocks < 64 {
		blocks = 64
	}

	f, err := os.CreateTemp("", "p8-ext4-*.img")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Truncate(blocks * int64(spec.BlockSize)); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}

	args := []string{
		"-q", "-F", "-t", "ext4",
		"-b", fmt.Sprint(spec.BlockSize),
		"-L", spec.Label,
		"-U", spec.UUID,
		"-I", "256",
		"-E", "lazy_itable_init=0,lazy_journal_init=0,hash_seed=12345678-1234-1234-1234-1234567890ab",
	}
	if spec.Features != "" {
		args = append(args, "-O", spec.Features)
	}
	if spec.Dir != "" {
		args = append(args, "-d", spec.Dir)
	}
	args = append(args, path, fmt.Sprint(blocks))

	cmd := exec.Command(mkfs, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		os.Remove(path)
		return "", fmt.Errorf("ext4image: mke2fs %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return path, nil
}

// WithBlockSize overrides the block size.
func WithBlockSize(size int) func(*Spec) {
	return func(s *Spec) { s.BlockSize = size }
}

// WithFeatures overrides mke2fs -O.
func WithFeatures(features string) func(*Spec) {
	return func(s *Spec) { s.Features = features }
}

// WithLabel overrides the volume label.
func WithLabel(label string) func(*Spec) {
	return func(s *Spec) { s.Label = label }
}

// WriteLogTree creates the source tree the tests copy into a fixture. It
// mirrors what the P7/P7b hook writes (logs/chrome, logs/ui, logs/system,
// logs/upstart, crash/) plus the shapes a real stateful partition can contain:
// an empty directory, a deep chain, a large file and symlinks.
func WriteLogTree(root string) error {
	dirs := []string{
		"thoriumos-debug-logs/logs/chrome",
		"thoriumos-debug-logs/logs/ui",
		"thoriumos-debug-logs/logs/system",
		"thoriumos-debug-logs/logs/upstart",
		"thoriumos-debug-logs/crash/chrome",
		"thoriumos-debug-logs/empty-dir",
		"thoriumos-debug-logs/deep/a/b/c/d",
		"thoriumos-debug-logs/logs/system/power_manager",
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return err
		}
	}
	files := map[string]string{
		"thoriumos-debug-logs/logs/chrome/chrome":                   repeated("chrome log line · 浏览器日志\n", 4096),
		"thoriumos-debug-logs/logs/ui/ui.LATEST":                    repeated("ui.LATEST line\n", 512),
		"thoriumos-debug-logs/logs/system/messages":                 repeated("kernel message with a timestamp\n", 2048),
		"thoriumos-debug-logs/logs/system/with space.txt":           "a file name with a space\n",
		"thoriumos-debug-logs/logs/system/power_manager/powerd.log": "powerd\n",
		"thoriumos-debug-logs/logs/upstart/upstart.log":             "upstart\n",
		"thoriumos-debug-logs/crash/chrome/chrome.20261226.crash":   "crash dump placeholder\n",
		"thoriumos-debug-logs/deep/a/b/c/d/deep.txt":                "deep\n",
		"thoriumos-debug-logs/big.bin":                              repeated("\x00\x01\x02\x03\x04\x05\x06\x07binary payload\n", 48*1024),
		"thoriumos-debug-logs/README.txt":                           "top-level readme\n",
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	links := map[string]string{
		"thoriumos-debug-logs/link-to-messages": "logs/system/messages",
		"thoriumos-debug-logs/link-dir":         "logs",
		"thoriumos-debug-logs/dangling":         "../does-not-exist",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			return err
		}
	}
	return nil
}

func repeated(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}
