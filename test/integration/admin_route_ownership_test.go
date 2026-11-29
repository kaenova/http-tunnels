package integration

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kaenova/http-tunnels/internal/protocol"
)

// connectTunnelProxy registers a tunnel websocket and serves tunneled HTTP
// requests by proxying them to backendURL (same shape as the real client's
// request loop). Session registration happens server-side before REGISTERED is
// sent, so the session map is already populated when this helper returns.
func connectTunnelProxy(t *testing.T, h *TestHarness, tunnel *TunnelClient, backendURL string) {
	t.Helper()

	wsURL := "ws" + strings.TrimPrefix(h.TunnelAddr, "http") + "/tunnel?domain=" +
		url.QueryEscape(tunnel.Domain) + "&domain_key=" + url.QueryEscape(tunnel.DomainKey)
	conn, _, err := h.WSDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("connect main WS: %v", err)
	}
	ws := protocol.NewConnection(conn)
	if err := ws.Send(&protocol.Frame{
		Type:      protocol.FrameType_REGISTER,
		Domain:    tunnel.Domain,
		DomainKey: tunnel.DomainKey,
	}); err != nil {
		t.Fatalf("send register: %v", err)
	}
	frame, err := ws.ReadFrame()
	if err != nil {
		t.Fatalf("read registered: %v", err)
	}
	if frame.GetType() != protocol.FrameType_REGISTERED {
		t.Fatalf("expected REGISTERED, got %v", frame.GetType())
	}
	t.Cleanup(func() { _ = ws.Close() })

	go func() {
		for {
			in, err := ws.ReadFrame()
			if err != nil {
				return
			}
			if in.GetType() != protocol.FrameType_REQUEST_START {
				continue
			}
			go func(in *protocol.Frame) {
				req, err := http.NewRequest(in.GetMethod(), backendURL+in.GetPath(), nil)
				if err != nil {
					_ = ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_ERROR, RequestId: in.GetRequestId(), Status: 502, Error: err.Error()})
					return
				}
				resp, err := h.HTTPClient.Do(req)
				if err != nil {
					_ = ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_ERROR, RequestId: in.GetRequestId(), Status: 502, Error: err.Error()})
					return
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				headers := make(map[string]*protocol.StringList)
				for k, vals := range resp.Header {
					headers[k] = &protocol.StringList{Values: vals}
				}
				_ = ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_START, RequestId: in.GetRequestId(), Status: int32(resp.StatusCode), ResponseHeaders: headers})
				if len(body) > 0 {
					_ = ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_BODY, RequestId: in.GetRequestId(), Chunk: body})
				}
				_ = ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_END, RequestId: in.GetRequestId()})
			}(in)
		}
	}()
}

// TestAdminPathsAreForwardedToActiveTunnelHosts is the regression guard for the
// bug where a subdomain tunnel hijacked /admin: a request to
// <sub>.<tunnel-domain>/admin used to be answered by the tunnel server's own
// admin SPA (and the bare /admin -> /admin/ redirect fired before the tunnel
// lookup), so backends exposing their own /admin never saw it.
//
// Expectation: on an ACTIVE tunnel host, every admin-owned path (/admin,
// /admin/*, /api/admin/*, /assets/*) is forwarded to the backend.
func TestAdminPathsAreForwardedToActiveTunnelHosts(t *testing.T) {
	paths := []string{"/admin", "/admin/", "/admin/auth/login", "/admin/tunnels", "/api/admin/auth/session", "/assets/", "/favicon.svg"}

	h := NewHarnessWithBackend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "tunnel-backend")
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("BACKEND " + r.URL.Path))
	}))
	tunnel := h.CreateTunnel(t, "demo")
	connectTunnelProxy(t, h, tunnel, h.Backend.URL)

	for _, path := range paths {
		resp, err := h.HTTPGet(t, tunnel.Domain, path)
		if err != nil {
			t.Fatalf("GET %s on tunnel host: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Errorf("tunnel host %s: status=%d, want 200 (admin handler hijacked the path)", path, resp.StatusCode)
			continue
		}
		if got := resp.Header.Get("X-Backend"); got != "tunnel-backend" {
			t.Errorf("tunnel host %s: served by %q, want tunnel backend", path, got)
			continue
		}
		if !strings.Contains(string(body), "BACKEND "+path) {
			t.Errorf("tunnel host %s: body=%q, want backend body", path, string(body))
		}
	}
}

// TestAdminHostKeepsAdminPaths ensures the fix does not swing the other way:
// the admin host itself (cfg.TunnelDomain, no tunnel session) still resolves
// admin-owned paths through the admin handlers. The harness embeds no assets,
// so the expected answer for /admin on an unauthenticated request is the admin
// redirect or the "Admin assets are not available" guard — NOT the tunnel
// "Tunnel not found" fallthrough.
func TestAdminHostKeepsAdminPaths(t *testing.T) {
	h := NewHarness(t)

	resp, err := h.HTTPGet(t, "tunnel.test", "/admin")
	if err != nil {
		t.Fatalf("GET admin host /admin: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if strings.Contains(string(body), "Tunnel not found") {
		t.Fatalf("admin host /admin fell through to tunnel routing: status=%d body=%q", resp.StatusCode, body)
	}
	if resp.StatusCode == http.StatusBadGateway {
		t.Fatalf("admin host /admin was proxied through a tunnel: status=%d body=%q", resp.StatusCode, body)
	}
}

// TestUnknownTunnelHostDoesNotServeAdmin asserts the admin SPA/login is not
// leaked on a tunnel subdomain that has no registered session.
func TestUnknownTunnelHostDoesNotServeAdmin(t *testing.T) {
	h := NewHarness(t)

	resp, err := h.HTTPGet(t, "orphan.tunnel.test", "/admin/auth/login")
	if err != nil {
		t.Fatalf("GET orphan tunnel host: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode == http.StatusOK && strings.Contains(string(body), "HTTP Tunnels Admin") {
		t.Fatalf("admin SPA leaked on unknown tunnel host: status=%d body=%q", resp.StatusCode, body)
	}
}
