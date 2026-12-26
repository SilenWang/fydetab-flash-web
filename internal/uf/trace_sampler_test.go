package uf

import (
	"fmt"
	"testing"

	"github.com/SilenWang/fydetab-flash-web/internal/rockusb"
)

// exchange returns the three transfers one WRITE_LBA exchange makes, with the
// seq numbering the runner's tracer gives them.
func exchange(seq, lba int) []rockusb.Transfer {
	return []rockusb.Transfer{
		{Seq: seq, Kind: "bulk-out", Op: int(OpWriteLBA), OpName: "RKU_WriteLBA", Stage: "cbw", Length: 31, DurationMs: 0.2, Status: "ok"},
		{Seq: seq + 1, Kind: "bulk-out", Op: int(OpWriteLBA), OpName: "RKU_WriteLBA", Stage: "data", Length: 65536, DurationMs: 4.8, Status: "ok",
			Note: fmt.Sprintf("lba=0x%x sectors=128", lba)},
		{Seq: seq + 2, Kind: "bulk-in", Op: int(OpWriteLBA), OpName: "RKU_WriteLBA", Stage: "csw", Length: 13, DurationMs: 1.1, Status: "ok"},
	}
}

func TestTraceSamplerKeepsWholeExchanges(t *testing.T) {
	// A small head and short stride phases make the drop positions easy to hit.
	s := NewTraceSampler(2, 2)
	var kept []int
	for i := 0; i < 40; i++ {
		tr := exchange(i*3+1, i)
		got := []bool{}
		for _, x := range tr {
			got = append(got, s.Admit(x))
		}
		if got[0] != got[1] || got[0] != got[2] {
			t.Fatalf("exchange %d split: cbw=%v data=%v csw=%v", i, got[0], got[1], got[2])
		}
		if got[0] {
			kept = append(kept, i)
		}
	}
	// The head is always kept, including the very first exchanges.
	for _, i := range []int{0, 1} {
		found := false
		for _, k := range kept {
			if k == i {
				found = true
			}
		}
		if !found {
			t.Fatalf("head exchange %d was dropped; kept=%v", i, kept)
		}
	}
	// Sampling must not stop early: a kept exchange has to appear in the last
	// quarter of the run, not only at the start.
	tail := false
	for _, k := range kept {
		if k >= 30 {
			tail = true
		}
	}
	if !tail {
		t.Fatalf("no exchange kept near the end; kept=%v", kept)
	}
	// And it must actually drop something, otherwise the bound is meaningless.
	if len(kept) >= 40 {
		t.Fatalf("sampler kept every exchange: kept=%v", kept)
	}
	st := s.Stats()
	if st.ExchangesSeen != 40 || st.ExchangesKept != len(kept) || st.TransfersKept != len(kept)*3 {
		t.Fatalf("stats disagree with decisions: %+v, kept=%d", st, len(kept))
	}
}

func TestTraceSamplerNeverDropsFailureOrRetryEvidence(t *testing.T) {
	s := NewTraceSampler(1, 1)
	// Run enough exchanges that some are dropped, then fail one of the dropped
	// exchanges and retry another: both must come through regardless.
	var droppedCBW int = -1
	for i := 0; i < 20; i++ {
		tr := exchange(i*3+1, i)
		if !s.Admit(tr[0]) && droppedCBW < 0 && i > 0 {
			droppedCBW = i
			// The cbw itself was dropped; a failed csw on this exchange is kept.
			if s.Admit(tr[1]) {
				t.Fatalf("data stage of dropped exchange %d must be dropped", i)
			}
			failed := tr[2]
			failed.Status = "error"
			failed.Note = "bulk IN: stall"
			if !s.Admit(failed) {
				t.Fatalf("failed csw of a dropped exchange %d must be kept", i)
			}
			// A retry (attempt 2) is kept even when its exchange was sampled
			// out, and its data/csw follow so the retry has a complete timing.
			retry := exchange(9000, i)
			retry[0].Attempt = 2
			if !s.Admit(retry[0]) {
				t.Fatalf("retried cbw of a dropped exchange %d must be kept", i)
			}
			if !s.Admit(retry[1]) || !s.Admit(retry[2]) {
				t.Fatalf("a kept retried exchange %d must keep its data and csw", i)
			}
			continue
		}
		for _, x := range tr[1:] {
			s.Admit(x)
		}
	}
	if droppedCBW < 0 {
		t.Fatal("test never produced a dropped exchange")
	}
}

func TestTraceSamplerBoundsThePageLog(t *testing.T) {
	// 200k exchanges is well past a 3.8 GiB image at the 128-sector default
	// (~62k exchanges); the page log holds 5000 entries total.
	s := NewTraceSampler(DefaultTraceHeadExchanges, DefaultTraceGrowEvery)
	const exchanges = 200_000
	for i := 0; i < exchanges; i++ {
		for _, x := range exchange(i*3+1, i) {
			s.Admit(x)
		}
	}
	st := s.Stats()
	if st.ExchangesSeen != exchanges {
		t.Fatalf("seen = %d, want %d", st.ExchangesSeen, exchanges)
	}
	if st.ExchangesKept > 400 {
		t.Fatalf("kept %d exchanges; the page log budget is exceeded", st.ExchangesKept)
	}
	if st.TransfersKept > 1200 {
		t.Fatalf("kept %d transfers; the page log budget is exceeded", st.TransfersKept)
	}
	if st.ExchangesKept < 50 {
		t.Fatalf("kept only %d exchanges; too sparse to be useful", st.ExchangesKept)
	}
}

func TestTransferEventOfKeepsTheDiagnosticFields(t *testing.T) {
	tr := rockusb.Transfer{
		Seq: 12, Kind: "bulk-out", Op: int(OpWriteLBA), OpName: "RKU_WriteLBA", Stage: "data",
		Attempt: 1, Length: 65536, DurationMs: 4.8, Status: "ok", Note: "lba=0x40 sectors=128",
	}
	ev := TransferEventOf(tr)
	if ev.Seq != 12 || ev.Stage != "data" || ev.Length != 65536 || ev.DurationMs != 4.8 {
		t.Fatalf("event lost a diagnostic field: %+v", ev)
	}
	if ev.OpName != "RKU_WriteLBA" || ev.Note != "lba=0x40 sectors=128" || ev.Kind != "bulk-out" {
		t.Fatalf("event lost its context: %+v", ev)
	}
}
