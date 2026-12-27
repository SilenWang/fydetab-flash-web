// Command logexport runs the P8 STATE-partition log export against an image
// file instead of a USB device.
//
// It exists so the exact code the page runs can be audited offline, byte for
// byte, on the real P7b chromiumos_image.bin and on synthetic ext4 fixtures:
//
//	pixi run logexport -- -image <chromiumos_image.bin>            # plan + report
//	pixi run logexport -- -image <chromiumos_image.bin> -out logs.zip
//	pixi run logexport -- -image <chromiumos_image.bin> -stat /vmlinuz_hd.vblock
//	pixi run logexport -- -image state.ext4 -base 0 -root /thoriumos-debug-logs
//
// Read-only by construction: the only filesystem/device primitive used is
// READ_LBA over a read-only file handle.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
	"github.com/SilenWang/fydetab-flash-web/internal/stateful"
)

func main() {
	image := flag.String("image", "", "chromiumos_image.bin or an extracted partition image (read-only)")
	base := flag.Int64("base", -1, "byte offset of the ext4 partition inside the image; -1 (default) locates STATE through the GPT, 0 means the whole file is the partition")
	root := flag.String("root", stateful.DefaultLogRoot, "ext4 directory to export")
	out := flag.String("out", "", "write the zip here (empty = plan only)")
	stat := flag.String("stat", "", "print inode metadata and sha256 of this ext4 path, then exit")
	ls := flag.String("ls", "", "list one ext4 directory (path), then exit")
	list := flag.Bool("list", false, "print every planned zip member")
	asJSON := flag.Bool("json", true, "-json: machine-readable report on stdout")
	flag.Parse()

	if *image == "" {
		usage()
		os.Exit(2)
	}

	var (
		part *stateful.Partition
		fs   *ext4.FS
		dev  *stateful.FileReader
		err  error
	)
	if *base >= 0 {
		dev, err = stateful.NewFileReader(*image, *base)
		if err == nil {
			fs, err = ext4.Open(dev, 0, ext4.Options{})
		}
	} else {
		part, fs, dev, err = stateful.OpenStatePartition(*image)
	}
	if err != nil {
		fail(err)
	}
	defer dev.Close()

	report := map[string]any{
		"ok":         true,
		"image":      *image,
		"partition":  part,
		"superblock": fs.Superblock(),
	}
	if part != nil {
		report["statePartition"] = map[string]any{
			"firstLba": part.FirstLBA, "lastLba": part.LastLBA,
			"sectors": part.Sectors, "bytes": part.Bytes,
			"name": part.Name, "typeGuid": part.TypeGUID,
			"warnings": part.Warnings,
		}
	}

	if *ls != "" {
		dir, derr := fs.ResolvePath(*ls)
		if derr != nil {
			fail(stateful.AsError(derr))
		}
		entries, derr := fs.ReadDir(dir)
		if derr != nil {
			fail(stateful.AsError(derr))
		}
		rows := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			ino, ierr := fs.Inode(e.Inode)
			if ierr != nil {
				fail(stateful.AsError(ierr))
			}
			rows = append(rows, map[string]any{
				"name": e.Name, "inode": e.Inode, "type": typeName(ino),
				"size": ino.Size, "mode": fmt.Sprintf("0%o", ino.Permissions()),
			})
		}
		report["ls"] = map[string]any{"path": *ls, "entries": rows}
		report["readStats"] = fs.Stats()
		emit(report, *asJSON)
		return
	}

	if *stat != "" {
		ino, serr := fs.ResolvePath(*stat)
		if serr != nil {
			fail(stateful.AsError(serr))
		}
		sum, size, serr := hashInode(fs, ino)
		if serr != nil {
			fail(stateful.AsError(serr))
		}
		link := ""
		if ino.IsSymlink() {
			link, _ = fs.ReadLink(ino)
		}
		report["stat"] = map[string]any{
			"path": *stat, "inode": ino.Number, "mode": fmt.Sprintf("0%o", ino.Mode),
			"type": typeName(ino), "size": size, "sha256": sum, "link": link,
			"mtime": ino.ModTime().UTC().Format(time.RFC3339),
		}
		report["readStats"] = fs.Stats()
		emit(report, *asJSON)
		return
	}

	plan, perr := stateful.BuildPlan(fs, stateful.ExportOptions{Root: *root})
	if perr != nil {
		report["ok"] = false
		report["error"] = stateful.AsError(perr)
		report["readStats"] = fs.Stats()
		// A missing /thoriumos-debug-logs is the expected outcome on a
		// freshly built image; still print the parse evidence above.
		emit(report, *asJSON)
		os.Exit(1)
	}
	report["plan"] = map[string]any{
		"root": plan.Root, "zipRoot": plan.ZipRoot, "files": plan.Files,
		"dirs": plan.Dirs, "symlinks": plan.Symlinks, "skipped": plan.Skipped,
		"totalBytes": plan.TotalBytes, "warnings": plan.Warnings,
		"skippedPaths": plan.SkippedPaths,
	}
	if *list {
		members := make([]string, 0, len(plan.Entries))
		for _, e := range plan.Entries {
			members = append(members, fmt.Sprintf("%s\t%s\t%d", e.Kind, e.Path, e.Size))
		}
		report["entries"] = members
	}
	if *out != "" {
		f, oerr := os.Create(*out)
		if oerr != nil {
			fail(oerr)
		}
		rep, werr := stateful.WriteZip(fs, plan, f, stateful.ExportOptions{Root: *root}, nil)
		cerr := f.Close()
		if werr != nil {
			os.Remove(*out)
			fail(stateful.AsError(werr))
		}
		if cerr != nil {
			fail(cerr)
		}
		report["export"] = rep
	}
	report["readStats"] = fs.Stats()
	emit(report, *asJSON)
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage: logexport -image PATH [-base BYTES|-1] [-root PATH] [-out ZIP] [-list] [-stat PATH] [-ls PATH]\n")
}

func fail(err error) {
	classified := stateful.AsError(err)
	payload := map[string]any{"ok": false, "error": classified}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(payload)
	os.Exit(1)
}

func emit(payload map[string]any, asJSON bool) {
	if !asJSON {
		fmt.Println("ok:", payload["ok"])
		return
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func hashInode(fs *ext4.FS, ino *ext4.Inode) (string, int64, error) {
	f, err := fs.OpenFile(ino)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var total int64
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", total, rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}

func typeName(ino *ext4.Inode) string {
	switch {
	case ino.IsDir():
		return "dir"
	case ino.IsRegular():
		return "file"
	case ino.IsSymlink():
		return "symlink"
	default:
		return fmt.Sprintf("mode-0%o", ino.Mode&0xF000)
	}
}
