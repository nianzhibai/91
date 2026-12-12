package scriptcrawler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/crawljob"
)

type importJobOutcome struct {
	seq       uint64
	candidate Candidate
	item      Item
	prepared  *PreparedImport
	outcome   ImportOutcome
	err       error
}

// crawlConcurrent pipelines serial crawler.v3 discover/resolve commands with a
// bounded pool of concurrent media downloads and analysis while committing
// catalog admissions strictly in discovery order.
//
// Ownership and invariants:
//   - Only this coordinator goroutine touches scriptSession, t.Result, and
//     CommitImport (catalog admission + staged-file publication).
//   - Strict target accounting: r.NewVideos + bufferedPotential + inFlight <= r.TargetNew always.
//   - Source identity locking: at most one in-flight/uncommitted item per source_id.
//   - Canonical duplicate ownership matches serial execution because items
//     always commit in exact discovery sequence.
//   - On acquisition stop/timeout, new commands stop immediately while already
//     completed downloads finish committing under processingCtx before returning.
func (c *Crawler) crawlConcurrent(ctx, processingCtx context.Context, t *Task, s *scriptSession, concurrency int) error {
	r := &t.Result
	var cursor *string
	cursors := map[string]bool{}
	pages := map[string]bool{}
	candidates := map[string]bool{}
	seenSources := map[string]bool{}
	inFlightSources := map[string]int{}

	resultsCh := make(chan importJobOutcome, concurrency*2)
	buffered := make(map[uint64]importJobOutcome)
	var wg sync.WaitGroup
	var nextDispatchSeq, nextApplySeq uint64
	inFlight := 0
	bufferedPotential := 0
	var deferredCancelErr error

	releaseSource := func(sourceID string) {
		if sourceID == "" {
			return
		}
		if n := inFlightSources[sourceID] - 1; n <= 0 {
			delete(inFlightSources, sourceID)
		} else {
			inFlightSources[sourceID] = n
		}
	}

	applyOrdered := func() {
		for {
			out, ok := buffered[nextApplySeq]
			if !ok {
				return
			}
			delete(buffered, nextApplySeq)
			nextApplySeq++

			if out.prepared != nil {
				bufferedPotential--
			}

			outcome := out.outcome
			err := out.err
			if err == nil && out.prepared != nil {
				if r.NewVideos >= r.TargetNew {
					out.prepared.Cleanup()
					releaseSource(out.item.SourceID)
					continue
				}
				outcome, err = c.Importer.CommitImport(processingCtx, out.prepared)
			}
			releaseSource(out.item.SourceID)

			if err != nil {
				if ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, context.Cause(ctx))) && !errors.Is(err, errOperationTimeout) {
					if deferredCancelErr == nil {
						deferredCancelErr = ctx.Err()
					}
					continue
				}
				code := "import_failed"
				if errors.Is(err, errOperationTimeout) {
					code = "operation_timeout"
				}
				r.AddIssue(crawljob.Issue{Stage: "import", DiscoveryKey: out.candidate.DiscoveryKey, Code: code, Message: applog.Redact(err.Error())})
				continue
			}
			if out.item.SourceID != "" {
				seenSources[out.item.SourceID] = true
			}
			switch outcome {
			case ImportAdded:
				r.NewVideos++
				r.ImportedVideoIDs = append(r.ImportedVideoIDs, importVideoID(r.DriveID, out.item.SourceID))
			case ImportKnown:
				r.Known++
			case ImportDuplicate:
				r.Duplicates++
			}
		}
	}

	consumeOutcome := func(out importJobOutcome) {
		inFlight--
		if out.err == nil && out.prepared != nil {
			bufferedPotential++
		}
		buffered[out.seq] = out
		applyOrdered()
		if processingCtx.Err() == nil {
			saveCtx, cancel := context.WithTimeout(processingCtx, 5*time.Second)
			_ = t.saveThrottled(saveCtx)
			cancel()
		}
	}

	waitOne := func() {
		out := <-resultsCh
		consumeOutcome(out)
	}

	drainReady := func() {
		for {
			select {
			case out := <-resultsCh:
				consumeOutcome(out)
			default:
				return
			}
		}
	}

	drainAll := func() {
		for inFlight > 0 {
			waitOne()
		}
		wg.Wait()
		for _, out := range buffered {
			out.prepared.Cleanup()
		}
		clear(buffered)
		bufferedPotential = 0
	}

	for r.NewVideos < r.TargetNew {
		for inFlight > 0 && r.NewVideos+bufferedPotential+inFlight >= r.TargetNew {
			waitOne()
		}
		if r.NewVideos >= r.TargetNew {
			r.StopReason = "target_reached"
			break
		}
		if err := ctx.Err(); err != nil {
			drainAll()
			return err
		}
		if err := t.stageThrottled(ctx, "discover"); err != nil {
			drainAll()
			return err
		}
		var page *pageResponse
		err := t.operation(ctx, func() error {
			r.DiscoverCalls++
			var err error
			page, err = s.Discover(ctx, cursor, c.cfg.PageSize)
			return err
		})
		if err != nil {
			drainAll()
			return err
		}
		pending, err := c.filterDiscoveryPage(ctx, r, page, pages, cursors, candidates)
		if err != nil {
			drainAll()
			return err
		}

		for _, candidate := range pending {
			drainReady()
			for inFlight >= concurrency ||
				(inFlight > 0 && r.NewVideos+bufferedPotential+inFlight >= r.TargetNew) ||
				(candidate.SourceID != "" && inFlightSources[candidate.SourceID] > 0) {
				waitOne()
			}
			if r.NewVideos >= r.TargetNew {
				break
			}
			if err := ctx.Err(); err != nil {
				drainAll()
				return err
			}
			if candidate.SourceID != "" && seenSources[candidate.SourceID] {
				r.Known++
				if err := c.cfg.Catalog.BindCrawlerDiscovery(ctx, r.DriveID, candidate.DiscoveryKey, candidate.SourceID); err != nil {
					drainAll()
					return err
				}
				continue
			}
			if err := t.stageThrottled(ctx, "resolve"); err != nil {
				drainAll()
				return err
			}
			var item Item
			err := t.operation(ctx, func() error {
				r.ResolveCalls++
				var err error
				item, err = s.Resolve(ctx, candidate)
				return err
			})
			if err != nil {
				var failure *ScriptError
				if errors.As(err, &failure) && failure.Scope == "item" && failure.Code != "auth_required" {
					r.AddIssue(crawljob.Issue{Stage: "resolve", DiscoveryKey: candidate.DiscoveryKey, Code: failure.Code, Message: applog.Redact(failure.Message)})
					continue
				}
				drainAll()
				return err
			}
			r.Resolved++

			// When discovery omitted source_id, wait if an identical resolved
			// source_id is already in flight or awaiting ordered commit.
			for inFlightSources[item.SourceID] > 0 {
				waitOne()
			}
			if seenSources[item.SourceID] {
				r.Known++
				if err := c.cfg.Catalog.BindCrawlerDiscovery(processingCtx, r.DriveID, candidate.DiscoveryKey, item.SourceID); err != nil {
					drainAll()
					return err
				}
				continue
			}
			if r.NewVideos >= r.TargetNew {
				break
			}
			if err := ctx.Err(); err != nil {
				drainAll()
				return err
			}

			stageCtx, stageCancel := context.WithTimeout(processingCtx, 5*time.Second)
			err = t.stageThrottled(stageCtx, "import")
			stageCancel()
			if err != nil {
				drainAll()
				return err
			}

			seq := nextDispatchSeq
			nextDispatchSeq++
			inFlight++
			inFlightSources[item.SourceID]++
			wg.Add(1)
			go func(seq uint64, cand Candidate, resolved Item) {
				defer wg.Done()
				prepared, outcome, err := c.Importer.PrepareImport(ctx, processingCtx, resolved)
				resultsCh <- importJobOutcome{
					seq:       seq,
					candidate: cand,
					item:      resolved,
					prepared:  prepared,
					outcome:   outcome,
					err:       err,
				}
			}(seq, candidate, item)
		}

		// Before advancing to the next page (or ending on exhaustion), settle
		// enough in-flight work to know whether target_new has been reached.
		if page.NextCursor == nil || ctx.Err() != nil {
			drainAll()
		} else {
			for inFlight > 0 && r.NewVideos+bufferedPotential+inFlight >= r.TargetNew {
				waitOne()
			}
		}

		if processingCtx.Err() == nil {
			saveCtx, saveCancel := context.WithTimeout(processingCtx, 5*time.Second)
			err = t.save(saveCtx)
			saveCancel()
			if err != nil {
				drainAll()
				return err
			}
		}
		applog.Info(ctx, fmt.Sprintf("Discovery page=%d checked=%d known=%d new=%d duplicates=%d", r.Pages, r.Checked, r.Known, r.NewVideos, r.Duplicates), "stage", "discover")
		if r.NewVideos >= r.TargetNew {
			r.StopReason = "target_reached"
			break
		}
		if ctx.Err() != nil {
			drainAll()
			return ctx.Err()
		}
		if r.StopReason != "" {
			break
		}
		if page.NextCursor == nil {
			r.StopReason = "source_exhausted"
			break
		}
		cursor = page.NextCursor
	}

	drainAll()
	if r.NewVideos >= r.TargetNew && r.StopReason == "" {
		r.StopReason = "target_reached"
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if deferredCancelErr != nil {
		return deferredCancelErr
	}
	return s.Stop(ctx, r.StopReason)
}
