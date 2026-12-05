package integration

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kaenova/http-tunnels/internal/protocol"
	"github.com/kaenova/http-tunnels/internal/server"
)

func TestSameDomainRoundRobin(t *testing.T) {
	h := NewHarness(t)
	first := h.CreateTunnel(t, "balanced")
	second := h.CreateTunnel(t, "balanced")
	if first.ID != second.ID || first.DomainKey == second.DomainKey {
		t.Fatal("expected one domain record and separate keys for its registrations")
	}
	// Connect in registration order after both keys have been issued.
	a := connectPoolPeer(t, h, first, "first")
	connectPoolPeer(t, h, second, "second")
	for i, want := range []string{"first", "second", "first", "second"} {
		resp, err := h.HTTPGet(t, first.Domain, "/echo")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || string(body) != want {
			t.Fatalf("request %d: got status %d, body %q, err %v; want 200 and %q", i, resp.StatusCode, body, err, want)
		}
	}

	a.ws.Close()
	waitForPoolSize(t, h, 1)
	resp, err := h.HTTPGet(t, first.Domain, "/echo")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "second" {
		t.Fatalf("remaining connection: got status %d, body %q, err %v", resp.StatusCode, body, err)
	}
	connectPoolPeer(t, h, first, "first reconnected")
	waitForPoolSize(t, h, 2)
}

func TestSameDomainDisconnectAndDelete(t *testing.T) {
	h := NewHarness(t)
	first := h.CreateTunnel(t, "balanced")
	a := connectPoolPeer(t, h, first, "first")
	loginReq, err := http.NewRequest(http.MethodPost, h.TunnelAddr+"/api/admin/auth/login", strings.NewReader(`{"password":"test-password"}`))
	if err != nil {
		t.Fatal(err)
	}
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Host = "tunnel.test"
	login, err := h.HTTPClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	if login.StatusCode != http.StatusOK {
		t.Fatalf("admin login: got %d, want 200", login.StatusCode)
	}
	admin := func(method string) (int, server.TunnelDetailResponse) {
		t.Helper()
		req, err := http.NewRequest(method, h.TunnelAddr+"/api/admin/tunnels/"+first.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "tunnel.test"
		for _, cookie := range login.Cookies() {
			req.AddCookie(cookie)
		}
		resp, err := h.HTTPClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var detail server.TunnelDetailResponse
		if method == http.MethodGet && resp.StatusCode == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
				t.Fatal(err)
			}
		}
		return resp.StatusCode, detail
	}
	assertState := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, detail := admin(http.MethodGet)
			if status == http.StatusOK && detail.Tunnel.State == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("tunnel detail: got status %d and state %q, want 200 and %q", status, detail.Tunnel.State, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	second := h.CreateTunnel(t, "balanced")
	assertState("active") // A registration without a socket must not hide the live connection.
	b := connectPoolPeer(t, h, second, "second")
	aResult := beginPoolRequest(h, first.Domain, "/hold/a")
	awaitPoolValue(t, a.held)
	bResult := beginPoolRequest(h, first.Domain, "/hold/b")
	bRequest := awaitPoolValue(t, b.held)

	a.ws.Close()
	if got := awaitPoolValue(t, aResult); got.err != nil || got.status != http.StatusBadGateway {
		t.Fatalf("first request: got %+v, want 502", got)
	}
	waitForPoolSize(t, h, 1)
	assertState("active")
	if err := b.respond(bRequest); err != nil {
		t.Fatal(err)
	}
	if got := awaitPoolValue(t, bResult); got.err != nil || got.status != http.StatusOK || got.body != "second" {
		t.Fatalf("healthy peer's in-flight request failed: %+v", got)
	}
	b.ws.Close()
	assertState("disconnected")

	a = connectPoolPeer(t, h, first, "first")
	b = connectPoolPeer(t, h, second, "second")
	if status, _ := admin(http.MethodDelete); status != http.StatusOK {
		t.Fatalf("delete tunnel: got %d, want 200", status)
	}
	awaitPoolValue(t, a.done)
	awaitPoolValue(t, b.done)
	waitForPoolSize(t, h, 0)
	if got := awaitPoolValue(t, beginPoolRequest(h, first.Domain, "/echo")); got.err != nil || got.status != http.StatusNotFound {
		t.Fatalf("deleted domain still serves traffic: %+v", got)
	}
}

func TestSameDomainWebSocketAffinity(t *testing.T) {
	h := NewHarness(t)
	first := h.CreateTunnel(t, "balanced")
	second := h.CreateTunnel(t, "balanced")
	a := connectPoolPeer(t, h, first, "first")
	connectPoolPeer(t, h, second, "second")

	open := func(want string) *websocket.Conn {
		t.Helper()
		publicURL := "ws" + strings.TrimPrefix(h.TunnelAddr, "http") + "/ws"
		conn, resp, err := h.WSDialer.Dial(publicURL, http.Header{"Host": {first.Domain}})
		if err != nil {
			if resp != nil {
				resp.Body.Close()
			}
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, msg, err := conn.ReadMessage(); err != nil || string(msg) != want {
			t.Fatalf("initial WebSocket message = %q, err %v; want %q", msg, err, want)
		}
		return conn
	}
	one, two := open("first"), open("second")
	verifyEcho := func(conn *websocket.Conn, want string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
			t.Fatal(err)
		}
		if _, msg, err := conn.ReadMessage(); err != nil || string(msg) != want {
			t.Fatalf("WebSocket echo = %q, err %v; want %q", msg, err, want)
		}
	}
	verifyEcho(one, "first:ping")
	verifyEcho(two, "second:ping")
	a.ws.Close()
	if _, _, err := one.ReadMessage(); err == nil {
		t.Fatal("the disconnected tunnel's WebSocket is still open")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("the disconnected tunnel's WebSocket did not close: %v", err)
	}
	verifyEcho(two, "second:ping")
}

type poolPeer struct {
	ws   *protocol.Connection
	name string
	held chan *protocol.Frame
	done chan struct{}
}

func connectPoolPeer(t *testing.T, h *TestHarness, registration *TunnelClient, name string) *poolPeer {
	t.Helper()
	query := url.Values{"domain": {registration.Domain}, "domain_key": {registration.DomainKey}}
	conn, resp, err := h.WSDialer.Dial("ws"+strings.TrimPrefix(h.TunnelAddr, "http")+"/tunnel?"+query.Encode(), nil)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatalf("connect %s: %v", name, err)
	}
	p := &poolPeer{ws: protocol.NewConnection(conn), name: name, held: make(chan *protocol.Frame, 2), done: make(chan struct{})}
	t.Cleanup(func() { _ = p.ws.Close() })
	if err := p.ws.Send(&protocol.Frame{Type: protocol.FrameType_REGISTER}); err != nil {
		t.Fatal(err)
	}
	frame, err := p.ws.ReadFrame()
	if err != nil || frame.GetType() != protocol.FrameType_REGISTERED || frame.GetTunnelId() != registration.ID {
		t.Fatalf("register %s: got %v, err %v", name, frame, err)
	}
	go func() {
		defer close(p.done)
		for {
			frame, err := p.ws.ReadFrame()
			if err != nil {
				return
			}
			switch frame.GetType() {
			case protocol.FrameType_REQUEST_START:
				switch {
				case strings.HasPrefix(frame.GetPath(), "/hold/"):
					p.held <- frame
				case frame.GetPath() == "/ws":
					id := frame.GetRequestId()
					if err := p.ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_START, RequestId: id, Status: http.StatusSwitchingProtocols}); err != nil {
						return
					}
					if err := p.ws.Send(&protocol.Frame{Type: protocol.FrameType_WEBSOCKET_TEXT, RequestId: id, Chunk: []byte(p.name)}); err != nil {
						return
					}
				default:
					if err := p.respond(frame); err != nil {
						return
					}
				}
			case protocol.FrameType_WEBSOCKET_TEXT:
				if err := p.ws.Send(&protocol.Frame{Type: frame.GetType(), RequestId: frame.GetRequestId(), Chunk: []byte(p.name + ":" + string(frame.GetChunk()))}); err != nil {
					return
				}
			case protocol.FrameType_PING:
				_ = p.ws.Send(&protocol.Frame{Type: protocol.FrameType_PONG})
			}
		}
	}()
	return p
}

func (p *poolPeer) respond(request *protocol.Frame) error {
	id := request.GetRequestId()
	for _, frame := range []*protocol.Frame{
		{Type: protocol.FrameType_RESPONSE_START, RequestId: id, Status: http.StatusOK},
		{Type: protocol.FrameType_RESPONSE_BODY, RequestId: id, Chunk: []byte(p.name)},
		{Type: protocol.FrameType_RESPONSE_END, RequestId: id},
	} {
		if err := p.ws.Send(frame); err != nil {
			return err
		}
	}
	return nil
}

type poolResult struct {
	status int
	body   string
	err    error
}

func beginPoolRequest(h *TestHarness, domain, path string) <-chan poolResult {
	result := make(chan poolResult, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, h.TunnelAddr+path, nil)
		if err != nil {
			result <- poolResult{err: err}
			return
		}
		req.Host = domain
		resp, err := h.HTTPClient.Do(req)
		if err != nil {
			result <- poolResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		result <- poolResult{status: resp.StatusCode, body: string(body), err: err}
	}()
	return result
}

func awaitPoolValue[T any](t *testing.T, results <-chan T) T {
	t.Helper()
	select {
	case v := <-results:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tunnel traffic")
		var zero T
		return zero
	}
}

func waitForPoolSize(t *testing.T, h *TestHarness, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := h.HTTPClient.Get(h.TunnelAddr + "/ping")
		if err != nil {
			t.Fatal(err)
		}
		var ping struct {
			ActiveTunnels int `json:"active_tunnels"`
		}
		err = json.NewDecoder(resp.Body).Decode(&ping)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if ping.ActiveTunnels == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d active connections, want %d", ping.ActiveTunnels, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
