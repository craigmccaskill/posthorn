package smtp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/craigmccaskill/posthorn/config"
	"github.com/craigmccaskill/posthorn/metrics"
	"github.com/craigmccaskill/posthorn/transport"
)

// --- Mock transport for SMTP tests ---

type mockTransport struct {
	mu     sync.Mutex
	sent   []transport.Message
	result transport.SendResult
	err    error

	// errQueue, when non-empty, overrides err: each Send pops the head
	// and returns it (nil = success). Lets retry tests script
	// fail-then-succeed sequences.
	errQueue []error
}

func (m *mockTransport) Send(_ context.Context, msg transport.Message) (transport.SendResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	if len(m.errQueue) > 0 {
		e := m.errQueue[0]
		m.errQueue = m.errQueue[1:]
		return m.result, e
	}
	return m.result, m.err
}

func (m *mockTransport) Sent() []transport.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]transport.Message, len(m.sent))
	copy(out, m.sent)
	return out
}

// --- Fixture: listener + raw textproto client ---

type smtpFixture struct {
	t        *testing.T
	listener *Listener
	mt       *mockTransport
	addr     string
	ctx      context.Context
	cancel   context.CancelFunc
}

func startListener(t *testing.T, cfg ListenerConfig, rec ...*metrics.Recorder) *smtpFixture {
	t.Helper()
	return startListenerLogged(t, cfg, nil, rec...)
}

// startListenerLogged is startListener with the listener's log output
// going to logger (nil discards it).
func startListenerLogged(t *testing.T, cfg ListenerConfig, logger *slog.Logger, rec ...*metrics.Recorder) *smtpFixture {
	t.Helper()
	if cfg.MaxMessageSize == "" {
		cfg.MaxMessageSize = "1MB"
	}
	mt := &mockTransport{}
	maxBody := int64(1 << 20) // 1MB for tests
	var recorder *metrics.Recorder
	if len(rec) > 0 {
		recorder = rec[0]
	}
	l, err := New(cfg, mt, maxBody, logger, recorder)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		// We can't easily test Start because it blocks; manually
		// bind a listener and call handleConnection.
		_ = ctx // suppress unused
		close(started)
	}()
	<-started

	// Bind ourselves to a random port and intercept.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	l.mu.Lock()
	l.listener = ln
	l.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			l.wg.Add(1)
			go func(c net.Conn) {
				defer l.wg.Done()
				l.handleConnection(c)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		l.wg.Wait()
	})
	return &smtpFixture{
		t:        t,
		listener: l,
		mt:       mt,
		addr:     ln.Addr().String(),
		ctx:      ctx,
		cancel:   cancel,
	}
}

// dial connects to the listener and reads the greeting. Returns the
// textproto.Conn for further commands. Caller closes via the cleanup
// function.
func (f *smtpFixture) dial() *textproto.Conn {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		f.t.Fatalf("dial: %v", err)
	}
	tp := textproto.NewConn(conn)
	f.t.Cleanup(func() { _ = tp.Close() })
	// Read greeting.
	if _, _, err := tp.ReadResponse(220); err != nil {
		f.t.Fatalf("read greeting: %v", err)
	}
	return tp
}

// expect reads a response and asserts the code matches.
func expect(t *testing.T, tp *textproto.Conn, wantCode int) string {
	t.Helper()
	code, msg, err := tp.ReadResponse(wantCode)
	if err != nil {
		t.Fatalf("expected %d, got code=%d msg=%q err=%v", wantCode, code, msg, err)
	}
	return msg
}

// expectCode reads a response without enforcing a particular code, returning
// the actual code + message.
func expectCode(t *testing.T, tp *textproto.Conn) (int, string) {
	t.Helper()
	code, msg, err := tp.ReadResponse(0)
	if err != nil {
		// textproto returns "ReadResponse: <ErrorResponse>" — extract code from err.
		if er, ok := err.(*textproto.Error); ok {
			return er.Code, er.Msg
		}
		t.Fatalf("read response: %v", err)
	}
	return code, msg
}

// --- Config / Validate tests ---

func TestListenerConfig_RequiresListen(t *testing.T) {
	c := ListenerConfig{AllowedSenders: []string{"*"}, Transport: config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Errorf("expected listen-required error, got: %v", err)
	}
}

func TestListenerConfig_RequiresSenderAllowlist(t *testing.T) {
	c := ListenerConfig{
		Listen:                  ":2525",
		AllowedSenders:          nil,
		MaxRecipientsPerSession: 10,
		Transport:               config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "allowed_senders") {
		t.Errorf("expected allowed_senders error, got: %v", err)
	}
}

func TestListenerConfig_AuthSMTPRequiresUsers(t *testing.T) {
	c := ListenerConfig{
		Listen:         ":2525",
		AllowedSenders: []string{"*@example.com"},
		AuthRequired:   AuthSMTP,
		Transport:      config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "smtp_users") {
		t.Errorf("expected smtp_users-required error, got: %v", err)
	}
}

func TestListenerConfig_ClientCertRequiresCA(t *testing.T) {
	c := ListenerConfig{
		Listen:         ":2525",
		AllowedSenders: []string{"*"},
		AuthRequired:   AuthClientCert,
		TLSCert:        "/dev/null",
		TLSKey:         "/dev/null",
		Transport:      config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "client_cert_ca") {
		t.Errorf("expected client_cert_ca-required error, got: %v", err)
	}
}

func TestListenerConfig_RequireTLSRequiresCertKey(t *testing.T) {
	c := ListenerConfig{
		Listen:         ":2525",
		AllowedSenders: []string{"*"},
		RequireTLS:     true,
		AuthRequired:   AuthSMTP,
		SMTPUsers:      []User{{Username: "u", Password: "p"}},
		Transport:      config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "tls_cert") {
		t.Errorf("expected tls_cert-required error, got: %v", err)
	}
}

// --- Wire-level tests ---

func baseTestConfig() ListenerConfig {
	return ListenerConfig{
		Listen:                  "127.0.0.1:0",
		RequireTLS:              false, // tests use plain text + manual AUTH PLAIN
		AuthRequired:            AuthSMTP,
		SMTPUsers:               []User{{Username: "user", Password: "pass"}},
		AllowedSenders:          []string{"*@example.com"},
		MaxRecipientsPerSession: 5,
		MaxMessageSize:          "1MB",
		Transport: config.TransportConfig{
			Type:     "postmark",
			Settings: map[string]any{"api_key": "k"},
		},
	}
}

func authPlainCreds(user, pass string) string {
	raw := "\x00" + user + "\x00" + pass
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func TestSMTP_HappyPath_DeliversMessage(t *testing.T) {
	f := startListener(t, baseTestConfig())
	tp := f.dial()

	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)

	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)

	_ = tp.PrintfLine("MAIL FROM:<noreply@example.com>")
	expect(t, tp, 250)

	_ = tp.PrintfLine("RCPT TO:<alice@somewhere.com>")
	expect(t, tp, 250)

	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)

	dataBody := "From: noreply@example.com\r\n" +
		"Subject: Hello\r\n" +
		"\r\n" +
		"Body text.\r\n"
	_ = tp.PrintfLine("%s.", dataBody)
	expect(t, tp, 250)

	_ = tp.PrintfLine("QUIT")
	expect(t, tp, 221)

	// Give the goroutine a moment to land the Send call.
	waitForSend(t, f.mt, 1, 500*time.Millisecond)

	sent := f.mt.Sent()
	if len(sent) != 1 {
		t.Fatalf("transport.Send count = %d, want 1", len(sent))
	}
	if sent[0].From != "noreply@example.com" {
		t.Errorf("From = %q, want %q", sent[0].From, "noreply@example.com")
	}
	if len(sent[0].To) != 1 || sent[0].To[0] != "alice@somewhere.com" {
		t.Errorf("To = %v, want [alice@somewhere.com]", sent[0].To)
	}
	if sent[0].Subject != "Hello" {
		t.Errorf("Subject = %q", sent[0].Subject)
	}
	if !strings.Contains(sent[0].BodyText, "Body text.") {
		t.Errorf("BodyText missing %q: %s", "Body text.", sent[0].BodyText)
	}
}

func TestSMTP_AuthRequiredBeforeMail(t *testing.T) {
	f := startListener(t, baseTestConfig())
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("MAIL FROM:<a@example.com>")
	code, _ := expectCode(t, tp)
	if code != 530 {
		t.Errorf("MAIL before AUTH got %d, want 530", code)
	}
}

func TestSMTP_WrongPassword_Rejects(t *testing.T) {
	f := startListener(t, baseTestConfig())
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "wrong"))
	code, _ := expectCode(t, tp)
	if code != 535 {
		t.Errorf("AUTH with wrong password got %d, want 535", code)
	}
}

func TestSMTP_SenderNotInAllowlist_550(t *testing.T) {
	cfg := baseTestConfig()
	cfg.AllowedSenders = []string{"noreply@example.com"} // exact match only
	f := startListener(t, cfg)
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<other@example.com>")
	code, _ := expectCode(t, tp)
	if code != 550 {
		t.Errorf("MAIL with disallowed sender got %d, want 550", code)
	}
}

func TestSMTP_RecipientCap_452(t *testing.T) {
	cfg := baseTestConfig()
	cfg.MaxRecipientsPerSession = 2
	f := startListener(t, cfg)
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<a@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<r1@x.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<r2@x.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<r3@x.com>")
	code, _ := expectCode(t, tp)
	if code != 452 {
		t.Errorf("RCPT beyond cap got %d, want 452", code)
	}
}

func TestSMTP_RecipientAllowlist_550(t *testing.T) {
	cfg := baseTestConfig()
	cfg.AllowedRecipients = []string{"*@yourdomain.com"}
	f := startListener(t, cfg)
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<a@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<eve@attacker.com>")
	code, _ := expectCode(t, tp)
	if code != 550 {
		t.Errorf("RCPT to disallowed got %d, want 550", code)
	}
}

func TestSMTP_RequireTLS_BlocksAuthBeforeSTARTTLS(t *testing.T) {
	cfg := baseTestConfig()
	cfg.RequireTLS = true
	certPath, keyPath := writeSelfSignedCert(t)
	cfg.TLSCert = certPath
	cfg.TLSKey = keyPath
	f := startListener(t, cfg)
	tp := f.dial()
	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	code, _ := expectCode(t, tp)
	if code != 530 {
		t.Errorf("AUTH before STARTTLS got %d, want 530", code)
	}
}

func TestSMTP_MessageSizeCap_552(t *testing.T) {
	cfg := baseTestConfig()
	// Construct listener with tiny max body.
	mt := &mockTransport{}
	l, err := New(cfg, mt, 100, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	l.mu.Lock()
	l.listener = ln
	l.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			l.wg.Add(1)
			go func(c net.Conn) {
				defer l.wg.Done()
				l.handleConnection(c)
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); l.wg.Wait() })

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	tp := textproto.NewConn(conn)
	_, _, _ = tp.ReadResponse(220)

	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<a@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<x@x.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)

	bigBody := "From: a@example.com\r\nSubject: S\r\n\r\n" + strings.Repeat("X", 500)
	_ = tp.PrintfLine("%s.", bigBody)
	code, _ := expectCode(t, tp)
	if code != 552 {
		t.Errorf("oversized DATA got %d, want 552", code)
	}
}

// --- MIME parsing tests (unit) ---

func TestParseMIMEToMessage_PlainText(t *testing.T) {
	data := []byte("From: a@example.com\r\nSubject: Hello\r\n\r\nBody text.\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if msg.From != "a@example.com" {
		t.Errorf("From = %q", msg.From)
	}
	if msg.Subject != "Hello" {
		t.Errorf("Subject = %q", msg.Subject)
	}
	if !strings.Contains(msg.BodyText, "Body text.") {
		t.Errorf("BodyText = %q", msg.BodyText)
	}
	if len(msg.To) != 1 || msg.To[0] != "r@example.com" {
		t.Errorf("To = %v (must come from envelope, not MIME)", msg.To)
	}
}

func TestParseMIMEToMessage_RecipientsFromEnvelopeNotMIME_NFR22(t *testing.T) {
	// Malicious MIME tries to add Bcc: header. The envelope is the
	// source of truth; the MIME Bcc must be ignored.
	data := []byte(
		"From: attacker@evil.com\r\n" +
			"To: visible@example.com\r\n" +
			"Bcc: victim@target.com\r\n" +
			"Subject: hi\r\n" +
			"\r\n" +
			"body\r\n")
	msg, err := parseMIMEToMessage(data, "attacker@evil.com", []string{"intended@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(msg.To) != 1 || msg.To[0] != "intended@example.com" {
		t.Errorf("To = %v, want [intended@example.com] only (Bcc/To from MIME must be ignored)", msg.To)
	}
}

func TestParseMIMEToMessage_MultipartPrefersTextPlain(t *testing.T) {
	boundary := "BOUNDARY"
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: Multi\r\n" +
			"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n" +
			"\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n" +
			"\r\n" +
			"plain version\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"\r\n" +
			"<p>html version</p>\r\n" +
			"--" + boundary + "--\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(msg.BodyText, "plain version") {
		t.Errorf("BodyText should prefer text/plain: %q", msg.BodyText)
	}
	if strings.Contains(msg.BodyText, "<p>") {
		t.Errorf("BodyText leaked HTML: %q", msg.BodyText)
	}
	// FR75: the html part is captured alongside, not dropped.
	if !strings.Contains(msg.BodyHTML, "<p>html version</p>") {
		t.Errorf("BodyHTML not captured from multipart: %q", msg.BodyHTML)
	}
}

func TestParseMIMEToMessage_HTMLOnly_AcceptedWithDerivedText(t *testing.T) {
	// v1.x rejected HTML-only mail with 554; FR75 accepts it and derives
	// the text part so the outbound send stays well-formed multipart.
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: HTML\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"\r\n" +
			"<p>only html</p>\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("HTML-only message rejected: %v", err)
	}
	if !strings.Contains(msg.BodyHTML, "<p>only html</p>") {
		t.Errorf("BodyHTML = %q", msg.BodyHTML)
	}
	if !strings.Contains(msg.BodyText, "only html") {
		t.Errorf("BodyText should be derived from the HTML: %q", msg.BodyText)
	}
	if strings.Contains(msg.BodyText, "<p>") {
		t.Errorf("derived BodyText leaked markup: %q", msg.BodyText)
	}
}

func TestParseMIMEToMessage_MultipartHTMLOnly_DerivesText(t *testing.T) {
	boundary := "BOUNDARY"
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: Multi\r\n" +
			"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n" +
			"\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"\r\n" +
			"<h1>Alert</h1><p>Disk is full</p>\r\n" +
			"--" + boundary + "--\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(msg.BodyHTML, "<h1>Alert</h1>") {
		t.Errorf("BodyHTML = %q", msg.BodyHTML)
	}
	if !strings.Contains(msg.BodyText, "Alert") || !strings.Contains(msg.BodyText, "Disk is full") {
		t.Errorf("derived BodyText = %q", msg.BodyText)
	}
}

func TestParseMIMEToMessage_MultipartNoTextNoHTML_Rejected(t *testing.T) {
	boundary := "BOUNDARY"
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: Multi\r\n" +
			"Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n" +
			"\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: application/octet-stream\r\n" +
			"\r\n" +
			"binarybytes\r\n" +
			"--" + boundary + "--\r\n")
	_, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err == nil {
		t.Error("message with no text or html part accepted; expected rejection")
	}
}

func TestParseMIMEToMessage_RFC2047EncodedSubject(t *testing.T) {
	// Base64-encoded "café" subject.
	data := []byte("From: a@example.com\r\nSubject: =?UTF-8?B?Y2Fmw6k=?=\r\n\r\nbody\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if msg.Subject != "café" {
		t.Errorf("Subject = %q, want %q (RFC 2047 decoded)", msg.Subject, "café")
	}
}

func TestParseMIMEToMessage_QuotedPrintableSinglePartHTML(t *testing.T) {
	// "café =" quoted-printable encoded, with a soft line break splitting
	// the word "café" mid-content.
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: QP\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: quoted-printable\r\n" +
			"\r\n" +
			"<p>caf=\r\n=C3=A9 =3D equals</p>\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(msg.BodyHTML, "<p>café = equals</p>") {
		t.Errorf("BodyHTML not quoted-printable decoded: %q", msg.BodyHTML)
	}
	if strings.Contains(msg.BodyHTML, "=C3") || strings.Contains(msg.BodyHTML, "=3D") {
		t.Errorf("BodyHTML leaked raw quoted-printable encoding: %q", msg.BodyHTML)
	}
}

func TestParseMIMEToMessage_QuotedPrintableMultipart(t *testing.T) {
	// Matches listmonk's actual output shape: multipart/alternative with
	// both parts quoted-printable encoded.
	boundary := "BOUNDARY"
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: Multi QP\r\n" +
			"Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\r\n" +
			"\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: quoted-printable\r\n" +
			"\r\n" +
			"plain caf=C3=A9\r\n" +
			"--" + boundary + "\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: quoted-printable\r\n" +
			"\r\n" +
			"<p>html caf=C3=A9</p>\r\n" +
			"--" + boundary + "--\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(msg.BodyText, "plain café") {
		t.Errorf("BodyText not quoted-printable decoded: %q", msg.BodyText)
	}
	if !strings.Contains(msg.BodyHTML, "<p>html café</p>") {
		t.Errorf("BodyHTML not quoted-printable decoded: %q", msg.BodyHTML)
	}
	if strings.Contains(msg.BodyText, "=C3") || strings.Contains(msg.BodyHTML, "=C3") {
		t.Errorf("raw quoted-printable leaked through: text=%q html=%q", msg.BodyText, msg.BodyHTML)
	}
}

func TestParseMIMEToMessage_Base64SinglePart(t *testing.T) {
	// base64 of "<p>base64 café</p>"
	encoded := base64.StdEncoding.EncodeToString([]byte("<p>base64 café</p>"))
	data := []byte(
		"From: a@example.com\r\n" +
			"Subject: B64\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: base64\r\n" +
			"\r\n" +
			encoded + "\r\n")
	msg, err := parseMIMEToMessage(data, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(msg.BodyHTML, "<p>base64 café</p>") {
		t.Errorf("BodyHTML not base64 decoded: %q", msg.BodyHTML)
	}
	if strings.Contains(msg.BodyHTML, encoded) {
		t.Errorf("BodyHTML leaked raw base64: %q", msg.BodyHTML)
	}
}

func TestParseMIMEToMessage_SevenBitAndAbsentEncodingUnchanged(t *testing.T) {
	// 7bit and an absent Content-Transfer-Encoding must decode identically
	// (no wrapping applied).
	data7bit := []byte(
		"From: a@example.com\r\n" +
			"Subject: Plain\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: 7bit\r\n" +
			"\r\n" +
			"plain ascii body\r\n")
	msg7bit, err := parseMIMEToMessage(data7bit, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse (7bit): %v", err)
	}

	dataAbsent := []byte(
		"From: a@example.com\r\n" +
			"Subject: Plain\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n" +
			"\r\n" +
			"plain ascii body\r\n")
	msgAbsent, err := parseMIMEToMessage(dataAbsent, "a@example.com", []string{"r@example.com"}, nil)
	if err != nil {
		t.Fatalf("parse (absent): %v", err)
	}

	if msg7bit.BodyText != msgAbsent.BodyText {
		t.Errorf("7bit and absent-encoding bodies differ: %q vs %q", msg7bit.BodyText, msgAbsent.BodyText)
	}
	if !strings.Contains(msg7bit.BodyText, "plain ascii body") {
		t.Errorf("BodyText = %q", msg7bit.BodyText)
	}
}

// --- Allowlist matching tests ---

func TestMatchesAllowlist(t *testing.T) {
	tests := []struct {
		addr      string
		allowlist []string
		want      bool
	}{
		{"a@example.com", []string{"a@example.com"}, true},
		{"a@example.com", []string{"b@example.com"}, false},
		{"a@example.com", []string{"*@example.com"}, true},
		{"a@example.com", []string{"*@other.com"}, false},
		{"a@example.com", []string{"*"}, true},
		{"a@example.com", []string{"*@other.com", "*@example.com"}, true},
		// Domains match in any letter case.
		{"a@Example.COM", []string{"*@example.com"}, true},
		{"a@example.com", []string{"*@Example.COM"}, true},
		{"a@Example.COM", []string{"a@example.com"}, true},
		{"a@example.com", []string{"a@Example.COM"}, true},
		{"a@Other.com", []string{"*@example.com", "a@example.com"}, false},
		{"a@sub.Example.com", []string{"*@example.com"}, false},
		// Local parts match exactly.
		{"A@example.com", []string{"a@example.com"}, false},
		{"a@example.com", []string{"A@Example.com"}, false},
		// Letters that only fold to ASCII are a different domain.
		{"a@\u017fub.example.com", []string{"*@sub.example.com"}, false},
		{"a", []string{"a@example.com", "*@example.com"}, false},
	}
	for _, tt := range tests {
		got := matchesAllowlist(tt.addr, tt.allowlist)
		if got != tt.want {
			t.Errorf("matchesAllowlist(%q, %v) = %v, want %v", tt.addr, tt.allowlist, got, tt.want)
		}
	}
}

// --- Helpers ---

func expectMultiline(t *testing.T, tp *textproto.Conn, wantCode int) {
	t.Helper()
	// Read continuation lines until the final one.
	for {
		line, err := tp.ReadLine()
		if err != nil {
			t.Fatalf("read multiline: %v", err)
		}
		if len(line) < 4 {
			t.Fatalf("malformed reply: %q", line)
		}
		var code int
		_, _ = fmt.Sscanf(line[:3], "%d", &code)
		if code != wantCode {
			t.Fatalf("got code %d, want %d (line %q)", code, wantCode, line)
		}
		if line[3] == ' ' {
			return // final line of multiline reply
		}
		// line[3] == '-' means more lines follow.
	}
}

func waitForSend(t *testing.T, mt *mockTransport, count int, deadline time.Duration) {
	t.Helper()
	start := time.Now()
	for time.Since(start) < deadline {
		if len(mt.Sent()) >= count {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("transport.Send not called within %v (got %d, want %d)", deadline, len(mt.Sent()), count)
}

// writeSelfSignedCert generates a self-signed certificate at test time
// and writes it to two temp files. Used by tests that need STARTTLS
// without requiring on-disk test fixtures.
func writeSelfSignedCert(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "posthorn-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	cf, _ := os.Create(certPath)
	_ = pem.Encode(cf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = cf.Close()
	kf, _ := os.Create(keyPath)
	_ = pem.Encode(kf, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	_ = kf.Close()
	return certPath, keyPath
}

// Ensure the TLS package is used so the import isn't dead in builds
// where only some tests run.
var _ = tls.VersionTLS12

// --- AuthNone (internal-network deployment) ---

// TestListenerConfig_AuthNone_NoTLS_Valid pins the canonical internal-only
// deployment shape: AuthNone + RequireTLS=false + sender allowlist is
// sufficient. No cert/key or smtp_users required.
func TestListenerConfig_AuthNone_NoTLS_Valid(t *testing.T) {
	c := ListenerConfig{
		Listen:                  ":2525",
		AllowedSenders:          []string{"*@example.com"},
		AuthRequired:            AuthNone,
		MaxRecipientsPerSession: 5,
		Transport:               config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err != nil {
		t.Errorf("AuthNone+RequireTLS=false should validate, got: %v", err)
	}
}

// TestListenerConfig_AuthNone_RequireTLS_StillNeedsCert keeps the
// existing TLS gate intact when the operator explicitly opts into TLS
// even without auth.
func TestListenerConfig_AuthNone_RequireTLS_StillNeedsCert(t *testing.T) {
	c := ListenerConfig{
		Listen:         ":2525",
		AllowedSenders: []string{"*@example.com"},
		AuthRequired:   AuthNone,
		RequireTLS:     true,
		Transport:      config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "tls_cert") {
		t.Errorf("AuthNone+RequireTLS=true should still require cert; got: %v", err)
	}
}

// TestListenerConfig_AuthRequired_UnknownValue_HintsAtNone confirms the
// error string surfaces the new `"none"` option so operators landing on
// it have somewhere to look.
func TestListenerConfig_AuthRequired_UnknownValue_HintsAtNone(t *testing.T) {
	c := ListenerConfig{
		Listen:         ":2525",
		AllowedSenders: []string{"*@example.com"},
		AuthRequired:   AuthMode("nonsense"),
		Transport:      config.TransportConfig{Type: "postmark", Settings: map[string]any{"api_key": "k"}},
	}
	err := c.Validate()
	if err == nil {
		t.Fatal("expected validate error for nonsense auth_required")
	}
	if !strings.Contains(err.Error(), `"none"`) {
		t.Errorf("validate error should mention \"none\" as a valid option; got: %v", err)
	}
}

// TestSMTP_AuthNone_HappyPath_DeliversMessage exercises the wire flow
// for an internal-network deployment: client connects, no AUTH needed,
// MAIL/RCPT/DATA flows directly. The sender allowlist is the only
// ingress gate.
func TestSMTP_AuthNone_HappyPath_DeliversMessage(t *testing.T) {
	cfg := baseTestConfig()
	cfg.AuthRequired = AuthNone
	cfg.RequireTLS = false
	cfg.SMTPUsers = nil // not needed in AuthNone mode
	f := startListener(t, cfg)
	tp := f.dial()

	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)

	// No AUTH command — go straight to MAIL.
	_ = tp.PrintfLine("MAIL FROM:<svc@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<dest@yourdomain.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)
	dataBody := "From: svc@example.com\r\n" +
		"Subject: Internal relay test\r\n" +
		"\r\n" +
		"Body.\r\n"
	_ = tp.PrintfLine("%s.", dataBody)
	expect(t, tp, 250)
	_ = tp.PrintfLine("QUIT")
	expect(t, tp, 221)

	waitForSend(t, f.mt, 1, 500*time.Millisecond)
	if got := len(f.mt.Sent()); got != 1 {
		t.Errorf("transport.Send calls = %d, want 1 (AuthNone happy path)", got)
	}
}

// TestSMTP_RecorderWired asserts the SMTP ingress records metrics when a
// recorder is provided (#57): before the fix, cmd/posthorn passed nil and
// posthorn_submissions_sent_total{endpoint="smtp_listener"} never emitted.
func TestSMTP_RecorderWired(t *testing.T) {
	reg := metrics.New()
	f := startListener(t, baseTestConfig(), metrics.NewRecorder(reg))
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<noreply@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<alice@somewhere.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)
	_ = tp.PrintfLine("Subject: Hi\r\n\r\nBody.\r\n.")
	expectCode(t, tp)
	waitForSend(t, f.mt, 1, 2*time.Second)

	scrape := httptest.NewRecorder()
	reg.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
	if want := `posthorn_submissions_sent_total{endpoint="smtp_listener",transport="postmark"} 1`; !strings.Contains(scrape.Body.String(), want) {
		t.Errorf("missing %q in metrics:\n%s", want, scrape.Body.String())
	}
}

// --- FR19-22 retry policy on the SMTP path (issue #59) ---

// smtpDataFlow drives EHLO/AUTH/MAIL/RCPT/DATA against the fixture and
// returns the response code to the end-of-DATA dot.
func smtpDataFlow(t *testing.T, f *smtpFixture) int {
	t.Helper()
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<noreply@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<alice@somewhere.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)
	_ = tp.PrintfLine("Subject: Hello\r\n\r\nBody.\r\n.")
	code, _ := expectCode(t, tp)
	return code
}

func TestSMTP_TransientUpstream_RetriesOnce_Succeeds(t *testing.T) {
	// One transient failure then success must yield 250 with two Send
	// calls — the same FR19 retry the HTTP path applies. Before #59
	// the SMTP path returned an immediate 451 here.
	oldDelay := transport.TransientRetryDelay
	transport.TransientRetryDelay = time.Millisecond
	t.Cleanup(func() { transport.TransientRetryDelay = oldDelay })

	f := startListener(t, baseTestConfig())
	f.mt.errQueue = []error{
		&transport.TransportError{Class: transport.ErrTransient, Status: 503, Message: "blip"},
	}
	if code := smtpDataFlow(t, f); code != 250 {
		t.Fatalf("DATA response = %d, want 250 after transient retry", code)
	}
	waitForSend(t, f.mt, 2, 500*time.Millisecond)
	if got := len(f.mt.Sent()); got != 2 {
		t.Errorf("Send calls = %d, want 2 (original + one retry)", got)
	}
}

func TestSMTP_TerminalUpstream_NoRetry_451(t *testing.T) {
	// Terminal errors don't retry (FR21): one Send call, 451 to the
	// client.
	f := startListener(t, baseTestConfig())
	f.mt.errQueue = []error{
		&transport.TransportError{Class: transport.ErrTerminal, Status: 422, Message: "bad payload"},
	}
	if code := smtpDataFlow(t, f); code != 451 {
		t.Fatalf("DATA response = %d, want 451 on terminal upstream error", code)
	}
	if got := len(f.mt.Sent()); got != 1 {
		t.Errorf("Send calls = %d, want 1 (no retry on terminal)", got)
	}
}

// --- #50: AUTH brute-force lockout + connection caps ---

func TestSMTP_AuthBruteForce_LockedOutAfterBudget(t *testing.T) {
	// Shrink the budget so the test doesn't need 10 failures. Each
	// failed AUTH consumes one token; the attempt that finds the
	// bucket empty gets 421 and the session closes.
	oldBudget := authFailureBudget
	authFailureBudget = 2
	t.Cleanup(func() { authFailureBudget = oldBudget })

	f := startListener(t, baseTestConfig())
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)

	// Failures 1 and 2 consume the budget and get the normal 535.
	for i := 0; i < 2; i++ {
		_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "wrong"))
		code, _ := expectCode(t, tp)
		if code != 535 {
			t.Fatalf("failure %d: code = %d, want 535", i+1, code)
		}
	}
	// Failure 3 finds the bucket empty: 421 and the connection closes.
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "wrong"))
	code, _ := expectCode(t, tp)
	if code != 421 {
		t.Fatalf("post-budget failure: code = %d, want 421", code)
	}
	if _, err := tp.ReadLine(); err == nil {
		t.Error("connection should be closed after the 421 lockout")
	}
}

func TestSMTP_AuthBruteForce_MalformedCredsCountToo(t *testing.T) {
	// Malformed base64 counts against the same budget as wrong
	// passwords — scanners produce both shapes.
	oldBudget := authFailureBudget
	authFailureBudget = 1
	t.Cleanup(func() { authFailureBudget = oldBudget })

	f := startListener(t, baseTestConfig())
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)

	_ = tp.PrintfLine("AUTH PLAIN not-base64!!!")
	if code, _ := expectCode(t, tp); code != 535 {
		t.Fatalf("first malformed AUTH: code = %d, want 535", code)
	}
	_ = tp.PrintfLine("AUTH PLAIN not-base64!!!")
	if code, _ := expectCode(t, tp); code != 421 {
		t.Fatalf("second malformed AUTH: code = %d, want 421 lockout", code)
	}
}

func TestSMTP_AuthSuccess_DoesNotConsumeBudget(t *testing.T) {
	oldBudget := authFailureBudget
	authFailureBudget = 1
	t.Cleanup(func() { authFailureBudget = oldBudget })

	f := startListener(t, baseTestConfig())
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)

	// Repeated successful auths never trip the limiter.
	for i := 0; i < 3; i++ {
		_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
		if code, _ := expectCode(t, tp); code != 235 {
			t.Fatalf("successful auth %d: code = %d, want 235", i+1, code)
		}
	}
}

func TestSMTP_PerIPConnectionCap_421(t *testing.T) {
	cfg := baseTestConfig()
	cfg.MaxConnectionsPerIP = 1
	f := startListener(t, cfg)

	// First connection holds its slot.
	_ = f.dial()

	// Second connection from the same IP must get 421 and close.
	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	tp := textproto.NewConn(conn)
	code, msg, err := tp.ReadResponse(0)
	if err != nil {
		if er, ok := err.(*textproto.Error); ok {
			code, msg = er.Code, er.Msg
		} else {
			t.Fatalf("read banner: %v", err)
		}
	}
	if code != 421 {
		t.Fatalf("second connection banner = %d %q, want 421", code, msg)
	}
}

func TestSMTP_GlobalConnectionCap_421(t *testing.T) {
	cfg := baseTestConfig()
	cfg.MaxConnections = 1
	cfg.MaxConnectionsPerIP = 10 // ensure the global cap trips first
	f := startListener(t, cfg)

	_ = f.dial()

	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	tp := textproto.NewConn(conn)
	code, _, err := tp.ReadResponse(0)
	if err != nil {
		if er, ok := err.(*textproto.Error); ok {
			code = er.Code
		} else {
			t.Fatalf("read banner: %v", err)
		}
	}
	if code != 421 {
		t.Fatalf("over-cap connection banner = %d, want 421", code)
	}
}

func TestSMTP_ConnectionSlot_ReleasedOnClose(t *testing.T) {
	cfg := baseTestConfig()
	cfg.MaxConnectionsPerIP = 1
	f := startListener(t, cfg)

	tp1 := f.dial()
	_ = tp1.PrintfLine("QUIT")
	expect(t, tp1, 221)

	// The slot frees once the session goroutine exits; poll briefly.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		f.listener.connMu.Lock()
		active := f.listener.activeConns
		f.listener.connMu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("connection slot not released after QUIT")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A new connection now succeeds.
	tp2 := f.dial()
	_ = tp2.PrintfLine("NOOP")
	expect(t, tp2, 250)
}

// TestSMTP_AuthNone_SenderAllowlist_StillEnforced confirms the open-relay
// prevention layer survives even when auth is disabled. AllowedSenders
// is the only thing standing between the listener and a true open relay
// in this mode, so the test is load-bearing.
func TestSMTP_AuthNone_SenderAllowlist_StillEnforced(t *testing.T) {
	cfg := baseTestConfig()
	cfg.AuthRequired = AuthNone
	cfg.RequireTLS = false
	cfg.SMTPUsers = nil
	cfg.AllowedSenders = []string{"*@example.com"} // not "*@evil.com"
	f := startListener(t, cfg)
	tp := f.dial()

	_ = tp.PrintfLine("EHLO c")
	expectMultiline(t, tp, 250)

	_ = tp.PrintfLine("MAIL FROM:<intruder@evil.com>")
	code, _ := expectCode(t, tp)
	if code != 550 {
		t.Errorf("AuthNone with disallowed sender got %d, want 550 (allowlist still enforced)", code)
	}
}

// TestSMTP_NamedListener_MetricsLabel covers FR95 (Story 19.2): a named
// listener records under its own name on every outcome, and an unnamed
// one keeps the label single-listener deployments have always had. The
// failed case is here because that call site kept the fixed label after
// the others had moved to the name.
func TestSMTP_NamedListener_MetricsLabel(t *testing.T) {
	for _, tc := range []struct{ name, wantLabel string }{
		{"tenant-a", "tenant-a"},
		{"", config.DefaultSMTPListenerName},
	} {
		t.Run("sent/name="+tc.name, func(t *testing.T) {
			reg := metrics.New()
			cfg := baseTestConfig()
			cfg.Name = tc.name
			f := startListener(t, cfg, metrics.NewRecorder(reg))
			if code := smtpDataFlow(t, f); code != 250 {
				t.Fatalf("DATA response = %d, want 250", code)
			}
			want := `posthorn_submissions_sent_total{endpoint="` + tc.wantLabel + `",transport="postmark"} 1`
			if got := scrapeMetrics(reg); !strings.Contains(got, want) {
				t.Errorf("missing %q in metrics:\n%s", want, got)
			}
		})
		t.Run("failed/name="+tc.name, func(t *testing.T) {
			reg := metrics.New()
			cfg := baseTestConfig()
			cfg.Name = tc.name
			f := startListener(t, cfg, metrics.NewRecorder(reg))
			f.mt.errQueue = []error{
				&transport.TransportError{Class: transport.ErrTerminal, Status: 422, Message: "bad payload"},
			}
			if code := smtpDataFlow(t, f); code != 451 {
				t.Fatalf("DATA response = %d, want 451", code)
			}
			want := `posthorn_submissions_failed_total{endpoint="` + tc.wantLabel + `",transport="postmark",error_class="terminal"} 1`
			if got := scrapeMetrics(reg); !strings.Contains(got, want) {
				t.Errorf("missing %q in metrics:\n%s", want, got)
			}
		})
	}
}

func scrapeMetrics(reg *metrics.Registry) string {
	scrape := httptest.NewRecorder()
	reg.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
	return scrape.Body.String()
}

// TestListener_Name covers the ingress name used in startup and
// shutdown errors: several listeners must be told apart there too.
func TestListener_Name(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"", "smtp"},
		{"tenant-a", `smtp "tenant-a"`},
	} {
		cfg := baseTestConfig()
		cfg.Name = tc.name
		l, err := New(cfg, &mockTransport{}, 1<<20, nil, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if got := l.Name(); got != tc.want {
			t.Errorf("Name() with name %q = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestListener_StopBeforeStartBinds covers the shutdown race a signal
// right after startup can hit: Stop finds no socket to close, and Start
// must not then bind and sit in Accept with nothing left to wake it.
func TestListener_StopBeforeStartBinds(t *testing.T) {
	l, err := New(baseTestConfig(), &mockTransport{}, 1<<20, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := l.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Start(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Start after Stop = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start blocked after Stop had already run")
	}
	if l.Addr() != nil {
		t.Errorf("Addr() = %v after a refused start, want nil", l.Addr())
	}
}

// --- Block F, Story 20.1: passthrough headers at the ingress (FR97, FR98) ---

func TestParseMIMEToMessage_PassthroughHeaders(t *testing.T) {
	data := []byte("From: a@example.com\r\n" +
		"Subject: News\r\n" +
		"List-Unsubscribe: <https://lists.example/u/abc>, <mailto:u@lists.example>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"List-Id: Weekly <weekly.lists.example>\r\n" +
		"X-Team: infra\r\n" +
		"Bcc: victim@example.net\r\n" +
		"\r\nbody\r\n")
	rcpt := []string{"r@example.com"}
	parse := func(t *testing.T, data []byte, names ...string) (transport.Message, error) {
		t.Helper()
		canon, err := transport.PassthroughNames(names)
		if err != nil {
			t.Fatalf("PassthroughNames(%v): %v", names, err)
		}
		return parseMIMEToMessage(data, "a@example.com", rcpt, canon)
	}

	t.Run("configured names copied in configuration order, as received", func(t *testing.T) {
		msg, err := parse(t, data, "List-Unsubscribe-Post", "list-unsubscribe")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		want := []transport.Header{
			{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"},
			{Name: "List-Unsubscribe", Value: "<https://lists.example/u/abc>, <mailto:u@lists.example>"},
		}
		if len(msg.Headers) != len(want) {
			t.Fatalf("Headers = %+v, want %+v", msg.Headers, want)
		}
		for i := range want {
			if msg.Headers[i] != want[i] {
				t.Errorf("Headers[%d] = %+v, want %+v", i, msg.Headers[i], want[i])
			}
		}
		if len(msg.To) != 1 || msg.To[0] != "r@example.com" {
			t.Errorf("recipients must stay envelope-only, got %v", msg.To)
		}
		if err := transport.ValidateHeaders(msg.Headers); err != nil {
			t.Errorf("what the ingress produces must be what transports accept: %v", err)
		}
	})
	t.Run("nothing configured, nothing copied", func(t *testing.T) {
		msg, err := parse(t, data)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if msg.Headers != nil {
			t.Errorf("Headers should be nil, got %+v", msg.Headers)
		}
	})
	t.Run("a folded value is carried unfolded", func(t *testing.T) {
		folded := []byte("From: a@example.com\r\nSubject: x\r\n" +
			"List-Unsubscribe: <https://lists.example/u/abc>,\r\n\t<mailto:u@lists.example>\r\n" +
			"\r\nbody\r\n")
		msg, err := parse(t, folded, "List-Unsubscribe")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(msg.Headers) != 1 || msg.Headers[0].Value != "<https://lists.example/u/abc>, <mailto:u@lists.example>" {
			t.Errorf("Headers = %+v", msg.Headers)
		}
	})
	t.Run("a repeated header is carried once, first occurrence", func(t *testing.T) {
		// RFC 2369, RFC 2919, and RFC 8058 allow one of each. Carrying
		// both would leave each transport to invent its own merge.
		twice := []byte("From: a@example.com\r\nSubject: x\r\n" +
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
			"List-Id: one <a.example>\r\nList-Id: two <b.example>\r\n" +
			"\r\nbody\r\n")
		msg, err := parse(t, twice, "List-Unsubscribe-Post", "List-Id")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		want := []transport.Header{
			{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"},
			{Name: "List-Id", Value: "one <a.example>"},
		}
		if len(msg.Headers) != 2 || msg.Headers[0] != want[0] || msg.Headers[1] != want[1] {
			t.Errorf("Headers = %+v, want %+v", msg.Headers, want)
		}
	})
	t.Run("an empty header is not carried", func(t *testing.T) {
		empty := []byte("From: a@example.com\r\nSubject: x\r\nList-Unsubscribe:\r\nList-Id: one <a.example>\r\n\r\nbody\r\n")
		msg, err := parse(t, empty, "List-Unsubscribe", "List-Id")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(msg.Headers) != 1 || msg.Headers[0].Name != "List-Id" {
			t.Errorf("Headers = %+v, want only List-Id", msg.Headers)
		}
	})
	for name, value := range map[string]string{
		"CR":               "a\rBcc: victim@example.net",
		"NUL":              "a\x00b",
		"8-bit byte":       "caf\xe9 <list.example>",
		"DEL":              "a\x7fb",
		"longer than line": "<https://lists.example/" + strings.Repeat("a", 1000) + ">",
	} {
		t.Run(name+" in a value fails the message", func(t *testing.T) {
			bad := []byte("From: a@example.com\r\nSubject: x\r\nList-Id: " + value + "\r\n\r\nbody\r\n")
			_, err := parse(t, bad, "List-Id")
			if !errors.Is(err, errPassthroughValue) {
				t.Fatalf("want errPassthroughValue, got %v", err)
			}
			if strings.Contains(err.Error(), "victim") || strings.Contains(err.Error(), "lists.example") {
				t.Errorf("the error is logged, so it must not carry the value: %v", err)
			}
		})
	}
	t.Run("a bad value in a header that is not configured is ignored", func(t *testing.T) {
		bad := []byte("From: a@example.com\r\nSubject: x\r\nList-Id: a\x00b\r\n\r\nbody\r\n")
		msg, err := parse(t, bad, "List-Unsubscribe")
		if err != nil || msg.Headers != nil {
			t.Errorf("msg.Headers = %+v, err = %v", msg.Headers, err)
		}
	})
}

// TestListener_PassthroughNamesChecked: a listener built without going
// through the config package must still refuse names off the allowlist
// (FR97; To/Cc/Bcc are the NFR22 case) instead of carrying nothing.
func TestListener_PassthroughNamesChecked(t *testing.T) {
	for _, names := range [][]string{{"Bcc"}, {"X-Team"}, {"List-Id", "list-id"}, {"List-Unsubscribe", "To"}} {
		cfg := baseTestConfig()
		cfg.PassthroughHeaders = names
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "passthrough_headers") {
			t.Errorf("Validate(%v) = %v, want a passthrough_headers error", names, err)
		}
		if _, err := New(cfg, &mockTransport{}, 1<<20, nil, nil); err == nil || !strings.Contains(err.Error(), "passthrough_headers") {
			t.Errorf("New(%v) = %v, want a passthrough_headers error", names, err)
		}
	}
	cfg := baseTestConfig()
	cfg.PassthroughHeaders = []string{" list-unsubscribe ", "LIST-ID"}
	l, err := New(cfg, &mockTransport{}, 1<<20, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(l.passthrough) != 2 || l.passthrough[0] != "List-Unsubscribe" || l.passthrough[1] != "List-Id" {
		t.Errorf("passthrough = %v, want canonical names", l.passthrough)
	}
}

// syncBuffer is a goroutine-safe log sink: the session goroutine writes,
// the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// sendWithHeaderLines drives one transaction whose DATA carries the
// given extra header lines, and returns the reply to the end of DATA.
func sendWithHeaderLines(t *testing.T, f *smtpFixture, headerLines string) int {
	t.Helper()
	tp := f.dial()
	_ = tp.PrintfLine("EHLO client.test")
	expectMultiline(t, tp, 250)
	_ = tp.PrintfLine("AUTH PLAIN %s", authPlainCreds("user", "pass"))
	expect(t, tp, 235)
	_ = tp.PrintfLine("MAIL FROM:<noreply@example.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("RCPT TO:<alice@somewhere.com>")
	expect(t, tp, 250)
	_ = tp.PrintfLine("DATA")
	expect(t, tp, 354)
	_ = tp.PrintfLine("%s", "Subject: Hi\r\n"+headerLines+"\r\n\r\nBody.\r\n.")
	code, _ := expectCode(t, tp)
	_ = tp.PrintfLine("QUIT")
	return code
}

func TestSMTP_PassthroughHeaders_ReachTransportOr554(t *testing.T) {
	cfg := baseTestConfig()
	cfg.PassthroughHeaders = []string{"List-Unsubscribe"}
	logs := &syncBuffer{}
	f := startListenerLogged(t, cfg, slog.New(slog.NewJSONHandler(logs, nil)))

	if code := sendWithHeaderLines(t, f, "List-Unsubscribe: <mailto:u@example.com>"); code != 250 {
		t.Fatalf("clean header: reply %d, want 250", code)
	}
	waitForSend(t, f.mt, 1, 2*time.Second)
	got := f.mt.Sent()[0].Headers
	if len(got) != 1 || got[0].Name != "List-Unsubscribe" || got[0].Value != "<mailto:u@example.com>" {
		t.Errorf("transport received Headers = %+v", got)
	}
	if strings.Contains(logs.String(), "smtp_passthrough_header_rejected") {
		t.Errorf("a clean header was logged as rejected:\n%s", logs.String())
	}

	if code := sendWithHeaderLines(t, f, "List-Unsubscribe: <mailto:u@example.com>\rBcc: victim@example.net"); code != 554 {
		t.Errorf("CR in passthrough value: reply %d, want 554", code)
	}
	if n := len(f.mt.Sent()); n != 1 {
		t.Errorf("rejected message must not reach the transport; sent = %d", n)
	}
	// FR98: the rejection is logged, naming the header and not its value.
	out := logs.String()
	if !strings.Contains(out, "smtp_passthrough_header_rejected") || !strings.Contains(out, "List-Unsubscribe") {
		t.Errorf("554 was not logged with the header name:\n%s", out)
	}
	if strings.Contains(out, "victim@example.net") {
		t.Errorf("the rejected value was logged:\n%s", out)
	}
}
