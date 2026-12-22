// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"
)

// Retention forgets what a store keeps only for a window: the journal's
// finished records older than the window (design 010). A record still waiting
// for the sink is kept whatever its age, because delivery decides when it
// ends, not the retention.
type Retention struct {
	store  Store
	window time.Duration
}

// NewRetention is the retention of one store over one window.
func NewRetention(s Store, window time.Duration) *Retention {
	return &Retention{store: s, window: window}
}

// Prune runs one transaction over the journal and reports how many rows went.
func (r *Retention) Prune(ctx context.Context, now time.Time) (int, error) {
	before := now.Add(-r.window)
	var pruned int
	err := r.store.Tx(ctx, func(tx Tx) error {
		var err error
		if pruned, err = tx.Journal().Prune(ctx, before); err != nil {
			return fmt.Errorf("pruning the journal: %w", err)
		}
		return nil
	})
	return pruned, err
}
