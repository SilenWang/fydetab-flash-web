// Package stateful locates the ChromeOS STATE partition in a device's GPT and
// exports the ThoriumOS debug log directory from its ext4 filesystem.
//
// Everything in this package is read-only. It never opens a write path, never
// replays the journal and never mounts anything; the only device primitive it
// uses is READ_LBA through ext4.SectorReader.
package stateful

import (
	"errors"
	"fmt"

	"github.com/SilenWang/fydetab-flash-web/internal/ext4"
)

// Error kinds surfaced to the page. The page maps each kind to one actionable
// sentence, so the set is closed and small on purpose.
const (
	KindNoDevice    = "no-device"    // no device selected / listed
	KindNotLoader   = "not-loader"   // device is MASKROM; READ_LBA needs LOADER
	KindNoPartition = "no-partition" // GPT has no usable STATE partition
	KindExt4        = "ext4-invalid" // STATE exists but is not a readable ext4
	KindNoLogs      = "no-logs"      // /thoriumos-debug-logs is missing
	KindRead        = "device-read"  // READ_LBA failed (timeout, erase fill, ...)
	KindUnsupported = "unsupported"  // ext4 feature this reader refuses
	KindCancelled   = "cancelled"    // the user cancelled
	KindInternal    = "internal"     // a bug or an unclassified failure
)

// Error is the classified failure the page renders. Message is human-readable
// (Chinese, matching the rest of the page's log output); Detail carries the
// underlying error for the NDJSON log. The unexported cause keeps errors.Is
// working without leaking into JSON.
type Error struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
	cause   error
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Message + ": " + e.Detail
	}
	return e.Message
}

// Unwrap exposes the underlying sentinel.
func (e *Error) Unwrap() error { return e.cause }

func fail(kind, message string, cause error) error {
	e := &Error{Kind: kind, Message: message, cause: cause}
	if cause != nil {
		e.Detail = cause.Error()
	}
	return e
}

// KindOf extracts the error kind; unrecognised errors are KindInternal.
func KindOf(err error) string {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindInternal
}

// AsError converts any error into the JSON-friendly classified form.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, ext4.ErrCancelled) {
		return &Error{Kind: KindCancelled, Message: "已取消导出", Detail: err.Error(), cause: err}
	}
	if errors.Is(err, ext4.ErrNotExt4) {
		return &Error{Kind: KindExt4, Message: "STATE 分区里没有可解析的 ext4 超级块", Detail: err.Error(), cause: err}
	}
	if errors.Is(err, ext4.ErrUnsupported) {
		return &Error{Kind: KindUnsupported, Message: "STATE 的 ext4 使用了暂不支持的特性", Detail: err.Error(), cause: err}
	}
	if errors.Is(err, ext4.ErrCorrupt) {
		return &Error{Kind: KindExt4, Message: "STATE 的 ext4 结构校验失败（文件系统可能损坏）", Detail: err.Error(), cause: err}
	}
	if errors.Is(err, ext4.ErrRead) || ext4.IsReadError(err) {
		return &Error{Kind: KindRead, Message: "读取 STATE 分区失败", Detail: err.Error(), cause: err}
	}
	return &Error{Kind: KindInternal, Message: fmt.Sprintf("内部错误：%v", err), Detail: err.Error(), cause: err}
}
