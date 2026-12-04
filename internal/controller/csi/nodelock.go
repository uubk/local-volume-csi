// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"sync"
)

// nodeLocks is one lock per node. The zero value is ready to use.
type nodeLocks struct {
	mu     sync.Mutex
	byNode map[string]chan struct{}
}

// lock takes a node's lock, or gives up when ctx ends: a caller that waited past its
// deadline must not go on to create a volume nobody is waiting for.
func (l *nodeLocks) lock(ctx context.Context, node string) (unlock func(), err error) {
	l.mu.Lock()
	if l.byNode == nil {
		l.byNode = map[string]chan struct{}{}
	}
	held, ok := l.byNode[node]
	if !ok {
		held = make(chan struct{}, 1)
		l.byNode[node] = held
	}
	l.mu.Unlock()

	select {
	case held <- struct{}{}:
		return func() { <-held }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
