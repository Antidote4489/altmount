package validation

import (
	"context"
	"fmt"
	"time"

	"github.com/kipsilabs/altmount/internal/holes"
	"github.com/kipsilabs/altmount/internal/pool"
)

// MissingArticles checks every given article and returns the missing ones. Unlike
// the fast-fail sweep it does not give up on a release that is mostly gone. An
// article that no provider answers for makes the check inconclusive.
func MissingArticles(ctx context.Context, poolManager pool.Manager, ids []string, concurrency int, timeout time.Duration, patchIdx PatchIndex, articleDate time.Time) (map[string]struct{}, error) {
	client, err := poolManager.GetPool()
	if err != nil {
		return nil, fmt.Errorf("cannot check articles: %w", err)
	}
	missing := make(map[string]struct{})
	open := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		switch {
		case patched(patchIdx, id):
		case holes.IsPlaceholderID(id):
			missing[id] = struct{}{}
		default:
			open[id] = struct{}{}
		}
	}
	var lastErr error
	for attempt := 0; attempt < fastFailStatMaxAttempts && len(open) > 0; attempt++ {
		batch := make([]string, 0, len(open))
		for id := range open {
			batch = append(batch, id)
		}
		statCtx, cancel := context.WithTimeout(ctx, pool.StatManyTimeout(len(batch), concurrency, timeout))
		for res := range hedgedStatMany(statCtx, client, batch, max(concurrency, 1), articleDate) {
			switch {
			case res.Err == nil:
				delete(open, res.MessageID)
			case isDefinitiveFastFailMiss(res.Err):
				missing[res.MessageID] = struct{}{}
				delete(open, res.MessageID)
			default:
				lastErr = res.Err
			}
		}
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(open) > 0 {
		return nil, fmt.Errorf("%w: %d article(s) could not be checked: %v", ErrFastFailInconclusive, len(open), lastErr)
	}
	return missing, nil
}
