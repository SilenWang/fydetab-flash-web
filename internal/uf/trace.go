package uf

import "github.com/SilenWang/fydetab-flash-web/internal/rockusb"

// The page keeps its log in a bounded ring (5000 entries, web/app/logs.js) and
// exports it as NDJSON. A multi-GiB write makes ~10^5 USB transfers, so feeding
// every one of them into that ring would push the run's own events (start,
// probe result, phases, failures) out of it before the user can export.
//
// TraceSampler is the smallest policy that keeps the evidence without the
// flood: it decides keep/drop per *exchange* (one cbw + data + csw), so the
// three timings of a block always arrive together, and it thins the rest
// geometrically — the first exchanges are all kept (device setup, the
// WRITE_LBA probe, GPT/IDB), then every kept exchange doubles the stride.
// Coverage stays spread across the whole run while the number kept grows only
// with log(run length): about 700 transfers for 3.8 GiB at the 128-sector
// default.

const (
	// DefaultTraceHeadExchanges is the number of exchanges always kept from
	// the start of a run. It covers Test Device / Check Chip / Get FlashInfo /
	// the probe / the GPT stage, where the small transfers and the probe
	// answers are the interesting ones.
	DefaultTraceHeadExchanges = 32
	// DefaultTraceGrowEvery doubles the sampling stride after this many kept
	// exchanges.
	DefaultTraceGrowEvery = 16
)

// TransferEvent is one USB transfer as the page receives it: the fields a
// diagnosis of a slow write needs, in the M0 probe's vocabulary.
//
// Stage + Length + DurationMs answer the question a 13 MB/s write raises: is
// the time spent moving the 64 KiB payload (data), or waiting on the device's
// answer to each exchange (cbw/csw)? Folded into one MB/s number the
// sub-millisecond cbw and csw stages are invisible, so the page keeps one line
// per sampled transfer instead.
type TransferEvent struct {
	Seq        int     `json:"seq"`
	Kind       string  `json:"kind,omitempty"`
	Op         int     `json:"op,omitempty"`
	OpName     string  `json:"opName,omitempty"`
	Stage      string  `json:"stage,omitempty"`
	Attempt    int     `json:"attempt,omitempty"`
	Length     int     `json:"length"`
	DurationMs float64 `json:"durationMs"`
	Status     string  `json:"status,omitempty"`
	Note       string  `json:"note,omitempty"`
}

// TransferEventOf projects a recorded transfer onto the page's trace shape.
func TransferEventOf(t rockusb.Transfer) TransferEvent {
	return TransferEvent{
		Seq:        t.Seq,
		Kind:       t.Kind,
		Op:         t.Op,
		OpName:     t.OpName,
		Stage:      t.Stage,
		Attempt:    t.Attempt,
		Length:     t.Length,
		DurationMs: t.DurationMs,
		Status:     t.Status,
		Note:       t.Note,
	}
}

// TraceSampleStats summarises what one TraceSampler kept, so the page can say
// how much of the trace was sampled instead of letting a reader mistake the
// kept lines for the whole run.
type TraceSampleStats struct {
	ExchangesSeen int `json:"exchangesSeen"`
	ExchangesKept int `json:"exchangesKept"`
	TransfersKept int `json:"transfersKept"`
}

// TraceSampler filters a run's transfers for the page log. See the file comment
// for the policy. It is not safe for concurrent use; the runner calls Trace
// from a single goroutine.
type TraceSampler struct {
	head      int
	growEvery int

	seen      int
	kept      int
	transfers int
	stride    int
	next      int
	keep      bool
}

// NewTraceSampler builds a sampler. head is how many leading exchanges are
// always kept; growEvery is how many kept exchanges pass before the stride
// doubles. Out-of-range values fall back to the defaults (negative head is
// treated as zero so a caller can ask for "sampled from the first exchange").
func NewTraceSampler(head, growEvery int) *TraceSampler {
	if head < 0 {
		head = 0
	}
	if growEvery < 1 {
		growEvery = DefaultTraceGrowEvery
	}
	return &TraceSampler{
		head:      head,
		growEvery: growEvery,
		stride:    1,
		next:      head + 1,
	}
}

// Admit reports whether this transfer belongs in the page log. An exchange
// starts at its cbw (or at a transfer without a stage, i.e. a vendor control
// transfer) and its data/csw inherit that decision. Retries and failed or
// short transfers are never sampled away: they are the evidence a failure is
// diagnosed from.
func (s *TraceSampler) Admit(t rockusb.Transfer) bool {
	if t.Stage == "cbw" || t.Stage == "" {
		s.seen++
		s.keep = s.decide()
	}
	keep := s.keep
	if t.Attempt > 1 || (t.Status != "" && t.Status != "ok") {
		// Keep the exchange's other stages too: a retried or failed transfer is
		// only useful next to the timing of the stages around it.
		keep = true
		s.keep = true
	}
	if keep {
		s.transfers++
	}
	return keep
}

// decide picks the keep/drop decision for the exchange just started.
func (s *TraceSampler) decide() bool {
	if s.seen > s.head && s.seen < s.next {
		return false
	}
	s.kept++
	s.next = s.seen + s.stride
	if s.kept%s.growEvery == 0 {
		s.stride *= 2
	}
	return true
}

// Stats returns the running counts.
func (s *TraceSampler) Stats() TraceSampleStats {
	return TraceSampleStats{
		ExchangesSeen: s.seen,
		ExchangesKept: s.kept,
		TransfersKept: s.transfers,
	}
}
