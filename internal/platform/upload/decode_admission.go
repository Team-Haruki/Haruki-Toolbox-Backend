package upload

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"

	"golang.org/x/sync/semaphore"
)

// The decode limits leave a wide margin over real documents, so one upload may
// still take hundreds of MiB, and several uploads run side by side. What they
// take together is bounded by the estimated size of the decoded and restored
// document, which is known before anything is allocated:
//
//   - an ordinary document, up to ordinaryDocumentBytes, never waits here; the
//     upload concurrency bounds how many there are
//   - larger ones share a budget and keep their part of it until their data is
//     stored. A document over the whole budget is admitted alone.
//
// The largest real suites are around the boundary. The estimate is of live
// memory: the garbage collector lets the process grow to about twice that.
const (
	ordinaryDocumentBytes = 64 << 20

	// DefaultLargeDocumentBudgetBytes holds three to five of the largest real
	// suites, by region.
	DefaultLargeDocumentBudgetBytes = 512 << 20

	// largeDocumentWait bounds the wait of a request, whose context has no
	// deadline. A caller with a deadline of its own waits that long.
	largeDocumentWait = 30 * time.Second

	// Room goes round the callers: each takes part with one large document at a
	// time, in work or waiting for room, and its others are in line behind that.
	// Every one that waits holds the upload and its decrypted copy, so their number
	// is limited.
	largeDocumentTurns            = 16
	largeDocumentWaiters          = 16
	largeDocumentWaitersPerCaller = 4
)

// ErrLargeDocumentsBusy refuses a large document that found no room in time. It
// says nothing about the document: the same upload can be sent again.
var ErrLargeDocumentsBusy = errors.New("too many large documents are being processed")

// DocumentBudget is the memory all large documents of the process share.
type DocumentBudget struct {
	total    int64
	ordinary int64
	wait     time.Duration
	turns    *fairslots.Gate
	room     *semaphore.Weighted
}

// NewDocumentBudget returns a budget of total estimated bytes; a total that is
// not positive means DefaultLargeDocumentBudgetBytes.
func NewDocumentBudget(total int64) *DocumentBudget {
	if total <= 0 {
		total = DefaultLargeDocumentBudgetBytes
	}
	return &DocumentBudget{
		total: total, ordinary: ordinaryDocumentBytes, wait: largeDocumentWait,
		turns: fairslots.New(largeDocumentTurns, largeDocumentWaiters), room: semaphore.NewWeighted(total),
	}
}

var defaultDocumentBudget = NewDocumentBudget(0)

// ParkFunc runs a wait that may take long. The caller gives up what others need
// meanwhile, such as its place among the running uploads. Nil just waits.
type ParkFunc func(wait func() error) error

// admit waits for room for a document of the given cost, which counts towards the
// share of caller. Call release once the document is no longer needed; it may be
// called repeatedly.
func (b *DocumentBudget) admit(ctx context.Context, caller string, cost int64, park ParkFunc) (release func(), err error) {
	if cost <= b.ordinary {
		return func() {}, nil
	}
	share := min(cost, b.total)
	turn := fairslots.Share{Name: caller, Running: 1, Waiting: largeDocumentWaitersPerCaller}
	endTurn, _, hasTurn := b.turns.Acquire(ctx, 0, turn)
	hasRoom := hasTurn && b.room.TryAcquire(share)
	release = sync.OnceFunc(func() {
		if hasRoom {
			b.room.Release(share)
		}
		if hasTurn {
			endTurn()
		}
	})
	if hasRoom {
		return release, nil
	}
	if park == nil {
		park = func(wait func() error) error { return wait() }
	}
	err = park(func() error {
		defer perfstats.Track(perfstats.DocumentAdmission)()
		waitCtx, cancel := ctx, context.CancelFunc(func() {})
		_, bounded := ctx.Deadline()
		if !bounded {
			waitCtx, cancel = context.WithTimeout(ctx, b.wait)
		}
		defer cancel()
		if !hasTurn {
			if bounded {
				endTurn, hasTurn = b.turns.Wait(waitCtx, turn)
			} else {
				endTurn, _, hasTurn = b.turns.Acquire(waitCtx, b.wait, turn)
			}
			if !hasTurn {
				return fmt.Errorf("%w: no turn for a document of about %d MiB", ErrLargeDocumentsBusy, cost>>20)
			}
		}
		if err := b.room.Acquire(waitCtx, share); err != nil {
			return fmt.Errorf("%w: no room for a document of about %d MiB in a budget of %d MiB: %w", ErrLargeDocumentsBusy, cost>>20, b.total>>20, err)
		}
		hasRoom = true
		return nil
	})
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// documentCost estimates what a document takes until it is stored. Arrays count
// as rows only where something restores them.
func documentCost(size msgpackcodec.Size, restores bool) int64 {
	cost := int64(size.Memory)
	if restores {
		cost += int64(size.Restored)
	}
	return cost
}

// DocumentTooLarge reports an upload refused for what it would take in memory,
// as opposed to one that cannot be read.
func DocumentTooLarge(err error) bool {
	_, decoding := errors.AsType[*msgpackcodec.LimitError](err)
	_, restoring := errors.AsType[*nuverserestore.RowLimitError](err)
	_, storing := errors.AsType[*gamedata.ColumnLimitError](err)
	return decoding || restoring || storing
}
