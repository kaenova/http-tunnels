package integration

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaenova/http-tunnels/internal/protocol"
)

// TestSeekBurstCancellation reproduces the "client response timeout" that
// occurs when a video player (or any range-request client) cancels a burst of
// outstanding requests and immediately issues a new one. Before the scheduler
// Drop() fix, queued response frames for cancelled requests would continue to
// be served round-robin, delaying the new request's RESPONSE_START beyond the
// server-side pending timeout.
func TestSeekBurstCancellation(t *testing.T) {
	const (
		burstSize       = 8
		responseBytes   = 32 * 1024
		requestTimeout  = 3000 // ms, intentionally tight to surface timeout
	)

	var (
		requestsStarted  atomic.Int32
		requestsCanceled atomic.Int32
	)

	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a slow backend read: it takes a little while before it
		// produces each chunk, so a few response frames get enqueued for
		// cancelled requests before the cancel arrives.
		requestsStarted.Add(1)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("backend ResponseWriter does not support flushing")
		}

		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusPartialContent)

		ctx := r.Context()
		chunk := make([]byte, 4096)
		for i := 0; i < responseBytes/len(chunk); i++ {
			select {
			case <-ctx.Done():
				requestsCanceled.Add(1)
				return
			default:
			}
			// Slow enough that a burst creates backlog, fast enough that the
			// final request completes quickly once unblocked.
			time.Sleep(5 * time.Millisecond)
			if _, err := w.Write(chunk); err != nil {
				return
			}
			flusher.Flush()
		}
	})

	h := NewHarnessWithBackendTB(t, backend)
	h.TunnelSrv.SetRequestTimeout(requestTimeout)

	tunnel := h.CreateTunnelTB(t, "seekburst")

	wsURL := "ws" + strings.TrimPrefix(h.TunnelAddr, "http") + "/tunnel?domain=" + url.QueryEscape(tunnel.Domain) + "&domain_key=" + url.QueryEscape(tunnel.DomainKey)
	conn, _, err := h.WSDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("connect main WS: %v", err)
	}
	defer conn.Close()

	ws := protocol.NewConnection(conn)
	if err := ws.Send(&protocol.Frame{Type: protocol.FrameType_REGISTER, Domain: tunnel.Domain, DomainKey: tunnel.DomainKey}); err != nil {
		t.Fatalf("send register: %v", err)
	}
	if frame, err := ws.ReadFrame(); err != nil || frame.GetType() != protocol.FrameType_REGISTERED {
		t.Fatalf("read registered: frame=%v err=%v", frame, err)
	}

	proxy := newSeekBurstProxy(ws, h.Backend.URL, burstSize)
	go proxy.loop()
	defer proxy.close()

	// Give the client proxy time to start.
	time.Sleep(100 * time.Millisecond)

	// Issue a burst of Range requests and immediately cancel all but the last.
	// This mimics a user seeking rapidly across a video timeline.
	var wg sync.WaitGroup
	cancelFuncs := make([]func(), 0, burstSize)
	for i := 0; i < burstSize-1; i++ {
		i := i
		wg.Add(1)
		ctx, cancel := context.WithCancel(context.Background())
		cancelFuncs = append(cancelFuncs, cancel)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, "GET", h.TunnelAddr+"/video", nil)
			req.Host = tunnel.Domain
			req.Header.Set("Range", "bytes="+string('0'+byte(i))+"0000-"+string('0'+byte(i)+1)+"0000")
			resp, err := h.HTTPClient.Do(req)
			if err != nil {
				return
			}
			// Drain a bit so the request actually enters the tunnel.
			io.CopyN(io.Discard, resp.Body, 1024)
			resp.Body.Close()
		}()
	}

	// Allow requests to enter the tunnel and backend before cancelling.
	time.Sleep(100 * time.Millisecond)
	for _, cancel := range cancelFuncs {
		cancel()
	}

	// Immediately issue the urgent "final" request that must succeed.
	finalReq, _ := http.NewRequest("GET", h.TunnelAddr+"/video", nil)
	finalReq.Host = tunnel.Domain
	finalReq.Header.Set("Range", "bytes=900000-910000")

	finalResp, err := h.HTTPClient.Do(finalReq)
	if err != nil {
		t.Fatalf("final request failed: %v", err)
	}
	defer finalResp.Body.Close()

	if finalResp.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(finalResp.Body)
		t.Fatalf("final request got status=%d body=%q; want 206 Partial Content", finalResp.StatusCode, string(body))
	}

	body, _ := io.ReadAll(finalResp.Body)
	if len(body) < responseBytes/2 {
		t.Fatalf("final response too short: got %d bytes, want at least %d", len(body), responseBytes/2)
	}

	wg.Wait()

	t.Logf("started=%d canceled=%d", requestsStarted.Load(), requestsCanceled.Load())
	if requestsStarted.Load() == 0 {
		t.Fatal("no backend requests were started")
	}
	if requestsCanceled.Load() == 0 {
		t.Log("warning: no backend requests were canceled; test may not be exercising cancellation path")
	}
}

type seekBurstProxy struct {
	ws         *protocol.Connection
	backendURL string
	mu         sync.Mutex
	requests   map[string]*seekBurstRequest
	closed     chan struct{}
}

type seekBurstRequest struct {
	id      string
	cancel  context.CancelFunc
	bodyCh  chan []byte
	bodyW   *io.PipeWriter
	httpReq *http.Request
}

func newSeekBurstProxy(ws *protocol.Connection, backendURL string, burst int) *seekBurstProxy {
	return &seekBurstProxy{
		ws:         ws,
		backendURL: backendURL,
		requests:   make(map[string]*seekBurstRequest),
		closed:     make(chan struct{}),
	}
}

func (p *seekBurstProxy) close() {
	select {
	case <-p.closed:
		return
	default:
		close(p.closed)
	}
}

func (p *seekBurstProxy) loop() {
	for {
		frame, err := p.ws.ReadFrame()
		if err != nil {
			p.close()
			return
		}
		switch frame.GetType() {
		case protocol.FrameType_REQUEST_START:
			req := &seekBurstRequest{
				id:     frame.GetRequestId(),
				bodyCh: make(chan []byte, protocol.DefaultPerRequestFrameQueue),
			}
			p.mu.Lock()
			p.requests[req.id] = req
			p.mu.Unlock()
			go p.handleRequest(frame, req)
		case protocol.FrameType_REQUEST_BODY:
			p.mu.Lock()
			req := p.requests[frame.GetRequestId()]
			p.mu.Unlock()
			if req != nil {
				select {
				case req.bodyCh <- frame.GetChunk():
				case <-p.closed:
				}
			}
		case protocol.FrameType_REQUEST_END:
			p.mu.Lock()
			req := p.requests[frame.GetRequestId()]
			p.mu.Unlock()
			if req != nil {
				close(req.bodyCh)
			}
		case protocol.FrameType_REQUEST_CANCEL:
			p.mu.Lock()
			req := p.requests[frame.GetRequestId()]
			if req != nil {
				req.cancel()
			}
			p.mu.Unlock()
		default:
			if frame.GetRequestId() == "" {
				continue
			}
			p.mu.Lock()
			req := p.requests[frame.GetRequestId()]
			p.mu.Unlock()
			if req != nil && req.bodyW != nil {
				// ignored for video range requests
			}
		}
	}
}

func (p *seekBurstProxy) handleRequest(start *protocol.Frame, req *seekBurstRequest) {
	defer func() {
		p.mu.Lock()
		delete(p.requests, req.id)
		p.mu.Unlock()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	req.cancel = cancel
	bodyR, bodyW := io.Pipe()
	req.bodyW = bodyW

	go func() {
		defer bodyW.Close()
		for chunk := range req.bodyCh {
			if len(chunk) == 0 {
				continue
			}
			if _, err := bodyW.Write(chunk); err != nil {
				return
			}
		}
	}()

	backendReq, err := http.NewRequestWithContext(ctx, start.GetMethod(), p.backendURL+start.GetPath(), bodyR)
	if err != nil {
		p.sendError(req.id, err)
		return
	}
	for k, vals := range start.GetHeaders() {
		for _, v := range vals.GetValues() {
			backendReq.Header.Add(k, v)
		}
	}

	resp, err := http.DefaultClient.Do(backendReq)
	if err != nil {
		p.sendError(req.id, err)
		return
	}
	defer resp.Body.Close()

	respHeaders := make(map[string]*protocol.StringList)
	for k, vals := range resp.Header {
		respHeaders[k] = &protocol.StringList{Values: vals}
	}
	if err := p.ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_START, RequestId: req.id, Status: int32(resp.StatusCode), ResponseHeaders: respHeaders}); err != nil {
		return
	}

	buf := make([]byte, protocol.DefaultChunkSize)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if err := p.ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_BODY, RequestId: req.id, Chunk: buf[:n]}); err != nil {
				return
			}
		}
		if readErr == io.EOF {
			_ = p.ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_END, RequestId: req.id})
			return
		}
		if readErr != nil {
			p.sendError(req.id, readErr)
			return
		}
	}
}

func (p *seekBurstProxy) sendError(requestID string, err error) {
	_ = p.ws.Send(&protocol.Frame{Type: protocol.FrameType_RESPONSE_ERROR, RequestId: requestID, Status: 502, Error: err.Error()})
}
