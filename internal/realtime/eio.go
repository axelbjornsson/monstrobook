package realtime

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

// Engine.IO v4 over WebSocket and HTTP long-polling (with WebSocket upgrade).
// Direct WebSocket clients (e.g. mobile apps with transports: ['websocket'])
// upgrade immediately; default Socket.IO v4 clients (e.g. the v3.0.0 React web
// UI) handshake over polling and upgrade to WebSocket via 2probe/3probe/5.

const (
	defaultPingInterval   = 25 * time.Second
	defaultPingTimeout    = 20 * time.Second
	defaultUpgradeTimeout = 10 * time.Second
	maxPayload            = 1000000
	outBuffer             = 256
	writeTimeout          = 5 * time.Second
)

type transportState uint8

const (
	transportWebSocket transportState = iota
	transportPolling
	transportUpgrading
)

// conn is one Engine.IO connection. In direct WebSocket mode it has a reader
// (the HTTP handler goroutine), one writer goroutine draining out, and a
// heartbeat goroutine. In polling mode it serves HTTP GET/POST requests by sid
// and may seamlessly upgrade to WebSocket while preserving the Socket.IO state.
type conn struct {
	sid           string
	hub           *Hub
	path          string
	handshakeReq  *http.Request
	out           chan string
	done          chan struct{}
	upgradeNotify chan struct{}
	once          sync.Once
	wg            sync.WaitGroup // tracks active polling handlers and upgraded WS I/O
	readMu        sync.Mutex     // serializes incoming packet processing across POST/WS

	mu            sync.Mutex
	ws            *websocket.Conn
	transport     transportState
	pollingActive bool
	pollDone      chan struct{}
	closed        bool
	reason        string
	aborted       bool
	pong          chan struct{}
	sock          *Socket
}

func randomID() string {
	var b [15]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func setEngineCORS(w http.ResponseWriter) {
	if w.Header().Get("Access-Control-Allow-Origin") == "" {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
}

func engineError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	setEngineCORS(w)
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{code, message})
}

// serveEngine validates the Engine.IO query and dispatches WebSocket or HTTP
// long-polling requests.
func (h *Hub) serveEngine(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method == http.MethodOptions {
		setEngineCORS(w)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		if hdrs := r.Header.Get("Access-Control-Request-Headers"); hdrs != "" {
			w.Header().Set("Access-Control-Allow-Headers", hdrs)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	q := r.URL.Query()
	transport := q.Get("transport")
	if transport != "websocket" && transport != "polling" {
		engineError(w, 0, "Transport unknown")
		return
	}
	if q.Get("EIO") != "4" {
		engineError(w, 5, "Unsupported protocol version")
		return
	}
	sid := q.Get("sid")
	if transport == "polling" {
		if sid == "" {
			h.servePollingHandshake(w, r, path)
			return
		}
		h.servePollingSession(w, r, sid)
		return
	}
	if sid != "" {
		h.serveWebSocketUpgrade(w, r, sid)
		return
	}
	// Any Origin is accepted, like the TypeScript server's CORS origin "*".
	server := websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler:   func(ws *websocket.Conn) { h.serveConn(ws, r, path) },
	}
	server.ServeHTTP(w, r)
}

func (h *Hub) openPacket(sid string, upgrades []string) string {
	open, _ := json.Marshal(struct {
		SID          string   `json:"sid"`
		Upgrades     []string `json:"upgrades"`
		PingInterval int64    `json:"pingInterval"`
		PingTimeout  int64    `json:"pingTimeout"`
		MaxPayload   int      `json:"maxPayload"`
	}{sid, upgrades, h.pingInterval.Milliseconds(), h.pingTimeout.Milliseconds(), maxPayload})
	return "0" + string(open)
}

func (h *Hub) serveConn(ws *websocket.Conn, r *http.Request, path string) {
	ws.MaxPayloadBytes = maxPayload // the advertised limit; the library default is 32 MiB
	c := &conn{
		ws:        ws,
		hub:       h,
		path:      path,
		transport: transportWebSocket,
		out:       make(chan string, outBuffer),
		done:      make(chan struct{}),
		pong:      make(chan struct{}, 1),
	}
	if !h.addConn(c) {
		_ = ws.Close()
		return
	}
	defer h.removeConn(c)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); c.writeLoop() }()
	go func() { defer wg.Done(); c.heartbeat() }()
	c.send(h.openPacket(randomID(), []string{}))
	c.readLoop(r)
	c.close("transport close")
	wg.Wait()
	c.fireDisconnect()
}

// send queues one Engine.IO packet. It never blocks: when the buffer is full
// the connection is closed. Sending on a closed connection is a no-op.
func (c *conn) send(packet string) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.out <- packet:
		return true
	default:
		if c.abort("transport error") {
			slog.Warn("[SocketAuthority] Socket send buffer full, closing connection")
		}
		return false
	}
}

// close ends the connection once; the first reason wins. Queued packets are
// flushed by the writer before the WebSocket closes. It reports whether this
// call performed the close transition.
func (c *conn) close(reason string) bool {
	closed := false
	c.once.Do(func() {
		c.mu.Lock()
		c.reason = reason
		c.closed = true
		c.mu.Unlock()
		close(c.done)
		closed = true
	})
	return closed
}

func (c *conn) abort(reason string) bool {
	closed := c.close(reason)
	c.mu.Lock()
	c.aborted = true
	if c.ws != nil {
		_ = c.ws.SetWriteDeadline(time.Now())
	}
	c.mu.Unlock()
	return closed
}

func (c *conn) closeReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

func (c *conn) write(packet string) error {
	c.mu.Lock()
	if c.aborted {
		c.mu.Unlock()
		return net.ErrClosed
	}
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeTimeout))
	c.mu.Unlock()
	return websocket.Message.Send(c.ws, packet)
}

func (c *conn) writeLoop() {
	defer func() { _ = c.ws.Close() }()
	for {
		select {
		case packet := <-c.out:
			if c.write(packet) != nil {
				c.close("transport error")
				return
			}
		case <-c.done:
			for {
				select {
				case packet := <-c.out:
					if c.write(packet) != nil {
						return
					}
				default:
					return
				}
			}
		}
	}
}

// heartbeat sends "2" every pingInterval and closes the connection when no "3"
// arrives within pingTimeout.
func (c *conn) heartbeat() {
	for {
		select {
		case <-c.done:
			return
		case <-time.After(c.hub.pingInterval):
		}
		select {
		case <-c.pong:
		default:
		}
		if !c.send("2") {
			return
		}
		select {
		case <-c.done:
			return
		case <-c.pong:
		case <-time.After(c.hub.pingTimeout):
			c.close("ping timeout")
			return
		}
	}
}

func (c *conn) handleEnginePacket(msg string, r *http.Request) bool {
	if msg == "" {
		return true
	}
	switch msg[0] {
	case '3':
		select {
		case c.pong <- struct{}{}:
		default:
		}
	case '1':
		c.close("transport close")
		return false
	case '4':
		if !c.handleSocketPacket(msg[1:], r) {
			return false
		}
	}
	return true
}

func (c *conn) readLoop(r *http.Request) {
	for {
		var msg string
		if err := websocket.Message.Receive(c.ws, &msg); err != nil {
			return
		}
		select {
		case <-c.done:
			return
		default:
		}
		c.readMu.Lock()
		ok := c.handleEnginePacket(msg, r)
		c.readMu.Unlock()
		if !ok {
			return
		}
	}
}
