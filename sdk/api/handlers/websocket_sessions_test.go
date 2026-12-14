package handlers

import (
	"context"
	"testing"
	"time"
)

// Two drains past their budget both force-close the open socket; when it
// leaves, both return (review r2, A9).
func TestConcurrentDrainsAllReturnWhenTheLastSocketLeaves(t *testing.T) {
	var s WebsocketSessions
	called := make(chan struct{}, 4)
	_, leave := s.Track(func(error) { called <- struct{}{} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{}, 2)
	for range 2 {
		go func() { s.Drain(ctx, time.Now()); done <- struct{}{} }()
	}
	<-called
	<-called
	leave()
	for i := range 2 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("drain %d still waiting after the last socket left", i+1)
		}
	}
}

// A socket that registers once a drain has begun is told at once, and the
// drain waits for it to leave.
func TestASocketTrackedDuringADrainIsDrainedToo(t *testing.T) {
	var s WebsocketSessions
	_, first := s.Track(func(error) {})
	done := make(chan struct{})
	go func() { s.Drain(context.Background(), time.Now().Add(time.Hour)); close(done) }()
	var closing <-chan struct{}
	var second func()
	for closing == nil {
		c, leave := s.Track(func(error) {})
		select {
		case <-c:
			closing, second = c, leave
		default:
			leave()
		}
	}
	first()
	select {
	case <-done:
		t.Fatal("the drain returned while a socket tracked during it was open")
	case <-time.After(50 * time.Millisecond):
	}
	second()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the drain didn't return after the last socket left")
	}
}
