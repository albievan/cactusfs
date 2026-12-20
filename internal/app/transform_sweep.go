package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/ports"
)

// transformSweepScan bounds how many buckets one refresh looks at for a
// sweep of numbers: each costs a read of its rules.
const transformSweepScan = 16

// transformSweeps is what a session knows of the sweeps of the numbers of
// numbered copies (ADR-0049 item 5): the rules each bucket was last swept
// to, the buckets whose transformations went, and where the next refresh
// begins to look. It is guarded by the session's mu.
type transformSweeps struct {
	// swept is, by bucket, the IDs of the rules - sorted and joined by
	// ',' - kept by its last sweep that left nothing more.
	swept map[string]string
	// pending are the buckets whose transformations went - removed, or
	// the bucket deleted - which are looked at until they are swept.
	pending map[string]bool
	// next is the name the next look begins at, round the buckets.
	next string
}

// due marks a bucket whose transformations went.
func (t *transformSweeps) due(name string) {
	if t.pending == nil {
		t.pending = map[string]bool{}
	}
	t.pending[name] = true
}

// sweepCandidates returns the buckets that may need a sweep - those with
// transformations, and those whose transformations went - in the order of
// their names, from where the last look stopped round to it.
func (s *deliverySession) sweepCandidates() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.transforms)+len(s.numberSweeps.pending))
	for name := range s.transforms {
		names = append(names, name)
	}
	for name := range s.numberSweeps.pending {
		if s.transforms[name] == nil {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	at, _ := slices.BinarySearch(names, s.numberSweeps.next)
	return append(names[at:], names[:at]...)
}

// sweepTransformNumbers proposes at most one bounded sweep of the numbers of
// numbered copies (ADR-0049 item 5) for a bucket that may hold numbers of
// rules it no longer has: one this session has not swept yet - a leader
// learns nothing of the sweeps of the one before - one whose rules lost an
// ID since it was swept, or one whose transformations went or which was
// deleted. It looks at no more than transformSweepScan buckets, reading the
// rules of each, round them from where it stopped. A sweep that leaves more
// is asked again at the next refresh. The store keeps the rules of the
// bucket's transformations as they stand when the sweep is applied, so a
// sweep that is late removes nothing of a rule there is. Below metadata
// level 15 nothing is numbered, and nothing is swept.
func (w *DeliveryWorker) sweepTransformNumbers(ctx context.Context, s *deliverySession) {
	if w.transforms == nil || w.transforms.Numbers == nil || w.transforms.Rules == nil || !w.isActive() {
		return
	}
	candidates := s.sweepCandidates()
	for i, name := range candidates {
		if i == transformSweepScan || ctx.Err() != nil {
			return
		}
		keep, gone, ok := w.rulesKept(ctx, name)
		if !ok {
			continue
		}
		joined := strings.Join(keep, ",")
		if s.sweptTo(name, keep, joined, gone) {
			continue
		}
		sweepCtx, cancel := metaContext(ctx)
		more, err := w.transforms.Numbers.SweepTransformNumbers(sweepCtx, name, keep, bucket.MaxTransformSweep)
		cancel()
		var below *ports.BelowLevelError
		switch {
		case errors.As(err, &below):
			more = false
		case err != nil:
			if ctx.Err() == nil {
				w.logger.WarnContext(ctx, "the numbers of removed transformations could not be swept; swept again in a while",
					slog.String("bucket", name), slog.String("reason", transformErrorKind(err)))
			}
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.numberSweeps.next = name
		if more {
			return
		}
		s.numberSweeps.record(name, joined, gone && s.transforms[name] == nil)
		if i+1 < len(candidates) {
			s.numberSweeps.next = candidates[i+1]
		}
		return
	}
}

// sweptTo reports whether a bucket needs no sweep: it was swept to rules
// of which keep - its rules now, joined as joined - lost none. It then
// records keep as what it was swept to.
func (s *deliverySession) sweptTo(name string, keep []string, joined string, gone bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, swept := s.numberSweeps.swept[name]
	if !swept || !keepsAll(keep, last) {
		return false
	}
	s.numberSweeps.record(name, joined, gone && s.transforms[name] == nil)
	return true
}

// record notes that a bucket was swept to the rules joined, with nothing
// left: a bucket that is gone is forgotten.
func (t *transformSweeps) record(name, joined string, forget bool) {
	delete(t.pending, name)
	if forget {
		delete(t.swept, name)
		return
	}
	if t.swept == nil {
		t.swept = map[string]string{}
	}
	t.swept[name] = joined
}

// rulesKept reads the IDs of the rules of a bucket's transformations,
// sorted: none, and gone, for a bucket that is not there. It reports false
// when they cannot be read now.
func (w *DeliveryWorker) rulesKept(ctx context.Context, name string) (keep []string, gone, ok bool) {
	readCtx, cancel := metaContext(ctx)
	document, err := w.transforms.Rules.GetBucketConfig(readCtx, name, bucket.ConfigTransformations)
	cancel()
	switch {
	case errors.Is(err, domain.ErrBucketNotFound):
		return nil, true, true
	case err != nil:
		return nil, false, false
	case len(document) == 0:
		return nil, false, true
	}
	rules, err := bucket.ParseTransformations(document)
	if err != nil {
		return nil, false, false
	}
	for _, rule := range rules.Rules {
		keep = append(keep, rule.ID)
	}
	slices.Sort(keep)
	return keep, false, true
}

// keepsAll reports whether keep, sorted, holds every ID of last (sorted,
// joined by ',').
func keepsAll(keep []string, last string) bool {
	if last == "" {
		return true
	}
	for id := range strings.SplitSeq(last, ",") {
		if _, found := slices.BinarySearch(keep, id); !found {
			return false
		}
	}
	return true
}
