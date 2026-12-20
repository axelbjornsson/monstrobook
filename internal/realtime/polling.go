package realtime

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

const (
	// eioRecordSeparator separates multiple packets in an Engine.IO v4 HTTP
	// polling payload (ASCII RS, 0x1e).
	eioRecordSeparator = "\x1e"

	// upgradingPollDelay avoids busy-looping if a client opens a fresh polling
	// GET while a WebSocket upgrade probe is already in progress.
	upgradingPollDelay = 50 * time.Millisecond
)

func cloneHandshakeRequest(r *http.Request) *http.Request {
	req := r.Clone(context.Background())
	req.Body = http.NoBody
	return req
}

func writePollingBody(w http.ResponseWriter, contentType, body string) {
	setEngineCORS(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func (c *conn) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.wg.Add(1)
	return true
}

func (c *conn) notifyUpgrade() {
	if c.upgradeNotify == nil {
		return
	}
	select {
	case c.upgradeNotify <- struct{}{}:
	default:
	}
}

func (c *conn) beginUpgrade() bool {
	c.mu.Lock()
	if c.closed || c.transport != transportPolling {
		c.mu.Unlock()
		return false
	}
	c.transport = transportUpgrading
	c.mu.Unlock()
	c.notifyUpgrade()
	return true
}

func (c *conn) abortUpgrade() {
	c.mu.Lock()
	if !c.closed && c.transport == transportUpgrading {
		c.transport = transportPolling
	}
	c.mu.Unlock()
	c.notifyUpgrade()
}

func (c *conn) completeUpgrade(ws *websocket.Conn) (<-chan struct{}, bool) {
	c.mu.Lock()
	if c.closed || c.transport != transportUpgrading {
		c.mu.Unlock()
		return nil, false
	}
	c.transport = transportWebSocket
	c.ws = ws
	waitPoll := c.pollDone
	c.mu.Unlock()
	c.notifyUpgrade()
	return waitPoll, true
}

func (c *conn) transportState() transportState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transport
}

// servePollingHandshake handles GET /socket.io/?EIO=4&transport=polling (no sid).
func (h *Hub) servePollingHandshake(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet {
		engineError(w, 2, "Bad handshake method")
		return
	}
	sid := randomID()
	c := &conn{
		sid:           sid,
		hub:           h,
		path:          path,
		handshakeReq:  cloneHandshakeRequest(r),
		transport:     transportPolling,
		out:           make(chan string, outBuffer),
		done:          make(chan struct{}),
		upgradeNotify: make(chan struct{}, 1),
		pong:          make(chan struct{}, 1),
	}
	if !h.addConn(c) {
		engineError(w, 3, "Bad request")
		return
	}
	go func() {
		defer h.removeConn(c)
		c.heartbeat()
		<-c.done
		c.wg.Wait()
		c.fireDisconnect()
	}()
	writePollingBody(w, "text/plain; charset=UTF-8", h.openPacket(sid, []string{"websocket"}))
}

// servePollingSession handles GET (receive) and POST (send) for an existing
// Engine.IO v4 polling session.
func (h *Hub) servePollingSession(w http.ResponseWriter, r *http.Request, sid string) {
	c := h.connBySID(sid)
	if c == nil || !c.enter() {
		engineError(w, 1, "Session ID unknown")
		return
	}
	defer c.wg.Done()

	switch r.Method {
	case http.MethodGet:
		c.servePollGet(w, r)
	case http.MethodPost:
		c.servePollPost(w, r)
	default:
		engineError(w, 3, "Bad request")
	}
}

func (c *conn) drainOut(first string) []string {
	packets := make([]string, 0, 4)
	if first != "" {
		packets = append(packets, first)
	}
	for len(packets) < outBuffer {
		select {
		case p := <-c.out:
			packets = append(packets, p)
		default:
			return packets
		}
	}
	return packets
}

func (c *conn) servePollGet(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	if c.transport == transportWebSocket {
		c.mu.Unlock()
		engineError(w, 3, "Bad request")
		return
	}
	if c.pollingActive {
		c.mu.Unlock()
		c.close("transport error")
		engineError(w, 3, "Bad request")
		return
	}
	upgrading := c.transport == transportUpgrading
	if upgrading {
		c.mu.Unlock()
		timer := time.NewTimer(upgradingPollDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-c.upgradeNotify:
		case <-c.done:
		case <-r.Context().Done():
			return
		}
		writePollingBody(w, "text/plain; charset=UTF-8", "6")
		return
	}
	done := make(chan struct{})
	c.pollingActive = true
	c.pollDone = done
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.pollingActive = false
		if c.pollDone == done {
			c.pollDone = nil
		}
		c.mu.Unlock()
		close(done)
	}()

	for {
		select {
		case <-c.upgradeNotify:
			if c.transportState() != transportPolling {
				writePollingBody(w, "text/plain; charset=UTF-8", "6")
				return
			}
		case pkt := <-c.out:
			packets := c.drainOut(pkt)
			writePollingBody(w, "text/plain; charset=UTF-8", strings.Join(packets, eioRecordSeparator))
			return
		case <-c.done:
			packets := c.drainOut("")
			if len(packets) == 0 {
				writePollingBody(w, "text/plain; charset=UTF-8", "6")
				return
			}
			writePollingBody(w, "text/plain; charset=UTF-8", strings.Join(packets, eioRecordSeparator))
			return
		case <-r.Context().Done():
			if c.transportState() == transportPolling {
				c.close("transport close")
			}
			return
		}
	}
}

func (c *conn) servePollPost(w http.ResponseWriter, r *http.Request) {
	if c.transportState() == transportWebSocket {
		engineError(w, 3, "Bad request")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPayload+1))
	if err != nil {
		c.close("transport error")
		engineError(w, 3, "Bad request")
		return
	}
	if len(raw) > maxPayload {
		setEngineCORS(w)
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	c.readMu.Lock()
loop:
	for _, msg := range strings.Split(string(raw), eioRecordSeparator) {
		select {
		case <-c.done:
			break loop
		default:
		}
		if !c.handleEnginePacket(msg, c.handshakeReq) {
			break
		}
	}
	c.readMu.Unlock()
	writePollingBody(w, "text/html", "ok")
}

// serveWebSocketUpgrade upgrades an existing Engine.IO polling session to
// WebSocket using the 2probe -> 3probe -> 5 handshake.
func (h *Hub) serveWebSocketUpgrade(w http.ResponseWriter, r *http.Request, sid string) {
	c := h.connBySID(sid)
	if c == nil || !c.enter() {
		engineError(w, 1, "Session ID unknown")
		return
	}
	defer c.wg.Done()

	if c.transportState() != transportPolling {
		engineError(w, 3, "Bad request")
		return
	}

	server := websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler:   func(ws *websocket.Conn) { c.serveUpgradeConn(ws) },
	}
	server.ServeHTTP(w, r)
}

func (c *conn) serveUpgradeConn(ws *websocket.Conn) {
	ws.MaxPayloadBytes = maxPayload

	stopClose := make(chan struct{})
	go func() {
		select {
		case <-c.done:
			_ = ws.Close()
		case <-stopClose:
		}
	}()

	_ = ws.SetReadDeadline(time.Now().Add(c.hub.upgradeTimeout))
	var msg string
	if err := websocket.Message.Receive(ws, &msg); err != nil || msg != "2probe" {
		close(stopClose)
		_ = ws.Close()
		return
	}
	if !c.beginUpgrade() {
		close(stopClose)
		_ = ws.Close()
		return
	}
	_ = ws.SetWriteDeadline(time.Now().Add(writeTimeout))
	if err := websocket.Message.Send(ws, "3probe"); err != nil {
		c.abortUpgrade()
		close(stopClose)
		_ = ws.Close()
		return
	}
	_ = ws.SetReadDeadline(time.Now().Add(c.hub.upgradeTimeout))
	if err := websocket.Message.Receive(ws, &msg); err != nil || msg != "5" {
		c.abortUpgrade()
		close(stopClose)
		_ = ws.Close()
		return
	}
	_ = ws.SetReadDeadline(time.Time{})

	waitPoll, ok := c.completeUpgrade(ws)
	if !ok {
		close(stopClose)
		_ = ws.Close()
		return
	}
	if waitPoll != nil {
		<-waitPoll
	}
	// From here on, writeLoop owns closing ws when c.done is closed.
	close(stopClose)

	var writeWG sync.WaitGroup
	writeWG.Add(1)
	go func() {
		defer writeWG.Done()
		c.writeLoop()
	}()
	c.readLoop(c.handshakeReq)
	c.close("transport close")
	writeWG.Wait()
}
