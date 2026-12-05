package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kaenova/http-tunnels/internal/protocol"
)

var errTunnelConnectionClosed = errors.New("tunnel connection closed")

var tunnelUpgrader = websocket.Upgrader{
	EnableCompression: true,
	CheckOrigin:       func(r *http.Request) bool { return true },
}

func (a *App) handlePing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ping":"pong","active_tunnels":` + itoa(a.sessions.Count()) + `}`))
}

func (a *App) handleNewTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	requestedSubdomain := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("subdomain")))
	domainKey := protocol.GenerateID(16)

	domain := requestedSubdomain
	if domain == "" {
		domain = "tunnel-" + protocol.GenerateID(8)
	}
	domain = domain + "." + a.config.TunnelDomain

	record, err := a.store.CreateTunnel(r.Context(), requestedSubdomain, domain, hashValue(domainKey), r.RemoteAddr, r.UserAgent())
	if err != nil {
		log.Printf("create tunnel error: %v", err)
		_ = a.store.LogTunnelCreation(r.Context(), "", domain, requestedSubdomain, r.RemoteAddr, r.UserAgent(), false, err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	_ = a.store.LogTunnelCreation(r.Context(), record.ID, record.Domain, requestedSubdomain, r.RemoteAddr, r.UserAgent(), true, "")

	resp := map[string]interface{}{
		"id":         record.ID,
		"domain":     record.Domain,
		"domain_key": domainKey,
	}
	if a.config.ServerMessage != "" {
		resp["server_message"] = a.config.ServerMessage
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (a *App) handleTunnelWS(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	domainKey := strings.TrimSpace(r.URL.Query().Get("domain_key"))

	if domain == "" || domainKey == "" {
		http.Error(w, "domain and domain_key required", http.StatusBadRequest)
		return
	}

	keyHash := hashValue(domainKey)
	if _, err := a.store.FindTunnelForConnection(r.Context(), domain, keyHash); err != nil {
		http.Error(w, "invalid domain key", http.StatusForbidden)
		return
	}

	log.Printf("Tunnel websocket upgrade requested: domain=%s remote=%s", domain, r.RemoteAddr)
	conn, err := tunnelUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("Tunnel websocket upgrade failed: domain=%s remote=%s err=%v", domain, r.RemoteAddr, err)
		return
	}

	ws := protocol.NewConnection(conn)

	frame, err := ws.ReadFrame()
	if err != nil {
		log.Printf("Tunnel websocket register read failed: domain=%s remote=%s err=%v", domain, r.RemoteAddr, err)
		_ = ws.Close()
		return
	}
	if frame.GetType() != protocol.FrameType_REGISTER {
		log.Printf("Tunnel websocket register frame invalid: domain=%s remote=%s type=%v", domain, r.RemoteAddr, frame.GetType())
		_ = ws.Close()
		return
	}

	session, err := a.activateTunnelSession(r, domain, keyHash, frame.GetClientVersion(), ws)
	if err != nil {
		log.Printf("Tunnel websocket activation failed: domain=%s remote=%s err=%v", domain, r.RemoteAddr, err)
		_ = ws.Close()
		return
	}
	defer a.disconnectTunnelSession(session)

	if err := ws.Send(&protocol.Frame{
		Type:     protocol.FrameType_REGISTERED,
		TunnelId: session.TunnelID,
		Domain:   session.Domain,
		Config: &protocol.TunnelConfig{
			MaxConcurrent:    int32(a.config.MaxConcurrentRequests),
			RequestTimeoutMs: int32(a.config.DefaultRequestTimeout),
			BackendTimeoutMs: int32(a.config.DefaultBackendTimeout),
			Reconnect: &protocol.ReconnectConfig{
				Enabled:        a.config.DefaultReconnectEnabled,
				InitialDelayMs: int32(a.config.DefaultReconnectInitialDelay),
				MaxDelayMs:     int32(a.config.DefaultReconnectMaxDelay),
				Multiplier:     a.config.DefaultReconnectMultiplier,
				MaxRetries:     int32(a.config.DefaultReconnectMaxRetries),
				Jitter:         true,
			},
		},
	}); err != nil {
		return
	}
	log.Printf("Tunnel websocket connected: domain=%s tunnel_id=%s remote=%s", domain, session.TunnelID, r.RemoteAddr)
	session.MarkActivity()
	session.Start()

	for {
		frame, err := ws.ReadFrame()
		if err != nil {
			log.Printf("Tunnel websocket disconnected: domain=%s tunnel_id=%s remote=%s err=%v", domain, session.TunnelID, r.RemoteAddr, err)
			return
		}
		session.MarkActivity()
		switch frame.GetType() {
		case protocol.FrameType_PING:
			_ = session.Enqueue(&protocol.Frame{Type: protocol.FrameType_PONG})
			continue
		case protocol.FrameType_PONG:
			session.AckPong()
			continue
		}

		req, ok := a.pending.Get(frame.GetRequestId())
		if !ok || req.Session != session {
			continue
		}
		switch frame.GetType() {
		case protocol.FrameType_RESPONSE_START:
			req.MarkResponseStarted()
			select {
			case req.ResponseCh <- &PendingResponse{Status: int(frame.GetStatus()), Headers: convertHeaders(frame.GetResponseHeaders())}:
			default:
			}
		case protocol.FrameType_RESPONSE_BODY:
			if chunk := frame.GetChunk(); len(chunk) > 0 {
				select {
				case req.bodyCh <- chunk:
				case <-req.done:
				case <-session.Done():
				}
			}
		case protocol.FrameType_RESPONSE_END:
			req.CloseBody()
			a.pending.Remove(req.ID)
		case protocol.FrameType_RESPONSE_ERROR:
			req.Fail(&requestError{status: int(frame.GetStatus()), msg: frame.GetError()})
			a.pending.Remove(req.ID)
		case protocol.FrameType_WEBSOCKET_TEXT,
			protocol.FrameType_WEBSOCKET_BINARY,
			protocol.FrameType_WEBSOCKET_CLOSE,
			protocol.FrameType_WEBSOCKET_PING,
			protocol.FrameType_WEBSOCKET_PONG:
			if req.wsCh != nil {
				select {
				case req.wsCh <- frame:
				case <-req.done:
				case <-session.Done():
				}
			}
		}
	}
}

func (a *App) activateTunnelSession(r *http.Request, domain, keyHash, clientVersion string, ws *protocol.Connection) (*TunnelSession, error) {
	a.tunnelStateMu.Lock()
	defer a.tunnelStateMu.Unlock()
	// Authorization may have been revoked while waiting for the REGISTER frame.
	record, err := a.store.FindTunnelForConnection(r.Context(), domain, keyHash)
	if err != nil {
		return nil, err
	}
	session := NewTunnelSession(record.ID, protocol.NormalizeHost(record.Domain), ws, a.config.MaxConcurrentRequests)
	if err := a.store.MarkTunnelActive(r.Context(), session.TunnelID, r.RemoteAddr, r.UserAgent(), clientVersion); err != nil {
		return nil, err
	}
	a.sessions.Add(session)
	return session, nil
}

func (a *App) disconnectTunnelSession(session *TunnelSession) {
	_ = session.Close()
	a.pending.FailBySession(session, errTunnelConnectionClosed)
	a.tunnelStateMu.Lock()
	defer a.tunnelStateMu.Unlock()
	a.sessions.Remove(session)
	if !a.sessions.HasLiveSession(session.Domain) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a.logError("marking tunnel disconnected", a.store.MarkTunnelDisconnected(ctx, session.TunnelID))
	}
}

func (a *App) handleTunnelHTTP(w http.ResponseWriter, r *http.Request) {
	host := normalizeRequestHost(r.Host)
	// Strip port if present for tunnel lookup
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	session, found := a.sessions.Reserve(host)
	if !found {
		http.Error(w, "Tunnel not found", http.StatusNotFound)
		return
	}
	if session == nil {
		http.Error(w, "Too many concurrent requests", http.StatusServiceUnavailable)
		return
	}
	defer session.Release()

	startedAt := time.Now().UTC()
	requestID := protocol.GenerateID(16)
	requestPath := buildRequestPath(r)
	requestHeaders := cloneHeaders(r.Header)
	forwardHeaders := protocol.MergeForwardedHeaders(nil, r)
	requestCapture := NewBodyCapture(contentTypeFromHeaders(requestHeaders))

	logEntry := &RequestResponseLog{
		ID:                 requestID,
		TunnelID:           session.TunnelID,
		Domain:             session.Domain,
		Method:             r.Method,
		Path:               requestPath,
		RequestHeaders:     requestHeaders,
		RequestContentType: contentTypeFromHeaders(requestHeaders),
		StartedAt:          startedAt,
	}

	var (
		responseHeaders map[string][]string
		responseCapture *BodyCapture
		statusCode      int
		responseErr     error
	)

	defer func() {
		completedAt := time.Now().UTC()
		logEntry.CompletedAt = &completedAt
		logEntry.DurationMs = completedAt.Sub(startedAt).Milliseconds()
		logEntry.StatusCode = statusCode
		logEntry.RequestPreview, logEntry.RequestBytes = requestCapture.snapshot()
		logEntry.ResponseHeaders = responseHeaders
		if responseCapture != nil {
			logEntry.ResponsePreview, logEntry.ResponseBytes = responseCapture.snapshot()
			logEntry.ResponseContentType = contentTypeFromHeaders(responseHeaders)
		}
		if responseErr != nil {
			logEntry.ErrorMessage = responseErr.Error()
		}
		if err := a.store.RecordRequestLog(r.Context(), *logEntry); err != nil {
			a.logError("recording request log", err)
		}
	}()

	req := &PendingRequest{
		ID:         requestID,
		TunnelID:   session.TunnelID,
		Method:     r.Method,
		Session:    session,
		ResponseCh: make(chan *PendingResponse, 1),
		ErrorCh:    make(chan error, 1),
		bodyCh:     make(chan []byte, protocol.DefaultPerRequestFrameQueue),
		done:       make(chan struct{}),
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		req.wsCh = make(chan *protocol.Frame, protocol.DefaultPerRequestFrameQueue)
	}
	a.pending.Add(req)
	defer func() {
		close(req.done)
		a.pending.Remove(requestID)
	}()
	// Close signals Done before failing pending requests. Check after adding
	// this request so it can't slip past disconnect cleanup.
	if session.isClosed() {
		responseErr = errTunnelConnectionClosed
		statusCode = http.StatusBadGateway
		http.Error(w, responseErr.Error(), statusCode)
		return
	}

	requestFrameHeaders := make(map[string]*protocol.StringList, len(forwardHeaders))
	for key, values := range forwardHeaders {
		requestFrameHeaders[key] = &protocol.StringList{Values: values}
	}
	if err := session.Enqueue(&protocol.Frame{
		Type:          protocol.FrameType_REQUEST_START,
		RequestId:     requestID,
		Method:        r.Method,
		Path:          requestPath,
		Headers:       requestFrameHeaders,
		ContentLength: r.ContentLength,
	}); err != nil {
		responseErr = err
		statusCode = http.StatusBadGateway
		http.Error(w, err.Error(), statusCode)
		return
	}

	go a.streamRequestBody(r, session, req, requestCapture)

	select {
	case resp := <-req.ResponseCh:
		statusCode = resp.Status
		responseHeaders = resp.Headers

		if resp.Status == http.StatusSwitchingProtocols {
			// WebSocket upgrade — hijack connection and bridge over tunnel
			upgrader := websocket.Upgrader{
				CheckOrigin: func(r *http.Request) bool { return true },
			}
			// Apply backend response headers to the 101 response
			for k, v := range resp.Headers {
				for _, val := range v {
					w.Header().Add(k, val)
				}
			}
			userConn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				responseErr = err
				statusCode = http.StatusBadGateway
				http.Error(w, err.Error(), statusCode)
				return
			}

			bridge := NewWSBridge(requestID, session, userConn)
			defer bridge.Close()
			go bridge.forwardUserToTunnel()
			for {
				select {
				case frame := <-req.wsCh:
					bridge.ForwardTunnelToUser(frame)
				case <-bridge.Done():
					return
				case err := <-req.ErrorCh:
					responseErr = err
					return
				case <-session.Done():
					responseErr = errTunnelConnectionClosed
					return
				}
			}
		}

		responseCapture = NewBodyCapture(contentTypeFromHeaders(resp.Headers))
		protocol.ApplyHeaders(w.Header(), resp.Headers)
		w.WriteHeader(resp.Status)

		flusher, canFlush := w.(http.Flusher)
		flushStreaming := canFlush && shouldFlushStreamingResponse(contentTypeFromHeaders(resp.Headers))
		if flushStreaming {
			flusher.Flush()
		}

		for {
			select {
			case chunk, ok := <-req.bodyCh:
				if !ok {
					return
				}
				responseCapture.Observe(chunk)
				if _, err := w.Write(chunk); err != nil {
					responseErr = err
					return
				}
				if flushStreaming {
					flusher.Flush()
				}
			case err := <-req.ErrorCh:
				responseErr = err
				return
			case <-r.Context().Done():
				responseErr = r.Context().Err()
				_ = session.Enqueue(&protocol.Frame{Type: protocol.FrameType_REQUEST_CANCEL, RequestId: requestID, Error: responseErr.Error()})
				return
			}
		}
	case err := <-req.ErrorCh:
		responseErr = err
		if re, ok := err.(*requestError); ok {
			statusCode = re.status
			http.Error(w, re.msg, re.status)
		} else {
			statusCode = http.StatusBadGateway
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
	case <-r.Context().Done():
		responseErr = r.Context().Err()
		statusCode = 499
		_ = session.Enqueue(&protocol.Frame{Type: protocol.FrameType_REQUEST_CANCEL, RequestId: requestID, Error: responseErr.Error()})
	}
}

type requestError struct {
	status int
	msg    string
}

func (e *requestError) Error() string { return e.msg }

func (a *App) streamRequestBody(r *http.Request, session *TunnelSession, req *PendingRequest, requestCapture *BodyCapture) {
	defer func() {
		_ = session.Enqueue(&protocol.Frame{Type: protocol.FrameType_REQUEST_END, RequestId: req.ID})
	}()
	if r.Body == nil {
		return
	}
	defer r.Body.Close()

	buf := make([]byte, protocol.DefaultChunkSize)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			requestCapture.Observe(chunk)
			if enqueueErr := session.Enqueue(&protocol.Frame{
				Type:      protocol.FrameType_REQUEST_BODY,
				RequestId: req.ID,
				Chunk:     chunk,
			}); enqueueErr != nil {
				req.Fail(enqueueErr)
				return
			}
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			req.Fail(err)
			_ = session.Enqueue(&protocol.Frame{Type: protocol.FrameType_REQUEST_CANCEL, RequestId: req.ID, Error: err.Error()})
			return
		}
	}
}

func cloneHeaders(h http.Header) map[string][]string {
	result := make(map[string][]string)
	for k, vs := range h {
		vals := make([]string, len(vs))
		copy(vals, vs)
		result[k] = vals
	}
	return result
}

func convertHeaders(h map[string]*protocol.StringList) map[string][]string {
	result := make(map[string][]string)
	for k, v := range h {
		result[k] = v.GetValues()
	}
	return result
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	neg := false
	if n < 0 {
		neg = true
		n = -n
	}
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	if neg {
		digits = "-" + digits
	}
	return digits
}
