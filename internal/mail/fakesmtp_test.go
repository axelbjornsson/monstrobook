package mail

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"monstrobook/internal/testassert"
)

// fakeSMTP is a minimal SMTP server on a local listener. It accepts any number
// of sessions, records each delivered message and can require AUTH PLAIN/LOGIN.
type fakeSMTP struct {
	listener  net.Listener
	user      string // when set, AUTH with user/pass is required
	pass      string
	authMechs string // advertised AUTH mechanisms when user != ""; defaults to "PLAIN"
	rejectTo  bool   // answer RCPT TO with 550

	mu          sync.Mutex
	messages    []delivered
	authUsed    string
	dataStarted int
	dataAborted int
}

type delivered struct{ From, To, Data string }

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testassert.NoError(t, err)
	f := &fakeSMTP{listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeSMTP) addr() (host string, port int) {
	tcp := f.listener.Addr().(*net.TCPAddr)
	return tcp.IP.String(), tcp.Port
}

func (f *fakeSMTP) received() []delivered {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]delivered(nil), f.messages...)
}

func (f *fakeSMTP) lastAuth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authUsed
}

func (f *fakeSMTP) dataStats() (started, aborted int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dataStarted, f.dataAborted
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	reply := func(format string, args ...any) { _, _ = fmt.Fprintf(conn, format+"\r\n", args...) }
	reader := bufio.NewReader(conn)
	reply("220 localhost ESMTP")
	var current delivered
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(command, "EHLO"):
			if f.user != "" {
				mechs := f.authMechs
				if mechs == "" {
					mechs = "PLAIN"
				}
				reply("250-localhost")
				reply("250 AUTH " + mechs)
			} else {
				reply("250 localhost")
			}
		case strings.HasPrefix(command, "AUTH PLAIN "):
			f.mu.Lock()
			f.authUsed = "PLAIN"
			f.mu.Unlock()
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(command, "AUTH PLAIN "))
			if string(raw) == "\x00"+f.user+"\x00"+f.pass {
				reply("235 ok")
			} else {
				reply("535 bad credentials")
			}
		case command == "AUTH LOGIN":
			f.mu.Lock()
			f.authUsed = "LOGIN"
			f.mu.Unlock()
			reply("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
			uLine, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			uRaw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(uLine))
			reply("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
			pLine, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			pRaw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(pLine))
			if string(uRaw) == f.user && string(pRaw) == f.pass {
				reply("235 ok")
			} else {
				reply("535 bad credentials")
			}
		case strings.HasPrefix(command, "MAIL FROM:"):
			current = delivered{From: strings.Trim(strings.TrimPrefix(command, "MAIL FROM:"), "<>")}
			reply("250 ok")
		case strings.HasPrefix(command, "RCPT TO:"):
			if f.rejectTo {
				reply("550 no such user")
				continue
			}
			current.To = strings.Trim(strings.TrimPrefix(command, "RCPT TO:"), "<>")
			reply("250 ok")
		case command == "DATA":
			f.mu.Lock()
			f.dataStarted++
			f.mu.Unlock()
			reply("354 go ahead")
			var data strings.Builder
			for {
				part, err := reader.ReadString('\n')
				if err != nil {
					f.mu.Lock()
					f.dataAborted++
					f.mu.Unlock()
					return
				}
				if part == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(part, ".")) // undo dot-stuffing
			}
			current.Data = data.String()
			f.mu.Lock()
			f.messages = append(f.messages, current)
			f.mu.Unlock()
			reply("250 queued")
		case command == "QUIT":
			reply("221 bye")
			return
		default:
			reply("250 ok")
		}
	}
}
