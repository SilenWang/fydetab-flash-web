// Command diag dumps a device GPT and, optionally, probes the loader's
// READ_LBA window against an image file.
//
// The page runs the same gptdump/diag code over WebUSB READ_LBA; this CLI
// exists so the P7b image can be measured offline and so the GPT dump a user
// collects on a real board can be reviewed without the page.
//
//	pixi run diag -- -image <chromiumos_image.bin>
//	pixi run diag -- -image <img> -probe        # probe list (a file reads everywhere)
//	pixi run diag -- -image <img> -dump-gpt gpt.json
//
// Read-only: the only primitive is a sector read from a read-only file handle.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/diag"
	"github.com/SilenWang/fydetab-flash-web/internal/gptdump"
	"github.com/SilenWang/fydetab-flash-web/internal/lbdump"
	"github.com/SilenWang/fydetab-flash-web/internal/stateful"
)

func main() {
	image := flag.String("image", "", "image file to read (read-only)")
	base := flag.Int64("base", 0, "byte offset inside the image")
	window := flag.Uint64("window", gptdump.WindowSectors, "read window in sectors used for the free-run search")
	probe := flag.Bool("probe", false, "also run the default LBA probes")
	scan := flag.Bool("scan", false, "also search for the read-window boundary")
	dumpFile := flag.String("dump-gpt", "", "write the GPT dump JSON to this file (empty = stdout only)")
	asJSON := flag.Bool("json", true, "-json: machine-readable report on stdout")
	flag.Parse()

	if *image == "" {
		fmt.Fprintln(os.Stderr, "usage: diag -image <file> [-probe] [-scan] [-dump-gpt out.json]")
		os.Exit(2)
	}
	_ = asJSON

	dev, err := stateful.NewFileReader(*image, *base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", *image, err)
		os.Exit(1)
	}
	defer dev.Close()

	started := time.Now()
	report := map[string]any{
		"ok":            true,
		"image":         *image,
		"base":          *base,
		"windowSectors": *window,
		"imageBytes":    fileSize(*image),
	}

	gptDump, gerr := gptdump.DumpGPT(dev, *window)
	if gerr != nil {
		report["ok"] = false
		report["gptError"] = gerr
		report["gpt"] = gptDump
		emit(report)
		os.Exit(1)
	}
	report["gpt"] = gptDump
	resFirst, resLast := lbdump.BootloaderReservedRange()
	report["bootloaderReserved"] = map[string]any{
		"firstLba": resFirst, "lastLba": resLast, "sectors": resLast - resFirst + 1,
		"reason": "BootROM New IDB (RKNS) at LBA 64; reserved so the low-LBA dump never overwrites it (SIL-1749)",
	}
	if region, rerr := lbdump.SelectRegion(gptDump, lbdump.RegionOptions{}); rerr == nil {
		report["suggestedRegion"] = region
	} else {
		report["suggestedRegionError"] = rerr
	}
	report["preliminaryRegion"] = lbdump.PreliminaryRegion()

	if *probe {
		report["probes"] = diag.Probe(dev, diag.DefaultSpecs())
	}
	if *scan {
		res, serr := diag.Scan(dev, diag.ScanOptions{LengthTests: true})
		if serr != nil {
			report["scanError"] = serr.Error()
		} else {
			report["scan"] = res
		}
	}
	report["durationMs"] = time.Since(started).Milliseconds()

	if *dumpFile != "" {
		b, _ := json.MarshalIndent(gptDump, "", "  ")
		if err := os.WriteFile(*dumpFile, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write %s: %v\n", *dumpFile, err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "gpt dump written to %s\n", *dumpFile)
	}
	printHuman(report)
	emit(report)
}

func emit(report map[string]any) {
	b, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "encode report: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

func printHuman(report map[string]any) {
	gpt, ok := report["gpt"].(*gptdump.Dump)
	if !ok || gpt == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "GPT table: %s\n", gpt.TableSource)
	for _, e := range gpt.Entries {
		fmt.Fprintf(os.Stderr, "  %-2d %-12s %s LBA %d..%d (%d bytes) inWindow=%v\n",
			e.Index, e.Name, e.TypeGUID, e.FirstLBA, e.LastLBA, e.Bytes, e.InWindow)
	}
	fmt.Fprintf(os.Stderr, "free runs in first %d sectors (%.2f MiB):\n", gpt.WindowSectors, float64(gpt.WindowSectors*512)/(1<<20))
	for _, r := range gpt.FreeRunsInWindow {
		fmt.Fprintf(os.Stderr, "  LBA %d..%d (%d bytes)\n", r.FirstLBA, r.LastLBA, r.Bytes)
	}
	for _, n := range gpt.Notes {
		fmt.Fprintf(os.Stderr, "note: %s\n", n)
	}
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return st.Size()
}
