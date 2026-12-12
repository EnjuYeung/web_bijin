package main

import (
	"context"
	"sync"

	"golang.org/x/sync/semaphore"
)

// slotLimit is one of a cache's two limits: spooled originals or image
// generation. Both report to a shared slotState, so wallpapers put off by a
// busy pass (wallpaper_later.go) can wait until no photo needs the slots.
type slotLimit struct {
	sem   *semaphore.Weighted
	state *slotState
	spool bool
}

type slotState struct {
	mu      sync.Mutex
	workers int
	passes  int // photo passes holding or waiting for a spool slot
	waiting int // passes waiting for a generation slot
	later   int // put-off wallpapers holding a generation slot
	changed chan struct{}
}

func newSlotLimits(workers int) (spool, generation *slotLimit) {
	state := &slotState{workers: workers, changed: make(chan struct{})}
	return &slotLimit{sem: semaphore.NewWeighted(int64(workers)), state: state, spool: true},
		&slotLimit{sem: semaphore.NewWeighted(int64(workers)), state: state}
}

// update changes the counts and wakes everything waiting for a change.
func (s *slotState) update(change func(*slotState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
	close(s.changed)
	s.changed = make(chan struct{})
}

func (l *slotLimit) Acquire(ctx context.Context, n int64) error {
	l.state.update(func(s *slotState) {
		if l.spool {
			s.passes++
		} else {
			s.waiting++
		}
	})
	err := l.sem.Acquire(ctx, n)
	l.state.update(func(s *slotState) {
		switch {
		case !l.spool:
			s.waiting--
		case err != nil:
			s.passes--
		}
	})
	return err
}

func (l *slotLimit) Release(n int64) {
	l.sem.Release(n)
	l.state.update(func(s *slotState) {
		if l.spool {
			s.passes--
		}
	})
}

// othersBusy tells a pass holding a spool slot whether other photos are
// being read, processed or waiting for a slot.
func (s *slotState) othersBusy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passes > 1
}

// acquireLater takes one generation slot for put-off wallpapers. It waits
// until no photo pass is in progress or waiting, and never takes the last
// slot when there is more than one, so the next photo starts at once.
func (l *slotLimit) acquireLater(ctx context.Context) error {
	s := l.state
	for {
		s.mu.Lock()
		ok := s.passes == 0 && s.waiting == 0 && s.later < max(1, s.workers-1) && l.sem.TryAcquire(1)
		if ok {
			s.later++
		}
		changed := s.changed
		s.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (l *slotLimit) releaseLater() {
	l.sem.Release(1)
	l.state.update(func(s *slotState) { s.later-- })
}
