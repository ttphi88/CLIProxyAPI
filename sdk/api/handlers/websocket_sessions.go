package handlers

// Phi's fork: a graceful stop ends the client WebSockets before the spend
// meter's final save, so a turn in flight is charged and saved
// (internal/keypolicy/README.md, "Weekly spend limit"). The HTTP server
// doesn't track hijacked connections, so the Responses WebSocket handler
// registers its sockets here.

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrServerStopping is the cause a socket still open at a drain's deadline is
// force-closed with.
var ErrServerStopping = errors.New("the server is stopping")

// WebsocketSessions is the set of open client sockets and the server's stop
// state for them: accepting until a drain begins, then draining (each socket
// takes no new turn and closes after the one in flight), then drained, once
// the last socket has left. Its zero value is ready.
type WebsocketSessions struct {
	mu       sync.Mutex
	next     uint64
	force    map[uint64]context.CancelCauseFunc
	draining chan struct{} // closed when a drain begins
	drained  chan struct{} // closed when draining and no socket is left
}

func (s *WebsocketSessions) initLocked() {
	if s.force == nil {
		s.force = map[uint64]context.CancelCauseFunc{}
		s.draining = make(chan struct{})
		s.drained = make(chan struct{})
	}
}

func (s *WebsocketSessions) drainingLocked() bool {
	select {
	case <-s.draining:
		return true
	default:
		return false
	}
}

// closeDrainedLocked closes drained once draining has begun and every socket left.
func (s *WebsocketSessions) closeDrainedLocked() {
	if len(s.force) > 0 || !s.drainingLocked() {
		return
	}
	select {
	case <-s.drained:
	default:
		close(s.drained)
	}
}

// Track registers a socket with forceClose, which a drain calls at its
// deadline to end the socket's context and close its connection. The socket
// starts no new turn once closing is closed (a socket that registers during a
// drain gets it closed already) and closes itself after its turn in flight;
// leave must run when its handler returns.
func (s *WebsocketSessions) Track(forceClose context.CancelCauseFunc) (closing <-chan struct{}, leave func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	s.next++
	id := s.next
	s.force[id] = forceClose
	var once sync.Once
	return s.draining, func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.force, id)
			s.closeDrainedLocked()
		})
	}
}

// Drain begins draining and waits until every socket has left. At until, or
// when ctx ends, it force-closes the sockets still open and waits for them to
// leave while ctx lasts. Concurrent drains all return once the last socket
// leaves.
func (s *WebsocketSessions) Drain(ctx context.Context, until time.Time) {
	s.mu.Lock()
	s.initLocked()
	if !s.drainingLocked() {
		close(s.draining)
	}
	s.closeDrainedLocked()
	drained := s.drained
	s.mu.Unlock()
	budget := time.NewTimer(time.Until(until))
	defer budget.Stop()
	select {
	case <-drained:
		return
	case <-budget.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	open := make([]context.CancelCauseFunc, 0, len(s.force))
	for _, forceClose := range s.force {
		open = append(open, forceClose)
	}
	s.mu.Unlock()
	for _, forceClose := range open { // outside the lock, so a socket leaving meanwhile isn't held up
		forceClose(ErrServerStopping)
	}
	select {
	case <-drained:
	case <-ctx.Done():
	}
}
