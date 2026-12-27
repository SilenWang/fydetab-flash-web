package stateful

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
)

// ExportOptions tunes what the exporter includes and how large it may grow.
type ExportOptions struct {
	// Root is the ext4 path to export, relative to the STATE filesystem root.
	// Default "/thoriumos-debug-logs".
	Root string
	// MaxFileBytes skips a single file larger than this. Default 256 MiB.
	MaxFileBytes int64
	// MaxTotalBytes stops the plan once the selected files exceed this.
	// Default 1 GiB.
	MaxTotalBytes int64
	// Now is a test hook for the report timestamp; nil means time.Now.
	Now func() time.Time
}

// Defaults for ExportOptions.
const (
	DefaultLogRoot        = "/thoriumos-debug-logs"
	DefaultMaxFileBytes   = 256 << 20
	DefaultMaxTotalBytes  = 1 << 30
	exportTimeLayout      = time.RFC3339
	exportInfoName        = "EXPORT-INFO.txt"
	maxWalkDepth          = 64
	maxWalkEntries        = 20000
	maxSymlinkTargetBytes = 65536
)

func (o ExportOptions) normalize() ExportOptions {
	if o.Root == "" {
		o.Root = DefaultLogRoot
	}
	if o.MaxFileBytes <= 0 {
		o.MaxFileBytes = DefaultMaxFileBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = DefaultMaxTotalBytes
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Entry kinds.
const (
	KindDir     = "dir"
	KindFile    = "file"
	KindSymlink = "symlink"
)

// PlannedEntry is one zip member the plan will write.
type PlannedEntry struct {
	Path       string `json:"path"` // zip member name, e.g. "thoriumos-debug-logs/logs/chrome/chrome"
	Source     string `json:"source"`
	Kind       string `json:"kind"`
	Inode      uint32 `json:"inode"`
	Size       int64  `json:"size"`
	Mode       uint32 `json:"mode"`
	Mtime      int64  `json:"mtime"`
	LinkTarget string `json:"linkTarget,omitempty"`
}

// Plan is the complete list of members, collected before any file data is
// read. Collecting it first is what lets the page show a real percentage
// instead of an open-ended spinner, and lets the exporter refuse an oversized
// tree before streaming anything.
type Plan struct {
	Root       string         `json:"root"`
	ZipRoot    string         `json:"zipRoot"`
	Entries    []PlannedEntry `json:"entries"`
	Files      int            `json:"files"`
	Dirs       int            `json:"dirs"`
	Symlinks   int            `json:"symlinks"`
	Skipped    int            `json:"skipped"`
	TotalBytes int64          `json:"totalBytes"`
	Warnings   []string       `json:"warnings,omitempty"`
	// SkippedPaths lists what was left out and why, so a missing log is never
	// a silent gap.
	SkippedPaths []SkippedPath `json:"skippedPaths,omitempty"`
}

// SkippedPath explains one excluded entry.
type SkippedPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// EntryReport is the per-member outcome of WriteZip.
type EntryReport struct {
	Path       string `json:"path"`
	Kind       string `json:"kind"`
	Size       int64  `json:"size"`
	Sha256     string `json:"sha256,omitempty"`
	LinkTarget string `json:"linkTarget,omitempty"`
}

// WriteProgress is one progress snapshot while streaming the archive.
type WriteProgress struct {
	Phase      string  `json:"phase"` // "plan" | "write" | "done"
	FilesDone  int     `json:"filesDone"`
	FilesTotal int     `json:"filesTotal"`
	BytesDone  int64   `json:"bytesDone"`
	BytesTotal int64   `json:"bytesTotal"`
	Percent    float64 `json:"percent"`
	Current    string  `json:"current,omitempty"`
}

// Report is the JSON-friendly result of an export.
type Report struct {
	Ok          bool            `json:"ok"`
	Root        string          `json:"root"`
	ZipRoot     string          `json:"zipRoot"`
	Files       int             `json:"files"`
	Dirs        int             `json:"dirs"`
	Symlinks    int             `json:"symlinks"`
	Skipped     int             `json:"skipped"`
	TotalBytes  int64           `json:"totalBytes"`
	ZipBytes    int64           `json:"zipBytes"`
	ZipSha256   string          `json:"zipSha256"`
	Entries     []EntryReport   `json:"entries"`
	Warnings    []string        `json:"warnings,omitempty"`
	SkippedPath []SkippedPath   `json:"skippedPaths,omitempty"`
	DurationMs  int64           `json:"durationMs"`
	GeneratedAt string          `json:"generatedAt"`
	Superblock  ext4.Superblock `json:"superblock"`
	ReadStats   ext4.Stats      `json:"readStats"`
	Partition   *Partition      `json:"partition,omitempty"`
}

type planned struct {
	entry PlannedEntry
	inode *ext4.Inode
}

// BuildPlan walks Root and returns every member to export, in deterministic
// order: directories before their contents, siblings sorted by name.
func BuildPlan(fs *ext4.FS, opts ExportOptions) (*Plan, error) {
	opts = opts.normalize()
	zipRoot := path.Base(strings.TrimRight(opts.Root, "/"))
	if zipRoot == "" || zipRoot == "/" || zipRoot == "." {
		return nil, fail(KindInternal, "无法从导出根目录推出 zip 顶层目录名", fmt.Errorf("root %q", opts.Root))
	}
	root, err := fs.ResolvePath(opts.Root)
	if err != nil {
		if isNotFound(err) {
			return nil, fail(KindNoLogs,
				fmt.Sprintf("STATE 分区里没有 %s 目录（设备可能没运行过 P7/P7b 调试镜像的日志钩子）", opts.Root),
				fmt.Errorf("%s: %w", opts.Root, err))
		}
		return nil, classify(err)
	}
	if !root.IsDir() {
		return nil, fail(KindNoLogs, fmt.Sprintf("%s 存在但不是目录", opts.Root),
			fmt.Errorf("inode %d mode 0%o", root.Number, root.Mode))
	}

	plan := &Plan{Root: opts.Root, ZipRoot: zipRoot}
	plan.Entries = append(plan.Entries, PlannedEntry{
		Path:   zipRoot + "/",
		Source: opts.Root,
		Kind:   KindDir,
		Inode:  root.Number,
		Mode:   root.Permissions() | uint32(os.ModeDir),
		Mtime:  root.Mtime,
	})
	plan.Dirs = 1

	var walk func(in *ext4.Inode, sourceRel, zipRel string, depth int) error
	walk = func(in *ext4.Inode, sourceRel, zipRel string, depth int) error {
		if depth > maxWalkDepth {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("目录深度超过 %d 层，停止展开 %s", maxWalkDepth, sourceRel))
			return nil
		}
		if len(plan.Entries) > maxWalkEntries {
			return fail(KindUnsupported,
				fmt.Sprintf("日志目录超过 %d 个条目，拒绝继续导出", maxWalkEntries), nil)
		}
		if fs.Cancelled() {
			return ext4.ErrCancelled
		}
		children, err := fs.ReadDir(in)
		if err != nil {
			return classify(err)
		}
		sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
		for _, child := range children {
			childName := safeZipName(child.Name)
			if childName == "" {
				plan.Skipped++
				plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{
					Path: path.Join(sourceRel, child.Name), Reason: "文件名无法安全写入 zip"})
				continue
			}
			if childName != child.Name {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf(
					"文件名 %q 不是合法 UTF-8，zip 里写作 %q", child.Name, childName))
			}
			src := path.Join(sourceRel, child.Name)
			zp := zipRel + "/" + childName
			ino, err := fs.Inode(child.Inode)
			if err != nil {
				return classify(err)
			}
			switch {
			case ino.IsDir():
				if len(plan.Entries)+1 > maxWalkEntries {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("条目数超过 %d，跳过 %s", maxWalkEntries, src))
					plan.Skipped++
					plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{Path: src, Reason: "条目数上限"})
					continue
				}
				plan.Entries = append(plan.Entries, PlannedEntry{
					Path:   zp + "/",
					Source: src,
					Kind:   KindDir,
					Inode:  ino.Number,
					Mode:   ino.Permissions() | uint32(os.ModeDir),
					Mtime:  ino.Mtime,
				})
				plan.Dirs++
				if err := walk(ino, src, zp, depth+1); err != nil {
					return err
				}
			case ino.IsRegular():
				if ino.Size > opts.MaxFileBytes {
					plan.Skipped++
					plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{
						Path: src, Reason: fmt.Sprintf("文件 %d 字节超过单文件上限 %d 字节", ino.Size, opts.MaxFileBytes)})
					continue
				}
				if plan.TotalBytes+ino.Size > opts.MaxTotalBytes {
					plan.Skipped++
					plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{
						Path: src, Reason: fmt.Sprintf("累计大小将超过上限 %d 字节", opts.MaxTotalBytes)})
					continue
				}
				plan.Entries = append(plan.Entries, PlannedEntry{
					Path:   zp,
					Source: src,
					Kind:   KindFile,
					Inode:  ino.Number,
					Size:   ino.Size,
					Mode:   ino.Permissions(),
					Mtime:  ino.Mtime,
				})
				plan.Files++
				plan.TotalBytes += ino.Size
			case ino.IsSymlink():
				target, err := fs.ReadLink(ino)
				if err != nil {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("读取符号链接 %s 失败，跳过：%v", src, err))
					plan.Skipped++
					plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{Path: src, Reason: "符号链接无法读取"})
					continue
				}
				if len(target) > maxSymlinkTargetBytes {
					plan.Skipped++
					plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{Path: src, Reason: "符号链接目标过长"})
					continue
				}
				plan.Entries = append(plan.Entries, PlannedEntry{
					Path:       zp,
					Source:     src,
					Kind:       KindSymlink,
					Inode:      ino.Number,
					Size:       int64(len(target)),
					Mode:       ino.Permissions() | uint32(os.ModeSymlink),
					Mtime:      ino.Mtime,
					LinkTarget: target,
				})
				plan.Symlinks++
				plan.TotalBytes += int64(len(target))
			default:
				plan.Skipped++
				plan.SkippedPaths = append(plan.SkippedPaths, SkippedPath{
					Path: src, Reason: fmt.Sprintf("特殊文件（mode 0%o）不导出", ino.Mode)})
			}
		}
		return nil
	}
	if err := walk(root, opts.Root, zipRoot, 0); err != nil {
		return nil, err
	}
	return plan, nil
}

// safeZipName turns an on-disk name into one zip path component. Invalid
// UTF-8 is replaced; names that are empty, "." or ".." or contain separators
// cannot be made safe and yield "".
func safeZipName(name string) string {
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if strings.ContainsAny(name, "/\x00") {
		return ""
	}
	if utf8.ValidString(name) {
		return name
	}
	return strings.ToValidUTF8(name, "\uFFFD")
}

// WriteZip streams the planned tree into w as a zip archive. It never holds a
// whole file in memory: each file is copied in 64 KiB chunks.
func WriteZip(fs *ext4.FS, plan *Plan, w io.Writer, opts ExportOptions, progress func(WriteProgress)) (*Report, error) {
	opts = opts.normalize()
	started := opts.Now()
	hasher := sha256.New()
	counter := &countingWriter{w: w}
	zw := zip.NewWriter(io.MultiWriter(counter, hasher))

	rep := &Report{
		Root:        plan.Root,
		ZipRoot:     plan.ZipRoot,
		Files:       plan.Files,
		Dirs:        plan.Dirs,
		Symlinks:    plan.Symlinks,
		Skipped:     plan.Skipped,
		TotalBytes:  plan.TotalBytes,
		Warnings:    append([]string(nil), plan.Warnings...),
		SkippedPath: append([]SkippedPath(nil), plan.SkippedPaths...),
		GeneratedAt: started.UTC().Format(exportTimeLayout),
		Superblock:  fs.Superblock(),
	}
	filesTotal := plan.Files + plan.Symlinks
	var filesDone int
	var bytesDone int64
	emit := func(phase, current string) {
		if progress == nil {
			return
		}
		pct := 0.0
		if plan.TotalBytes > 0 {
			pct = float64(bytesDone) / float64(plan.TotalBytes) * 100
		} else if phase == "done" {
			pct = 100
		}
		if pct > 100 {
			pct = 100
		}
		progress(WriteProgress{
			Phase: phase, FilesDone: filesDone, FilesTotal: filesTotal,
			BytesDone: bytesDone, BytesTotal: plan.TotalBytes, Percent: pct, Current: current,
		})
	}
	emit("write", "")

	// The plan's own decisions are part of the archive: a skipped file must be
	// visible to whoever opens the zip, not only in the page log.
	infoHeader := &zip.FileHeader{Name: exportInfoHeaderName(plan.ZipRoot), Method: zip.Deflate}
	infoHeader.Modified = started.UTC()
	infoHeader.SetMode(0o644)
	info, err := zw.CreateHeader(infoHeader)
	if err != nil {
		return nil, fail(KindInternal, "无法写入 zip 说明文件", err)
	}
	if _, err := io.WriteString(info, planInfoText(plan, opts, started)); err != nil {
		return nil, fail(KindInternal, "无法写入 zip 说明文件", err)
	}

	buf := make([]byte, 64<<10)
	lastEmit := time.Now()
	for _, pe := range plan.Entries {
		if fs.Cancelled() {
			_ = zw.Close()
			return nil, ext4.ErrCancelled
		}
		hdr := &zip.FileHeader{Name: pe.Path}
		hdr.Modified = time.Unix(pe.Mtime, 0).UTC()
		mode := os.FileMode(pe.Mode)
		switch pe.Kind {
		case KindDir:
			hdr.Method = zip.Store
		default:
			hdr.Method = zip.Deflate
		}
		hdr.SetMode(mode)
		out, err := zw.CreateHeader(hdr)
		if err != nil {
			return nil, fail(KindInternal, "无法创建 zip 条目", fmt.Errorf("%s: %w", pe.Path, err))
		}
		er := EntryReport{Path: pe.Path, Kind: pe.Kind, Size: pe.Size, LinkTarget: pe.LinkTarget}
		switch pe.Kind {
		case KindDir:
			// Directory entry: no data.
		case KindSymlink:
			if _, err := io.WriteString(out, pe.LinkTarget); err != nil {
				return nil, fail(KindInternal, "无法写入符号链接条目", fmt.Errorf("%s: %w", pe.Path, err))
			}
			sum := sha256.Sum256([]byte(pe.LinkTarget))
			er.Sha256 = hex.EncodeToString(sum[:])
		case KindFile:
			ino, err := fs.Inode(pe.Inode)
			if err != nil {
				return nil, classify(err)
			}
			if !ino.IsRegular() || ino.Size != pe.Size {
				return nil, fail(KindExt4, "导出过程中文件发生了变化（inode 与计划不符）",
					fmt.Errorf("%s: inode %d size %d, planned %d", pe.Source, pe.Inode, ino.Size, pe.Size))
			}
			f, err := fs.OpenFile(ino)
			if err != nil {
				return nil, classify(err)
			}
			fh := sha256.New()
			var written int64
			for {
				if fs.Cancelled() {
					_ = zw.Close()
					return nil, ext4.ErrCancelled
				}
				n, rerr := f.Read(buf)
				if n > 0 {
					if _, werr := out.Write(buf[:n]); werr != nil {
						return nil, fail(KindInternal, "无法写入 zip", fmt.Errorf("%s: %w", pe.Path, werr))
					}
					fh.Write(buf[:n])
					written += int64(n)
					// Progress at least every 256 KiB so a single 20 MiB log
					// still moves the bar.
					if progress != nil && time.Since(lastEmit) > 200*time.Millisecond {
						lastEmit = time.Now()
						emit("write", pe.Source)
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					return nil, classify(rerr)
				}
			}
			if written != pe.Size {
				return nil, fail(KindExt4, "读出的文件长度与 inode 记录不一致",
					fmt.Errorf("%s: read %d of %d bytes", pe.Source, written, pe.Size))
			}
			er.Sha256 = hex.EncodeToString(fh.Sum(nil))
		}
		rep.Entries = append(rep.Entries, er)
		if pe.Kind != KindDir {
			filesDone++
			bytesDone += pe.Size
		}
		emit("write", pe.Source)
	}
	if err := zw.Close(); err != nil {
		return nil, fail(KindInternal, "无法关闭 zip", err)
	}
	rep.ZipBytes = counter.n
	rep.ZipSha256 = hex.EncodeToString(hasher.Sum(nil))
	rep.DurationMs = opts.Now().Sub(started).Milliseconds()
	rep.ReadStats = fs.Stats()
	rep.Ok = true
	emit("done", "")
	return rep, nil
}

func exportInfoHeaderName(zipRoot string) string {
	return zipRoot + "/" + exportInfoName
}

func planInfoText(plan *Plan, opts ExportOptions, at time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ThoriumOS debug log export (SIL-1404 / P8)\n")
	fmt.Fprintf(&b, "Generated: %s\n", at.UTC().Format(exportTimeLayout))
	fmt.Fprintf(&b, "Root: %s\n", plan.Root)
	fmt.Fprintf(&b, "Files: %d, directories: %d, symlinks: %d, skipped: %d\n", plan.Files, plan.Dirs, plan.Symlinks, plan.Skipped)
	fmt.Fprintf(&b, "Total file bytes: %d\n", plan.TotalBytes)
	fmt.Fprintf(&b, "Read-only export: no eMMC write was performed; no files were uploaded anywhere.\n")
	if len(plan.SkippedPaths) > 0 {
		fmt.Fprintf(&b, "\nSkipped entries:\n")
		for _, s := range plan.SkippedPaths {
			fmt.Fprintf(&b, "  %s — %s\n", s.Path, s.Reason)
		}
	}
	if len(plan.Warnings) > 0 {
		fmt.Fprintf(&b, "\nWarnings:\n")
		for _, w := range plan.Warnings {
			fmt.Fprintf(&b, "  %s\n", w)
		}
	}
	return b.String()
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func isNotFound(err error) bool {
	return errors.Is(err, ext4.ErrNotFound)
}

// classify maps an ext4 failure into the page's error kinds, keeping an
// already-classified error as it is.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return err
	}
	return AsError(err)
}
