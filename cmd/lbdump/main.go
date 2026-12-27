// Command lbdump reads a P9 low-LBA debug dump from an image file and writes
// the payload out, or packs one for offline tests.
//
// The page runs the same lbdump code over WebUSB READ_LBA; this CLI exists so
// the container can be audited offline:
//
//	pixi run lbdump -- -image <img>                      # scan the 32 MiB window
//	pixi run lbdump -- -image <img> -lba 34 -out logs.tar.gz
//	pixi run lbdump -- -image <img> -lba 34 -extract ./out
//	pixi run lbdump -- -pack -state-dir <dir> -region-lba 34 -capacity 15360 -out-image dump.bin
//
// Read-only in read mode: the image is opened read-only and the only primitive
// is a 512-byte sector read.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/lbdump"
	"github.com/SilenWang/fydetab-flash-web/internal/memdev"
	"github.com/SilenWang/fydetab-flash-web/internal/stateful"
)

func main() {
	image := flag.String("image", "", "image file to read")
	base := flag.Int64("base", 0, "byte offset inside the image")
	lba := flag.Uint64("lba", 0, "container LBA; 0 = scan the window")
	sectors := flag.Uint64("sectors", 0, "scan range in sectors; 0 = 32 MiB")
	out := flag.String("out", "", "write the payload (tar.gz) here")
	extract := flag.String("extract", "", "extract the payload into this directory")
	asJSON := flag.Bool("json", true, "-json: machine-readable report on stdout")

	pack := flag.Bool("pack", false, "build a container from -state-dir instead of reading one")
	stateDir := flag.String("state-dir", "", "log tree to pack (-pack)")
	regionLBA := flag.Uint64("region-lba", 0, "container LBA to write (-pack)")
	capacity := flag.Uint64("capacity", 0, "region capacity in bytes (-pack)")
	maxBytes := flag.Uint64("max-bytes", 0, "payload byte budget (-pack); 0 = capacity - 512")
	outImage := flag.String("out-image", "", "image file to write the packed container into (-pack)")
	tag := flag.String("tag", "p9-offline", "build tag stored in the header (-pack)")
	makeGPT := flag.String("make-gpt", "", "write a synthetic GPT image here (offline fixtures)")
	diskSectors := flag.Uint64("disk-sectors", 0x20000, "disk size in sectors (-make-gpt)")
	partitions := flag.String("partitions", "uboot:64:65536,KERN-A:69632:300,STATE:73728:57311", "name:first:sectors,... (-make-gpt)")
	now := flag.Int64("now", 0, "fixed unix timestamp for reproducible packing (-pack)")
	flag.Parse()
	_ = asJSON

	if *makeGPT != "" {
		makeGPTImage(*makeGPT, *diskSectors, *partitions)
		return
	}
	if *pack {
		packContainer(*stateDir, *regionLBA, *capacity, *maxBytes, *outImage, *tag, *now)
		return
	}
	if *image == "" {
		fmt.Fprintln(os.Stderr, "usage: lbdump -image <file> [-lba N] [-out payload.tar.gz] [-extract dir]")
		os.Exit(2)
	}
	readContainer(*image, *base, *lba, *sectors, *out, *extract)
}

// makeGPTImage writes a zeroed disk with a valid primary+backup GPT and the
// requested partitions filled with 0xAA, so the offline self-test exercises the
// collector against a table it can verify instead of a hand-made stub.
func makeGPTImage(out string, diskSectors uint64, spec string) {
	dev := memdev.New(diskSectors)
	var parts []memdev.Part
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		fields := strings.Split(item, ":")
		if len(fields) != 3 {
			failJSON(fmt.Errorf("partition %q must be name:first:sectors", item))
		}
		first := parseU64(fields[1])
		sectors := parseU64(fields[2])
		parts = append(parts, memdev.Part{Name: fields[0], First: first, Sectors: sectors})
	}
	if err := dev.WriteGPT(parts, diskSectors); err != nil {
		failJSON(err)
	}
	if err := os.WriteFile(out, dev.Data, 0o644); err != nil {
		failJSON(err)
	}
	result := map[string]any{"ok": true, "image": out, "diskSectors": diskSectors, "partitions": parts}
	b, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintf(os.Stderr, "wrote synthetic GPT image %s (%d bytes)\n", out, len(dev.Data))
}

func parseU64(text string) uint64 {
	n, err := strconv.ParseUint(strings.TrimSpace(text), 0, 64)
	if err != nil {
		failJSON(fmt.Errorf("not a number: %q", text))
	}
	return n
}

func readContainer(image string, base int64, lba, sectors uint64, out, extract string) {
	dev, err := stateful.NewFileReader(image, base)
	if err != nil {
		failJSON(err)
	}
	defer dev.Close()

	started := time.Now()
	var loc *lbdump.Location
	if lba > 0 {
		loc, err = lbdump.ReadAt(dev, lba)
	} else {
		loc, err = lbdump.Scan(dev, lbdump.ScanOptions{Sectors: sectors}, nil)
	}
	if err != nil {
		failJSON(err)
	}

	var parts [][]byte
	report, err := lbdump.Read(dev, loc, func(chunk []byte) error {
		parts = append(parts, append([]byte(nil), chunk...))
		return nil
	})
	if err != nil {
		failJSON(err)
	}
	payload := join(parts)
	if out == "" && extract == "" {
		out = "thoriumos-lbdump.tar.gz"
	}
	if out != "" {
		if werr := os.WriteFile(out, payload, 0o644); werr != nil {
			failJSON(werr)
		}
	}
	if extract != "" {
		if xerr := extractTarGz(payload, extract); xerr != nil {
			failJSON(xerr)
		}
	}
	result := map[string]any{
		"ok": true, "image": image, "location": loc, "report": report,
		"out": out, "extract": extract, "durationMs": time.Since(started).Milliseconds(),
	}
	b, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintf(os.Stderr, "found container at LBA %d (%s): payload %d bytes, sha256 %s\n",
		loc.LBA, loc.Method, report.Bytes, report.SHA256)
	if report.Header.Truncated() {
		fmt.Fprintln(os.Stderr, "note: the device collector dropped files to fit the region; see LBDUMP-INFO.txt")
	}
}

func packContainer(stateDir string, regionLBA, capacity, maxBytes uint64, outImage, tag string, now int64) {
	if stateDir == "" || regionLBA == 0 || capacity == 0 || outImage == "" {
		fmt.Fprintln(os.Stderr, "usage: lbdump -pack -state-dir <dir> -region-lba <lba> -capacity <bytes> -out-image <file>")
		os.Exit(2)
	}
	if maxBytes == 0 || maxBytes > capacity-lbdump.PayloadOffset {
		maxBytes = capacity - lbdump.PayloadOffset
	}
	at := time.Now
	if now != 0 {
		at = func() time.Time { return time.Unix(now, 0) }
	}
	payload, err := lbdump.BuildPayload(lbdump.PayloadOptions{
		StateDir: stateDir, MaxBytes: maxBytes, Now: at, BuildTag: tag,
	})
	if err != nil {
		failJSON(err)
	}
	f, err := os.OpenFile(outImage, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		failJSON(err)
	}
	defer f.Close()
	need := int64(regionLBA)*lbdump.SectorSize + int64(lbdump.PayloadOffset+payload.BytesLen)
	if err := f.Truncate(need); err != nil {
		failJSON(err)
	}
	created := time.Now().Unix()
	if now != 0 {
		created = now
	}
	hdr, err := lbdump.Write(f, regionLBA, capacity, payload.Bytes, tag, created)
	if err != nil {
		failJSON(err)
	}
	sum := sha256.Sum256(payload.Bytes)
	result := map[string]any{
		"ok": true, "packed": true, "regionLba": regionLBA, "capacity": capacity,
		"payload": map[string]any{
			"bytes": payload.BytesLen, "sha256": hex.EncodeToString(sum[:]),
			"files": payload.Files, "dropped": payload.Dropped, "truncated": payload.Truncated,
			"totalBytes": payload.TotalBytes,
		},
		"header": hdr, "image": outImage, "imageBytes": need,
	}
	b, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintf(os.Stderr, "packed %d payload bytes into LBA %d, image %s (%d bytes)\n",
		payload.BytesLen, regionLBA, outImage, need)
}

func join(parts [][]byte) []byte {
	var n int
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func extractTarGz(payload []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if strings.HasPrefix(name, "..") || filepath.IsAbs(name) {
			return fmt.Errorf("tar entry %q escapes the output directory", hdr.Name)
		}
		target := filepath.Join(dir, name)
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, tr); err != nil {
			f.Close()
			return err
		}
		f.Close()
	}
}

func failJSON(err error) {
	kind := lbdump.KindOf(err)
	if kind == "internal" {
		if e, ok := err.(*lbdump.Error); ok {
			kind = e.Kind
		}
	}
	b, _ := json.MarshalIndent(map[string]any{"ok": false, "error": err.Error(), "kind": kind}, "", "  ")
	fmt.Println(string(b))
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
