package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kaenova/http-tunnels/internal/protocol"
)

func TestRunReconnectsOnSameDomain(t *testing.T) {
	backendStarted := make(chan struct{})
	backendStopped := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" {
			close(backendStarted)
			<-r.Context().Done()
			close(backendStopped)
			return
		}
		_, _ = io.WriteString(w, "from backend")
	}))
	defer backend.Close()

	var registrations atomic.Int32
	var attempts atomic.Int32
	connected := make(chan *protocol.Connection, 4)
	t.Setenv("TUNNEL_HOST", "")
	server := newReconnectTestServer(t, &registrations, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 2 {
			// A transient outage on the first reconnect attempt.
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		ws := acceptReconnectTestClient(t, w, r, &protocol.ReconnectConfig{Enabled: true, InitialDelayMs: 10, MaxDelayMs: 20, MaxRetries: 2})
		if ws != nil {
			connected <- ws
		}
	})
	defer server.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := runTestClient(ctx, server.URL, backend.URL)

	first := awaitReconnectTest(t, connected)
	defer first.Close()
	// Reuse this request ID after reconnect to verify that old frames do not
	// carry over and the new connection has independent request state.
	const id = "test-request"
	if err := first.Send(&protocol.Frame{Type: protocol.FrameType_REQUEST_START, RequestId: id, Method: http.MethodGet, Path: "/hold"}); err != nil {
		t.Fatal(err)
	}
	awaitReconnectTest(t, backendStarted)
	_ = first.Close()
	awaitReconnectTest(t, backendStopped)

	second := awaitReconnectTest(t, connected)
	defer second.Close()
	if err := second.Send(&protocol.Frame{Type: protocol.FrameType_REQUEST_START, RequestId: id, Method: http.MethodGet, Path: "/echo"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []protocol.FrameType{protocol.FrameType_RESPONSE_START, protocol.FrameType_RESPONSE_BODY, protocol.FrameType_RESPONSE_END} {
		frame, err := second.ReadFrame()
		if err != nil || frame.GetType() != want || frame.GetRequestId() != id {
			t.Fatalf("got %v, err %v; want %v with request ID %q", frame, err, want, id)
		}
		if want == protocol.FrameType_RESPONSE_BODY && string(frame.GetChunk()) != "from backend" {
			t.Fatalf("unexpected backend response: %q", frame.GetChunk())
		}
	}
	stop()
	if err := awaitReconnectTest(t, done); err != nil {
		t.Fatalf("intentional shutdown: %v", err)
	}
	if got := registrations.Load(); got != 1 {
		t.Fatalf("registered %d times, want 1", got)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("made %d websocket attempts, want 3", got)
	}
}

func TestReconnectStops(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       *protocol.ReconnectConfig
		failure   int
		wantDials int32
		wantErr   string
	}{
		{"disabled", &protocol.ReconnectConfig{}, http.StatusServiceUnavailable, 1, "websocket"},
		{"retry limit", &protocol.ReconnectConfig{Enabled: true, InitialDelayMs: 5, MaxDelayMs: 10, MaxRetries: 2}, http.StatusServiceUnavailable, 3, "reconnect attempts exhausted"},
		{"revoked key", &protocol.ReconnectConfig{Enabled: true, InitialDelayMs: 5}, http.StatusForbidden, 2, "tunnel registration rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var registrations, dials atomic.Int32
			t.Setenv("TUNNEL_HOST", "")
			server := newReconnectTestServer(t, &registrations, func(w http.ResponseWriter, r *http.Request) {
				if dials.Add(1) > 1 {
					http.Error(w, "reconnect unavailable", tc.failure)
					return
				}
				if ws := acceptReconnectTestClient(t, w, r, tc.cfg); ws != nil {
					_ = ws.Close()
				}
			})
			defer server.Close()
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			if err := awaitReconnectTest(t, runTestClient(ctx, server.URL, server.URL)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got err %v, want %q", err, tc.wantErr)
			}
			if got := dials.Load(); got != tc.wantDials {
				t.Fatalf("made %d websocket attempts, want %d", got, tc.wantDials)
			}
		})
	}
}

func TestCancelWhileWaitingForReconnectRegistration(t *testing.T) {
	var registrations, dials atomic.Int32
	waiting := make(chan struct{})
	peerDone := make(chan error, 1)
	t.Setenv("TUNNEL_HOST", "")
	server := newReconnectTestServer(t, &registrations, func(w http.ResponseWriter, r *http.Request) {
		if dials.Add(1) == 1 {
			ws := acceptReconnectTestClient(t, w, r, &protocol.ReconnectConfig{Enabled: true, InitialDelayMs: 5})
			if ws != nil {
				_ = ws.Close()
			}
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		ws := protocol.NewConnection(conn)
		defer ws.Close()
		if _, err := ws.ReadFrame(); err != nil {
			t.Error(err)
			return
		}
		close(waiting)
		_, err = ws.ReadFrame() // Never send REGISTERED; wait for the client to close.
		peerDone <- err
	})
	defer server.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := runTestClient(ctx, server.URL, server.URL)
	awaitReconnectTest(t, waiting)
	stop()
	if err := awaitReconnectTest(t, done); err != nil {
		t.Fatalf("intentional shutdown: %v", err)
	}
	if err := awaitReconnectTest(t, peerDone); err == nil {
		t.Fatal("websocket still open after cancellation")
	}
}

func newReconnectTestServer(t *testing.T, registrations *atomic.Int32, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/new_tunnel", func(w http.ResponseWriter, r *http.Request) {
		registrations.Add(1)
		_, _ = io.WriteString(w, `{"domain":"reconnect.test","domain_key":"test-key"}`)
	})
	mux.HandleFunc("/tunnel", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("domain") != "reconnect.test" || r.URL.Query().Get("domain_key") != "test-key" {
			t.Error("websocket did not reuse the original domain and key")
			http.Error(w, "invalid credentials", http.StatusForbidden)
			return
		}
		handler(w, r)
	})
	return httptest.NewServer(mux)
}

func acceptReconnectTestClient(t *testing.T, w http.ResponseWriter, r *http.Request, cfg *protocol.ReconnectConfig) *protocol.Connection {
	t.Helper()
	upgrader := websocket.Upgrader{}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		t.Error(err)
		return nil
	}
	ws := protocol.NewConnection(conn)
	frame, err := ws.ReadFrame()
	if err != nil || frame.GetType() != protocol.FrameType_REGISTER {
		t.Errorf("got %v and err %v, want REGISTER", frame, err)
		_ = ws.Close()
		return nil
	}
	if err := ws.Send(&protocol.Frame{Type: protocol.FrameType_REGISTERED, Config: &protocol.TunnelConfig{Reconnect: cfg}}); err != nil {
		t.Error(err)
		_ = ws.Close()
		return nil
	}
	return ws
}

func runTestClient(ctx context.Context, server, backend string) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Host: server, BackendURL: backend})
	}()
	return done
}

func awaitReconnectTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %T", ch)
		var zero T
		return zero
	}
}
