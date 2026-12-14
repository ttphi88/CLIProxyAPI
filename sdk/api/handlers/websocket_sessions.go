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

// ErrServerStopping cancels a socket still open when a drain's budget ends.
var ErrServerStopping = errors.New("the server is stopping")

// WebsocketSessions is the set of open client sockets. Its zero value is ready.
type WebsocketSessions struct {
	mu      sync.Mutex
	next    uint64
	cancels map[uint64]context.CancelCauseFunc
	closing chan struct{} // closed when a drain begins
	left    chan struct{} // signalled when a socket leaves
}

func (s *WebsocketSessions) initLocked() {
	if s.cancels == nil {
		s.cancels = map[uint64]context.CancelCauseFunc{}
		s.closing = make(chan struct{})
		s.left = make(chan struct{}, 1)
	}
}

// Track registers a socket with the function that ends it. The socket closes
// itself between turns once closing is closed; leave must run when its
// handler returns.
func (s *WebsocketSessions) Track(cancel context.CancelCauseFunc) (closing <-chan struct{}, leave func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	s.next++
	id := s.next
	s.cancels[id] = cancel
	var once sync.Once
	return s.closing, func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.cancels, id)
			s.mu.Unlock()
			select {
			case s.left <- struct{}{}:
			default:
			}
		})
	}
}

// Drain asks every socket to close between turns and waits until they have
// left. At until, or when ctx ends, it ends the sockets still open and waits
// for their handlers to return, while ctx lasts.
func (s *WebsocketSessions) Drain(ctx context.Context, until time.Time) {
	s.mu.Lock()
	s.initLocked()
	select {
	case <-s.closing:
	default:
		close(s.closing)
	}
	s.mu.Unlock()
	budget := time.NewTimer(time.Until(until))
	defer budget.Stop()
	cut := false
	for {
		s.mu.Lock()
		open := len(s.cancels)
		if open > 0 && cut {
			for _, cancel := range s.cancels {
				cancel(ErrServerStopping)
			}
		}
		s.mu.Unlock()
		if open == 0 {
			return
		}
		select {
		case <-s.left:
		case <-budget.C:
			cut = true
		case <-ctx.Done():
			if cut {
				return
			}
			cut = true
		}
	}
}
