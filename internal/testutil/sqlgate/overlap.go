package sqlgate

import (
	"context"
	"fmt"
)

// Overlap runs ops so that they are all in flight before any of them commits,
// and returns their results in order.
//
// Each op is started only when the one before it is either held at its commit
// point or asking for a named lock while the first op, held at its own commit
// point, has not released anything. No op is released until all have got that
// far, so the overlap depends on no timing. An op that finishes earlier did
// not overlap, which is an error.
func (c *Connector) Overlap(ctx context.Context, ops ...func(context.Context) error) ([]error, error) {
	holds := make([]*Hold, len(ops))
	done := make([]chan error, len(ops))
	defer func() {
		for _, h := range holds {
			if h != nil {
				h.Release()
			}
		}
	}()
	for i, op := range ops {
		label := fmt.Sprintf("overlap-%d", i)
		holds[i] = c.Arm(label)
		asked := c.watchLock(label)
		if i == 0 {
			asked = nil // the first op's own lock is free
		}
		done[i] = make(chan error, 1)
		go func() { done[i] <- op(WithLabel(ctx, label)) }()
		select {
		case <-holds[i].Reached():
		case <-asked:
		case err := <-done[i]:
			return nil, fmt.Errorf("sqlgate: op %d finished before any op was released (its result: %v)", i, err)
		case <-ctx.Done():
			return nil, fmt.Errorf("sqlgate: op %d never reached its commit point: %w", i, ctx.Err())
		}
	}
	for _, h := range holds {
		h.Release()
	}
	errs := make([]error, len(ops))
	for i := range ops {
		select {
		case errs[i] = <-done[i]:
		case <-ctx.Done():
			return nil, fmt.Errorf("sqlgate: op %d did not finish after release: %w", i, ctx.Err())
		}
	}
	return errs, nil
}

// watchLock returns a channel closed when label next asks for a named lock.
func (c *Connector) watchLock(label string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan struct{})
	c.asked[label] = ch
	return ch
}

func (c *Connector) lockAsked(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.asked[labelOf(ctx)]; ok {
		close(ch)
		delete(c.asked, labelOf(ctx))
	}
}
