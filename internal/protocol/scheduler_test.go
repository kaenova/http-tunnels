package protocol

import (
	"context"
	"testing"
	"time"
)

func TestFrameSchedulerRoundRobin(t *testing.T) {
	s := NewFrameScheduler(8)
	defer s.Close()

	must := func(err error) {
		if err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "a", Chunk: []byte("a1")}))
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "a", Chunk: []byte("a2")}))
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "b", Chunk: []byte("b1")}))
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "b", Chunk: []byte("b2")}))

	got := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		frame, err := s.Next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		got = append(got, frame.GetRequestId()+string(frame.GetChunk()))
	}

	want := []string{"aa1", "bb1", "aa2", "bb2"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order mismatch at %d: got %v want %v", i, got, want)
		}
	}
}

func TestFrameSchedulerPrioritizesControlFrames(t *testing.T) {
	s := NewFrameScheduler(8)
	defer s.Close()

	if err := s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "req-1", Chunk: []byte("body")}); err != nil {
		t.Fatalf("enqueue request: %v", err)
	}
	if err := s.EnqueueControl(&Frame{Type: FrameType_PONG}); err != nil {
		t.Fatalf("enqueue control: %v", err)
	}

	frame, err := s.Next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if frame.GetType() != FrameType_PONG {
		t.Fatalf("expected control frame first, got %v", frame.GetType())
	}
}

func TestFrameSchedulerDropsCancelledRequestFrames(t *testing.T) {
	s := NewFrameScheduler(8)
	defer s.Close()

	must := func(err error) {
		if err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	// Fill queue for a request that will be cancelled.
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "cancelled", Chunk: []byte("c1")}))
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "cancelled", Chunk: []byte("c2")}))

	// Active request interleaved.
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "active", Chunk: []byte("a1")}))

	// Drop the cancelled request before anything is read.
	s.Drop("cancelled")

	// The active request should be served immediately; cancelled frames must
	// not appear in the output.
	frame, err := s.Next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if frame == nil {
		t.Fatal("expected active frame, got nil")
	}
	got := frame.GetRequestId() + string(frame.GetChunk())
	want := "activea1"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	// Future frames for the dropped request must be silently discarded.
	must(s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "cancelled", Chunk: []byte("c3")}))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	var late *Frame
	go func() {
		late, _ = s.Next()
		close(done)
	}()

	select {
	case <-done:
		t.Fatalf("scheduler returned unexpectedly: %v", late)
	case <-ctx.Done():
		// Expected: no frame available because the only frame was dropped.
	}
}

func TestFrameSchedulerDropUnblocksBlockedEnqueuers(t *testing.T) {
	s := NewFrameScheduler(1)
	defer s.Close()

	// Fill the single-slot queue for "a".
	if err := s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "a", Chunk: []byte("a1")}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	enqueued := make(chan error, 1)
	go func() {
		enqueued <- s.Enqueue(&Frame{Type: FrameType_RESPONSE_BODY, RequestId: "a", Chunk: []byte("a2")})
	}()

	// Give the goroutine time to block on the full queue.
	time.Sleep(20 * time.Millisecond)

	// Dropping "a" should unblock the blocked Enqueue and make it return nil.
	s.Drop("a")

	select {
	case err := <-enqueued:
		if err != nil {
			t.Fatalf("expected nil after drop, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Enqueue did not unblock after Drop")
	}
}
