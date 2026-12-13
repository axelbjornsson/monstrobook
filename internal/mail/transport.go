package mail

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"monstrobook/internal/ids"
)

const (
	dialTimeout      = 10 * time.Second // TCP connect plus TLS handshake
	handshakeTimeout = 30 * time.Second // greeting, STARTTLS, AUTH and envelope
	sessionTimeout   = 10 * time.Minute // the whole session, which carries the attachment
)

// server is how to reach and log in to an SMTP server.
type server struct {
	Host      string
	Port      int
	Implicit  bool // TLS from the first byte instead of STARTTLS when offered
	VerifyTLS bool
	User      string
	Pass      string
}

// message is a plain-text mail, or an empty HTML mail with one attachment that
// is streamed from disk.
type message struct {
	From, To, Subject string
	Body              string // text/plain body, used when AttachPath is empty
	AttachPath        string
	AttachName        string    // file name shown to the recipient
	attach            io.Reader // optional test hook for streaming/read-error tests
}

// connectError means the session failed before any message was sent (connect,
// STARTTLS or login). Handlers answer it with the "verify" message, as the
// upstream transporter.verify() step does.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }

// send delivers one message in one SMTP session. Addresses are checked before
// any network I/O; an address with a line break is rejected by net/mail.
func send(ctx context.Context, s server, m message) error {
	if s.Host == "" {
		return &connectError{errors.New("SMTP host is required")}
	}
	from, err := mail.ParseAddress(m.From)
	if err != nil {
		return fmt.Errorf("invalid from address: %w", err)
	}
	to, err := mail.ParseAddress(m.To)
	if err != nil {
		return fmt.Errorf("invalid recipient address: %w", err)
	}
	attach := m.attach
	if attach == nil && m.AttachPath != "" {
		file, err := os.Open(m.AttachPath)
		if err != nil {
			return fmt.Errorf("open attachment: %w", err)
		}
		defer file.Close()
		attach = file
	}
	ctx, cancel := context.WithCancel(ctx) // cancelling the request closes the connection
	defer cancel()
	client, conn, err := s.dial(ctx)
	if err != nil {
		return &connectError{err}
	}
	defer client.Close()
	_ = conn.SetDeadline(time.Now().Add(sessionTimeout)) // the attachment may be large; a failure shows as a write error
	if err := client.Mail(from.Address); err != nil {
		return fmt.Errorf("mail from: %w", err)
	}
	if err := client.Rcpt(to.Address); err != nil {
		return fmt.Errorf("rcpt to: %w", err)
	}
	body, err := client.Data()
	if err != nil {
		return fmt.Errorf("data: %w", err)
	}
	if err := m.writeToReader(body, from, to, attach); err != nil {
		// Do not call body.Close(): net/smtp writes "\r\n.\r\n" on Close,
		// which would commit a truncated message. defer client.Close() drops
		// the connection cleanly.
		return fmt.Errorf("write message: %w", err)
	}
	if err := body.Close(); err != nil {
		return fmt.Errorf("end of data: %w", err)
	}
	_ = client.Quit() // the message is accepted; a failed goodbye changes nothing
	return nil
}

// dial connects, upgrades to TLS where configured or offered, and logs in.
func (s server) dial(ctx context.Context) (*smtp.Client, net.Conn, error) {
	tlsConfig := &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: !s.VerifyTLS} //nolint:gosec // only when the admin turned rejectUnauthorized off
	if !s.VerifyTLS {
		slog.Warn("SMTP certificate verification is disabled", "host", s.Host)
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	address := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	dial := (&net.Dialer{}).DialContext
	if s.Implicit {
		dial = (&tls.Dialer{Config: tlsConfig}).DialContext
	}
	conn, err := dial(dialCtx, "tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to %s: %w", address, err)
	}
	context.AfterFunc(ctx, func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout)) // a failure here surfaces as the next read error
	client, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("greeting: %w", err)
	}
	// Like nodemailer: unless the connection is implicit TLS, upgrade whenever
	// the server offers STARTTLS. PlainAuth refuses to send the password over
	// an unencrypted connection to a non-local host.
	if ok, _ := client.Extension("STARTTLS"); ok && !s.Implicit {
		err = client.StartTLS(tlsConfig)
	}
	if err == nil && s.User != "" {
		err = client.Auth(smtpAuth(client, s))
	}
	if err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("login: %w", err)
	}
	return client, conn, nil
}

func smtpAuth(client *smtp.Client, s server) smtp.Auth {
	if ok, mechs := client.Extension("AUTH"); ok && !hasAuthMech(mechs, "PLAIN") && hasAuthMech(mechs, "LOGIN") {
		return &loginAuth{user: s.User, pass: s.Pass, host: s.Host}
	}
	return smtp.PlainAuth("", s.User, s.Pass, s.Host)
}

func hasAuthMech(mechs, want string) bool {
	for _, m := range strings.Fields(mechs) {
		if strings.EqualFold(m, want) {
			return true
		}
	}
	return false
}

func isLocalhost(name string) bool {
	return name == "localhost" || name == "127.0.0.1" || name == "::1"
}

// loginAuth implements SMTP AUTH LOGIN (draft-murchison-sasl-login-00). Like
// PlainAuth, it refuses to send credentials unencrypted to non-local hosts.
type loginAuth struct {
	user, pass, host string
	step             int
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS && !isLocalhost(server.Name) {
		return "", nil, errors.New("unencrypted connection")
	}
	if server.Name != a.host {
		return "", nil, errors.New("wrong host name")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.user), nil
	case 2:
		return []byte(a.pass), nil
	default:
		return nil, errors.New("unexpected server challenge")
	}
}

// writeTo writes the message in SMTP DATA form.
func (m message) writeTo(w io.Writer, from, to *mail.Address) error {
	return m.writeToReader(w, from, to, m.attach)
}

func (m message) writeToReader(w io.Writer, from, to *mail.Address, attach io.Reader) error {
	_, domain, _ := strings.Cut(from.Address, "@")
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\nMIME-Version: 1.0\r\n",
		from, to, mime.QEncoding.Encode("utf-8", m.Subject), time.Now().Format(time.RFC1123Z), ids.Must(), domain); err != nil {
		return err
	}
	if attach == nil && m.AttachPath == "" {
		_, err := io.WriteString(w, "Content-Type: text/plain; charset=utf-8\r\n\r\n"+m.Body)
		return err
	}
	if attach == nil {
		file, err := os.Open(m.AttachPath)
		if err != nil {
			return err
		}
		defer file.Close()
		attach = file
	}
	parts := multipart.NewWriter(w)
	if _, err := fmt.Fprintf(w, "Content-Type: %s\r\n\r\n", mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": parts.Boundary()})); err != nil {
		return err
	}
	html, err := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {"text/html; charset=utf-8"}})
	if err != nil {
		return err
	}
	if _, err := io.WriteString(html, `<div dir="auto"></div>`); err != nil {
		return err
	}
	name := filepath.Base(m.AttachName)
	// FormatMediaType encodes a non-ASCII name as RFC 2231 filename*=utf-8''...
	part, err := parts.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType("application/octet-stream", map[string]string{"name": name})},
		"Content-Transfer-Encoding": {"base64"},
		"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
	})
	if err != nil {
		return err
	}
	// Buffer the attachment file so 57-byte base64 lines do not issue one
	// read(2) syscall per line on multi-megabyte ebooks.
	src := bufio.NewReaderSize(attach, 64<<10)
	// 57 bytes encode to one 76-character base64 line.
	raw, line := make([]byte, 57), make([]byte, 78)
	for {
		n, err := io.ReadFull(src, raw)
		if n > 0 {
			encoded := base64.StdEncoding.EncodedLen(n)
			base64.StdEncoding.Encode(line, raw[:n])
			copy(line[encoded:], "\r\n")
			if _, werr := part.Write(line[:encoded+2]); werr != nil {
				return werr
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return parts.Close()
		} else if err != nil {
			return err
		}
	}
}
