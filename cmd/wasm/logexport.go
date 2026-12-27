//go:build js && wasm

package main

// P8: read-only export of /thoriumos-debug-logs from the STATE partition over
// the same LOADER/READ_LBA path the flasher already uses.
//
// The page calls logExport(opts, onEvent, onChunk):
//
//   - onEvent(kind, json) receives "event" and "progress" notifications;
//   - onChunk(Uint8Array) receives the zip stream in order, so a large log
//     tree never has to fit in Go's or JS's heap as one buffer;
//   - the returned Promise resolves to the JSON report (ok:false plus a
//     classified error when the export could not run).
//
// Read-only is structural: the only device call is rockusb READ_LBA through
// ext4.SectorReader, and this file declares no write opcode at all.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall/js"
	"time"

	"github.com/SilenWang/fydetab-flash-web/internal/device"
	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
	"github.com/SilenWang/fydetab-flash-web/internal/stateful"
)

var logExportCancelFlag atomic.Bool

type logExportOptions struct {
	TimeoutMs       int64  `json:"timeoutMs"`
	ReadRetries     int    `json:"readRetries"`
	Root            string `json:"root"`
	MaxFileBytes    int64  `json:"maxFileBytes"`
	MaxTotalBytes   int64  `json:"maxTotalBytes"`
	BlockCacheBytes int64  `json:"blockCacheBytes"`
}

type logProbe struct {
	Mode      string              `json:"mode"`
	DevNo     int                 `json:"devNo"`
	Partition *stateful.Partition `json:"partition,omitempty"`
	Super     *ext4.Superblock    `json:"superblock,omitempty"`
}

type logExportPayload struct {
	OK         bool                `json:"ok"`
	Error      *stateful.Error     `json:"error,omitempty"`
	Device     *logProbe           `json:"device,omitempty"`
	Partition  *stateful.Partition `json:"partition,omitempty"`
	Superblock *ext4.Superblock    `json:"superblock,omitempty"`
	Plan       *logPlanSummary     `json:"plan,omitempty"`
	Export     *stateful.Report    `json:"export,omitempty"`
	ReadStats  *ext4.Stats         `json:"readStats,omitempty"`
	DurationMs int64               `json:"durationMs"`
}

type logPlanSummary struct {
	Root         string                 `json:"root"`
	ZipRoot      string                 `json:"zipRoot"`
	Files        int                    `json:"files"`
	Dirs         int                    `json:"dirs"`
	Symlinks     int                    `json:"symlinks"`
	Skipped      int                    `json:"skipped"`
	TotalBytes   int64                  `json:"totalBytes"`
	Warnings     []string               `json:"warnings,omitempty"`
	SkippedPaths []stateful.SkippedPath `json:"skippedPaths,omitempty"`
}

type logProgress struct {
	Phase      string      `json:"phase"`
	FilesDone  int         `json:"filesDone"`
	FilesTotal int         `json:"filesTotal"`
	BytesDone  int64       `json:"bytesDone"`
	BytesTotal int64       `json:"bytesTotal"`
	Percent    float64     `json:"percent"`
	Current    string      `json:"current,omitempty"`
	ReadStats  *ext4.Stats `json:"readStats,omitempty"`
}

// logExport is the JS entry point. args: opts object, onEvent, onChunk.
func logExport(_ js.Value, args []js.Value) any {
	opts := logExportOptions{}
	if len(args) > 0 && args[0].Type() == js.TypeObject {
		if err := json.Unmarshal([]byte(jsJSON(args[0])), &opts); err != nil {
			return promiseReject(fmt.Errorf("logExport: options: %w", err))
		}
	}
	if len(args) < 2 || args[1].Type() != js.TypeFunction {
		return promiseReject(errors.New("logExport: onEvent callback is required"))
	}
	if len(args) < 3 || args[2].Type() != js.TypeFunction {
		return promiseReject(errors.New("logExport: onChunk callback is required"))
	}
	onEvent := args[1]
	onChunk := args[2]

	return promise(func() ([]byte, error) {
		logExportCancelFlag.Store(false)
		payload := runLogExport(opts, onEvent, onChunk)
		return json.Marshal(payload)
	})
}

func logExportCancel(_ js.Value, _ []js.Value) any {
	logExportCancelFlag.Store(true)
	return promise(func() ([]byte, error) {
		return []byte(`{"ok":true}`), nil
	})
}

func runLogExport(opts logExportOptions, onEvent, onChunk js.Value) *logExportPayload {
	started := time.Now()
	payload := &logExportPayload{}

	emit := func(kind string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		onEvent.Invoke(kind, string(b))
	}
	failWith := func(err error) *logExportPayload {
		classified := stateful.AsError(err)
		payload.OK = false
		payload.Error = classified
		payload.DurationMs = time.Since(started).Milliseconds()
		emit("event", map[string]any{
			"level": "error", "message": classified.Message, "detail": classified.Detail, "kind": classified.Kind,
		})
		return payload
	}

	if shell == nil {
		return failWith(fmt.Errorf("%w: the core has no bridge yet", device.ErrNoDevice))
	}

	sess, mode, err := shell.ReadSession()
	if err != nil {
		switch {
		case errors.Is(err, device.ErrNoDevice):
			return failWith(&stateful.Error{
				Kind:    stateful.KindNoDevice,
				Message: "没有连接设备：先用 USB-C 数据线连接平板，并在页面上授权 0x2207 设备",
				Detail:  err.Error(),
			})
		case errors.Is(err, device.ErrNotLoader):
			return failWith(&stateful.Error{
				Kind:    stateful.KindNotLoader,
				Message: "设备当前是 MASKROM，读不到 STATE：请关机后按住 Vol+ 点一下电源进入 LOADER，或在页面上先做 Download Boot",
				Detail:  err.Error(),
			})
		default:
			return failWith(err)
		}
	}
	defer shell.EndReadSession()

	probe := &logProbe{Mode: mode.String()}
	if ds := shell.Exec("ld", nil, ""); ds.OK {
		probe.DevNo = ds.State.Current
	}
	payload.Device = probe
	emit("event", map[string]any{"level": "info", "message": "已连接设备，开始读取 STATE 分区（只读）", "tag": "connected"})

	reader := &sessionReader{session: sess}
	part, err := stateful.LocateState(reader)
	if err != nil {
		return failWith(err)
	}
	probe.Partition = part
	payload.Partition = part
	emit("event", map[string]any{
		"level": "info", "tag": "partition",
		"message": fmt.Sprintf("STATE 分区：LBA %d..%d，%d 字节（%.1f MiB）",
			part.FirstLBA, part.LastLBA, part.Bytes, float64(part.Bytes)/(1<<20)),
	})
	for _, w := range part.Warnings {
		emit("event", map[string]any{"level": "warn", "message": w})
	}

	lastEmit := time.Time{}
	throttle := func(p ext4.ReadProgress) {
		if time.Since(lastEmit) < 250*time.Millisecond {
			return
		}
		lastEmit = time.Now()
		emit("progress", logProgress{Phase: "read", Percent: 0, Current: "", ReadStats: &ext4.Stats{
			BlocksRead: p.BlocksRead, BytesRead: p.BytesRead, CacheHits: p.CacheHits,
		}})
	}
	fs, err := ext4.Open(reader, part.FirstLBA, ext4.Options{
		BlockCacheBytes: opts.BlockCacheBytes,
		ReadRetries:     opts.ReadRetries,
		OnRead:          throttle,
		Cancelled:       func() bool { return logExportCancelFlag.Load() },
	})
	if err != nil {
		return failWith(err)
	}
	super := fs.Superblock()
	probe.Super = &super
	payload.Superblock = &super
	emit("event", map[string]any{
		"level": "info", "tag": "superblock",
		"message": fmt.Sprintf("ext4：卷名 %s，块 %d 字节，inode %d 字节，%d 个块，特性 [%s]",
			super.VolumeName, super.BlockSize, super.InodeSize, super.Blocks, joinFeatures(super.Features.Names)),
	})
	if super.CsumOK != nil && !*super.CsumOK {
		emit("event", map[string]any{"level": "warn", "message": "ext4 超级块校验和不符：文件系统可能被改动或损坏，仍按只读方式尝试解析"})
	}
	if super.State != "clean" {
		emit("event", map[string]any{"level": "warn", "message": "ext4 未干净卸载（journal 未回放）；只读解析可能缺少最后写入的内容"})
	}

	exportOpts := stateful.ExportOptions{
		Root:          opts.Root,
		MaxFileBytes:  opts.MaxFileBytes,
		MaxTotalBytes: opts.MaxTotalBytes,
	}
	plan, err := stateful.BuildPlan(fs, exportOpts)
	if err != nil {
		return failWith(err)
	}
	payload.Plan = &logPlanSummary{
		Root: plan.Root, ZipRoot: plan.ZipRoot, Files: plan.Files, Dirs: plan.Dirs,
		Symlinks: plan.Symlinks, Skipped: plan.Skipped, TotalBytes: plan.TotalBytes,
		Warnings: plan.Warnings, SkippedPaths: plan.SkippedPaths,
	}
	emit("event", map[string]any{
		"level": "info", "tag": "plan",
		"message": fmt.Sprintf("日志目录：%d 个文件、%d 个目录、%d 个符号链接，共 %d 字节（%.1f MiB）",
			plan.Files, plan.Dirs, plan.Symlinks, plan.TotalBytes, float64(plan.TotalBytes)/(1<<20)),
	})
	for _, w := range plan.Warnings {
		emit("event", map[string]any{"level": "warn", "message": w})
	}
	emit("progress", logProgress{
		Phase: "write", FilesTotal: plan.Files + plan.Symlinks, BytesTotal: plan.TotalBytes,
	})

	sink := &chunkWriter{onChunk: onChunk, buf: make([]byte, 0, 128<<10)}
	report, err := stateful.WriteZip(fs, plan, sink, exportOpts, func(p stateful.WriteProgress) {
		if time.Since(lastEmit) < 150*time.Millisecond && p.Phase != "done" {
			return
		}
		lastEmit = time.Now()
		st := fs.Stats()
		emit("progress", logProgress{
			Phase: p.Phase, FilesDone: p.FilesDone, FilesTotal: p.FilesTotal,
			BytesDone: p.BytesDone, BytesTotal: p.BytesTotal, Percent: p.Percent,
			Current: p.Current, ReadStats: &st,
		})
	})
	if err != nil {
		return failWith(err)
	}
	if err := sink.Flush(); err != nil {
		return failWith(err)
	}
	// The caller assembles the zip from the chunks; report the byte count the
	// writer produced so the page can verify it received all of them.
	report.Partition = part
	stats := fs.Stats()
	payload.Export = report
	payload.ReadStats = &stats
	payload.OK = true
	payload.DurationMs = time.Since(started).Milliseconds()
	emit("event", map[string]any{
		"level": "info", "tag": "zip",
		"message": fmt.Sprintf("zip 已生成：%d 字节，sha256 %s，读取 %d 字节 / %d 个块（缓存命中 %d）",
			report.ZipBytes, report.ZipSha256, stats.BytesRead, stats.BlocksRead, stats.CacheHits),
	})
	return payload
}

// sessionReader adapts the rockusb session to the ext4.SectorReader interface.
type sessionReader struct {
	session *rockusb.Session
}

func (r *sessionReader) ReadLBAs(lba uint32, sectors int) ([]byte, error) {
	return r.session.ReadLBAs(lba, sectors)
}

// chunkWriter forwards the zip stream to JavaScript in bounded chunks. The
// buffer is the only copy the Go side keeps, so a 200 MiB log tree costs 128
// KiB of wasm heap while the page holds the archive as Blob parts.
type chunkWriter struct {
	onChunk js.Value
	buf     []byte
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		space := cap(w.buf) - len(w.buf)
		if space == 0 {
			w.emit(w.buf)
			w.buf = w.buf[:0]
			space = cap(w.buf)
		}
		n := len(p)
		if n > space {
			n = space
		}
		w.buf = append(w.buf, p[:n]...)
		p = p[n:]
	}
	return total, nil
}

func (w *chunkWriter) Flush() error {
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = w.buf[:0]
	}
	return nil
}

func (w *chunkWriter) emit(b []byte) {
	// Copy: the JS Uint8Array must not alias the Go buffer that is about to be
	// reused for the next chunk.
	cp := make([]byte, len(b))
	copy(cp, b)
	w.onChunk.Invoke(bytesToJS(cp))
}

func jsJSON(v js.Value) string {
	return js.Global().Get("JSON").Call("stringify", v).String()
}

func joinFeatures(names []string) string {
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ", "
		}
		out += n
	}
	return out
}
