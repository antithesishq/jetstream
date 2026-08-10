package world

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
)

// AddHiddenAccountForTest creates a real simulator account outside the
// listRepos roster. getRepo/PLC lookup can find it by DID, and it can emit
// signed live traffic, but AccountCount/ListReposPage still expose only the
// original cfg.Accounts accounts. This is useful for tests that need a repo
// reachable by DID but deliberately omitted from listRepos.
func (w *World) AddHiddenAccountForTest(ctx context.Context, initialRecords int) (int, Account, error) {
	w.mutationMu.Lock()
	defer w.mutationMu.Unlock()

	return w.addExtraAccountLocked(ctx, initialRecords)
}

// AddVisibleAccountForTest creates a real simulator account and APPENDS
// it to the listRepos roster: AccountCount and ListReposPage include it
// as the last roster position(s), in creation order. It exists for the
// merge-discovery probe — an account born after the SUT's bootstrap
// listRepos pass has paged by, so the post-merge discovery resume finds
// it. Two deliberate exclusions keep it inert everywhere else:
//
//   - The traffic generator still draws authors and targets from the
//     original cfg.Accounts only, so appending an account mid-run never
//     shifts the deterministic RNG draw stream.
//   - The account's initial records are committed via commitAndPersist
//     WITHOUT any firehose frame, so a ring-derived expected event log
//     (oracle.ExpectedEventLogFromFirehose) never contains them — the
//     account enters ground truth (AccountIndicesForTest) only through
//     its persisted repo, which final-state comparisons read directly.
func (w *World) AddVisibleAccountForTest(ctx context.Context, initialRecords int) (int, Account, error) {
	w.mutationMu.Lock()
	defer w.mutationMu.Unlock()

	idx, acct, err := w.addExtraAccountLocked(ctx, initialRecords)
	if err != nil {
		return 0, Account{}, err
	}
	old := w.extraVisibleIndices()
	next := make([]int, len(old), len(old)+1)
	copy(next, old)
	next = append(next, idx)
	w.extraVisible.Store(&next)
	return idx, acct, nil
}

// addExtraAccountLocked derives, persists, and bootstraps one account at
// the next free index at or above cfg.Accounts. Caller must hold
// mutationMu. Shared by the hidden and visible variants; visibility is
// purely a roster question decided by the caller.
func (w *World) addExtraAccountLocked(ctx context.Context, initialRecords int) (int, Account, error) {
	if err := ctx.Err(); err != nil {
		return 0, Account{}, err
	}
	if initialRecords < 0 {
		return 0, Account{}, fmt.Errorf("world: extra account initialRecords must be >= 0 (got %d)", initialRecords)
	}

	idx, err := w.nextExtraAccountIndex()
	if err != nil {
		return 0, Account{}, err
	}
	a, err := deriveAccount(w.cfg.Seed^0x207_207, idx)
	if err != nil {
		return 0, Account{}, fmt.Errorf("world: derive extra account %d: %w", idx, err)
	}

	b := w.db.NewBatch()
	defer func() { _ = b.Close() }()
	if err := w.saveAccount(b, a); err != nil {
		return 0, Account{}, err
	}
	if err := b.Commit(nil); err != nil {
		return 0, Account{}, fmt.Errorf("world: save extra account %d: %w", idx, err)
	}

	rp, err := newEmptyRepo(a)
	if err != nil {
		return 0, Account{}, err
	}
	r := bootstrapRecordRand(w.cfg.Seed^0x207_207, idx)
	for range initialRecords {
		rkey := newRkey(r)
		rec := generateRecord(r, collPost, string(a.DID))
		if err := rp.Create(collPost, rkey, rec); err != nil {
			return 0, Account{}, fmt.Errorf("world: extra bootstrap create %s/%s on %d: %w", collPost, rkey, idx, err)
		}
	}
	if _, err := w.commitAndPersist(a, rp); err != nil {
		return 0, Account{}, err
	}

	acct, err := w.LoadAccount(idx)
	if err != nil {
		return 0, Account{}, err
	}
	return idx, acct, nil
}

func (w *World) nextExtraAccountIndex() (int, error) {
	for idx := w.cfg.Accounts; idx < w.cfg.Accounts+1024; idx++ {
		_, closer, err := w.db.Get(keyAccountDID(idx))
		if err == nil {
			_ = closer.Close()
			continue
		}
		if errors.Is(err, pebble.ErrNotFound) {
			return idx, nil
		}
		return 0, fmt.Errorf("world: probe extra account %d: %w", idx, err)
	}
	return 0, fmt.Errorf("world: exhausted extra account index search from %d", w.cfg.Accounts)
}
