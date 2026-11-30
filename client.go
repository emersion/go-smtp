// Copyright 2010 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package smtp

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
)

// A Client represents a client connection to an SMTP server.
type Client struct {
	// keep a reference to the connection so it can be used to create a TLS
	// connection later
	conn       net.Conn
	text       *textproto.Conn
	serverName string
	lmtp       bool

	// Serialize teardown so Abort's deadline enforcer stays active until a
	// concurrent Close has finished closing the transport.
	closeMu sync.Mutex

	ext        map[string]string // supported extensions
	localName  string            // the name to use in HELO/EHLO/LHLO
	didGreet   bool              // whether we've received greeting from server
	greetError error             // the error from the greeting
	didHello   bool              // whether we've said HELO/EHLO/LHLO
	helloError error             // the error from the hello
	rcpts      []string          // recipients accumulated for the current transaction

	quitMode quitMode // once QUIT is unsafe, it stays unsafe
	dataOpen bool     // DATA stream not closed yet, so QUIT would land in the message

	// sent counts the bytes the connection has accepted, so a failed DATA
	// close can tell whether any of the terminating "." left.
	sent int64

	// Time to wait for command responses (this includes 3xx reply to DATA).
	CommandTimeout time.Duration
	// Time to wait for responses after final dot.
	SubmissionTimeout time.Duration
	// Time allowed for Quit, including an unread greeting, the QUIT reply,
	// and connection cleanup. Zero or negative uses CommandTimeout capped
	// at 10s.
	QuitTimeout time.Duration

	// Logger for all network activity.
	DebugWriter io.Writer
}

type quitMode uint8

const (
	quitSendCommand quitMode = iota
	quitSendAlert            // SMTP is ending but the TLS write side may still work
	quitAbort                // the wire or protocol state is broken
)

// 30 seconds was chosen as it's the same duration as http.DefaultTransport's
// timeout.
var defaultDialer = net.Dialer{Timeout: 30 * time.Second}

// Dial returns a new Client connected to an SMTP server at addr. The addr must
// include a port, as in "mail.example.com:smtp".
//
// This function returns a plaintext connection. To enable TLS, use
// DialStartTLS.
func Dial(addr string) (*Client, error) {
	conn, err := defaultDialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	client := NewClient(conn)
	client.serverName, _, _ = net.SplitHostPort(addr)
	return client, nil
}

// DialTLS returns a new Client connected to an SMTP server via TLS at addr.
// The addr must include a port, as in "mail.example.com:smtps".
//
// A nil tlsConfig is equivalent to a zero tls.Config.
func DialTLS(addr string, tlsConfig *tls.Config) (*Client, error) {
	tlsDialer := tls.Dialer{
		NetDialer: &defaultDialer,
		Config:    tlsConfig,
	}
	conn, err := tlsDialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	client := NewClient(conn)
	client.serverName, _, _ = net.SplitHostPort(addr)
	return client, nil
}

// DialStartTLS returns a new Client connected to an SMTP server via STARTTLS
// at addr. The addr must include a port, as in "mail.example.com:smtp".
//
// A nil tlsConfig is equivalent to a zero tls.Config.
func DialStartTLS(addr string, tlsConfig *tls.Config) (*Client, error) {
	c, err := Dial(addr)
	if err != nil {
		return nil, err
	}
	if err := initStartTLS(c, tlsConfig); err != nil {
		c.endAfterSetupError(err)
		return nil, err
	}
	return c, nil
}

// NewClient returns a new Client using an existing connection and host as a
// server name to be used when authenticating.
func NewClient(conn net.Conn) *Client {
	c := &Client{
		localName: "localhost",
		// As recommended by RFC 5321. For DATA command reply (3xx one) RFC
		// recommends a slightly shorter timeout but we do not bother
		// differentiating these.
		CommandTimeout: 5 * time.Minute,
		// 10 minutes + 2 minute buffer in case the server is doing transparent
		// forwarding and also follows recommended timeouts.
		SubmissionTimeout: 12 * time.Minute,
	}

	c.setConn(conn)

	return c
}

// NewClientStartTLS creates a new Client and performs a STARTTLS command.
func NewClientStartTLS(conn net.Conn, tlsConfig *tls.Config) (*Client, error) {
	c := NewClient(conn)
	if err := initStartTLS(c, tlsConfig); err != nil {
		c.endAfterSetupError(err)
		return nil, err
	}
	return c, nil
}

// NewClientStartTLSWithName creates a new Client with a custom local hostname
// and performs a STARTTLS command. The localName parameter sets the hostname
// used in EHLO/HELO commands instead of the default "localhost".
func NewClientStartTLSWithName(conn net.Conn, tlsConfig *tls.Config, localName string) (*Client, error) {
	c := NewClient(conn)
	if err := c.SetLocalName(localName); err != nil {
		c.Close()
		return nil, err
	}
	if err := initStartTLS(c, tlsConfig); err != nil {
		c.endAfterSetupError(err)
		return nil, err
	}
	return c, nil
}

// ErrSTARTTLSUnsupported is returned by the STARTTLS constructors when the
// server's EHLO reply does not offer STARTTLS.
var ErrSTARTTLSUnsupported = errors.New("smtp: server doesn't support STARTTLS")

// ErrDataNotTerminated matches (errors.Is) an error from closing or flushing
// a DATA command when none of the terminating "." reached the connection.
// The server cannot have accepted the message, so it is safe to send again.
// Any other error from closing DATA may follow a terminator the server
// received.
var ErrDataNotTerminated = errors.New("smtp: DATA terminator not sent")

// dataNotTerminatedError keeps the underlying error's message and chain.
type dataNotTerminatedError struct{ err error }

func (e *dataNotTerminatedError) Error() string        { return e.err.Error() }
func (e *dataNotTerminatedError) Unwrap() error        { return e.err }
func (e *dataNotTerminatedError) Is(target error) bool { return target == ErrDataNotTerminated }

// defaultQuitTimeout caps Quit when QuitTimeout is not set explicitly and
// CommandTimeout is larger.
const defaultQuitTimeout = 10 * time.Second

// setupQuitTimeout bounds the cleanup QUIT sent when DialStartTLS or
// NewClientStartTLS* fails after receiving an SMTP reply. The connection is
// already established and at a command boundary, so a responsive peer answers
// within one round trip; a peer that ignores QUIT must not stall setup failure
// or plaintext fallback for the full 10s default Quit budget.
const setupQuitTimeout = time.Second

// canQuitAfterErrorCode reports whether code is a 4xx/5xx SMTP negative
// completion reply that leaves the server listening at a command boundary
// (any 4xx/5xx other than 421, which announces channel closure).
func canQuitAfterErrorCode(code int) bool {
	return code >= 400 && code < 600 && code != 421
}

// endAfterSetupError ends the session after a failed STARTTLS setup. While
// the server is still listening (STARTTLS not offered, or greeting, EHLO, or
// STARTTLS refused with a 4xx/5xx reply other than 421) it says QUIT, so the
// server does not log a dropped connection; otherwise it closes the connection.
func (c *Client) endAfterSetupError(err error) {
	var smtpErr *SMTPError
	if errors.Is(err, ErrSTARTTLSUnsupported) || (errors.As(err, &smtpErr) && canQuitAfterErrorCode(smtpErr.Code)) {
		if t := c.quitTimeout(); t <= 0 || t > setupQuitTimeout {
			c.QuitTimeout = setupQuitTimeout
		}
		c.Quit()
		return
	}
	c.abortClose()
}

func initStartTLS(c *Client, tlsConfig *tls.Config) error {
	started, err := c.startTLSIfOffered(tlsConfig)
	if err == nil && !started {
		return ErrSTARTTLSUnsupported
	}
	return err
}

// NewClientStartTLSIfOfferedWithName creates a client and greets the server
// using localName. When EHLO offers STARTTLS, it sends the STARTTLS command.
// When STARTTLS is absent, including after a fallback to HELO, it returns the
// greeted plaintext client on the original connection with started set to false.
// An error during setup closes the connection.
//
// A true started means the server accepted STARTTLS and the connection is
// wrapped in TLS. The handshake and certificate verification run on the next
// I/O. To complete them before using the session, call Hello(localName) and
// check its error. TLSConnectionState reports whether the handshake completed.
func NewClientStartTLSIfOfferedWithName(conn net.Conn, tlsConfig *tls.Config, localName string) (c *Client, started bool, err error) {
	c = NewClient(conn)
	if err := c.SetLocalName(localName); err != nil {
		c.Close()
		return nil, false, err
	}
	started, err = c.startTLSIfOffered(tlsConfig)
	if err != nil {
		c.endAfterSetupError(err)
		return nil, false, err
	}
	return c, started, nil
}

func (c *Client) startTLSIfOffered(tlsConfig *tls.Config) (bool, error) {
	if err := c.hello(); err != nil {
		return false, err
	}
	if ok, _ := c.Extension("STARTTLS"); !ok {
		return false, nil
	}
	if err := c.startTLS(tlsConfig); err != nil {
		return false, err
	}
	return true, nil
}

// NewClientLMTP returns a new LMTP Client (as defined in RFC 2033) using an
// existing connection and host as a server name to be used when authenticating.
func NewClientLMTP(conn net.Conn) *Client {
	c := NewClient(conn)
	c.lmtp = true
	return c
}

// sentCounter counts the bytes written to the connection. io.MultiWriter
// reports the connection's own count when its write fails.
type sentCounter struct {
	w io.Writer
	c *Client
}

func (s *sentCounter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.c.sent += int64(n)
	return n, err
}

// setConn sets the underlying network connection for the client.
func (c *Client) setConn(conn net.Conn) {
	c.conn = conn

	var r io.Reader = conn
	var w io.Writer = conn

	r = &lineLimitReader{
		R: conn,
		// Doubled maximum line length per RFC 5321 (Section 4.5.3.1.6)
		LineLimit: 2000,
	}

	r = io.TeeReader(r, clientDebugWriter{c})
	w = &sentCounter{w: io.MultiWriter(w, clientDebugWriter{c}), c: c}

	rwc := struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		Reader: r,
		Writer: w,
		Closer: conn,
	}
	c.text = textproto.NewConn(rwc)
}

// Close closes the connection.
func (c *Client) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	return c.text.Close()
}

// Abort closes the connection at once: it sends no QUIT, and over TLS it does
// not wait for the close_notify alert to be written. crypto/tls gives that
// alert up to 5 seconds, which Close spends in full on a peer that has
// stopped reading, and during which a command that is waiting for a reply on
// another goroutine stays blocked. Abort is for enforcing a deadline or a
// cancellation; Quit ends a session in good order.
//
// Unlike the other methods, Abort may be called while another goroutine is
// inside a command on c. That command then fails with a timeout or a
// closed-connection error. Abort must not run concurrently with the STARTTLS
// setup itself (the STARTTLS constructors), which replaces the connection.
// It is safe to call more than once and after Close or Quit.
func (c *Client) Abort() error {
	return c.abortClose()
}

func (c *Client) greet() error {
	return c.greetTimeout(c.CommandTimeout)
}

func (c *Client) greetTimeout(timeout time.Duration) error {
	if c.didGreet {
		return c.greetError
	}

	// Initial greeting timeout. RFC 5321 recommends 5 minutes.
	deadline := time.Now().Add(timeout)
	c.conn.SetDeadline(deadline)
	defer c.conn.SetDeadline(time.Time{})

	c.didGreet = true
	_, _, err := c.readResponse(220)
	if err != nil {
		c.greetError = err
		// A server refusing the session with a greeting other than 421 (RFC 5321
		// section 3.1 names 554) stays connected waiting for QUIT, so leave the
		// connection to the caller's Quit or Close. Anything else ends it here.
		if !quitAfterGreeting(err) {
			c.closeWithoutQuit(deadline)
		}
	}

	return c.greetError
}

// hello runs a hello exchange if needed.
func (c *Client) hello() error {
	if c.didHello {
		return c.helloError
	}

	if err := c.greet(); err != nil {
		return err
	}

	c.didHello = true
	if err := c.ehlo(); err != nil {
		var smtpError *SMTPError
		if errors.As(err, &smtpError) && (smtpError.Code == 500 || smtpError.Code == 502) {
			// The server doesn't support EHLO, fallback to HELO
			c.helloError = c.helo()
		} else {
			c.helloError = err
		}
	}
	return c.helloError
}

// Hello sends a HELO or EHLO to the server as the given host name.
// Calling this method is only necessary if the client needs control
// over the host name used. The client will introduce itself as "localhost"
// automatically otherwise. If Hello is called, it must be called before
// any of the other methods.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) Hello(localName string) error {
	if err := validateLine(localName); err != nil {
		return err
	}
	if c.didHello {
		return errors.New("smtp: Hello called after other methods")
	}
	c.localName = localName
	return c.hello()
}

// SetLocalName sets the hostname to use in EHLO/HELO commands.
// Must be called before Hello() or any other SMTP commands.
// Returns an error if EHLO/HELO has already been sent.
func (c *Client) SetLocalName(localName string) error {
	if err := validateLine(localName); err != nil {
		return err
	}
	if c.didHello {
		return errors.New("smtp: cannot set local name after EHLO/HELO")
	}
	c.localName = localName
	return nil
}

func (c *Client) readResponse(expectCode int) (int, string, error) {
	code, msg, err := c.text.ReadResponse(expectCode)
	protoErr, _ := err.(*textproto.Error)
	switch {
	case code == 421 || (err != nil && protoErr == nil && isResponseTimeout(err)):
		// A complete 421 or a read timeout can leave TLS able to write an
		// alert. A previous hard failure still rules out a graceful close.
		if c.quitMode == quitSendCommand {
			c.quitMode = quitSendAlert
		}
	case code == 221 || code < 200 || code >= 600:
		c.quitMode = quitAbort
	case protoErr != nil:
		// Standard 4xx/5xx refusals (except 421) and 25x completion replies to
		// commands expecting 250 (such as VRFY returning 251/252) leave the
		// session synchronized at a command boundary; out-of-range or
		// unexpected 2xx/3xx replies do not.
		if !canQuitAfterErrorCode(protoErr.Code) && !(expectCode == 250 && protoErr.Code/10 == 25) {
			c.quitMode = quitAbort
		}
	case err != nil:
		c.quitMode = quitAbort
	}
	if protoErr != nil {
		err = toSMTPErr(protoErr)
	}
	return code, msg, err
}

func isResponseTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// cmd is a convenience function that sends a command and returns the response
// textproto.Error returned by c.text.ReadResponse is converted into SMTPError.
func (c *Client) cmd(expectCode int, format string, args ...interface{}) (int, string, error) {
	return c.cmdTimeout(c.CommandTimeout, expectCode, format, args...)
}

// cmdTimeout is cmd with its own deadline instead of CommandTimeout.
func (c *Client) cmdTimeout(timeout time.Duration, expectCode int, format string, args ...interface{}) (int, string, error) {
	c.conn.SetDeadline(time.Now().Add(timeout))
	defer c.conn.SetDeadline(time.Time{})

	id, err := c.text.Cmd(format, args...)
	if err != nil {
		c.quitMode = quitAbort
		return 0, "", err
	}
	c.text.StartResponse(id)
	defer c.text.EndResponse(id)

	return c.readResponse(expectCode)
}

// helo sends the HELO greeting to the server. It should be used only when the
// server does not support ehlo.
func (c *Client) helo() error {
	c.ext = nil
	_, _, err := c.cmd(250, "HELO %s", c.localName)
	return err
}

// ehlo sends the EHLO (extended hello) greeting to the server. It
// should be the preferred greeting for servers that support it.
func (c *Client) ehlo() error {
	cmd := "EHLO"
	if c.lmtp {
		cmd = "LHLO"
	}

	_, msg, err := c.cmd(250, "%s %s", cmd, c.localName)
	if err != nil {
		return err
	}
	ext := make(map[string]string)
	extList := strings.Split(msg, "\n")
	if len(extList) > 1 {
		extList = extList[1:]
		for _, line := range extList {
			args := strings.SplitN(line, " ", 2)
			// RFC 5321 section 4.1.1.1 defines ASCII case-insensitive
			// keywords. Preserve the spelling of the extension parameters.
			keyword := toUpperASCII(args[0])
			if len(args) > 1 {
				ext[keyword] = args[1]
			} else {
				ext[keyword] = ""
			}
		}
	}
	c.ext = ext
	return err
}

// startTLS sends the STARTTLS command and encrypts all further communication.
// Only servers that advertise the STARTTLS extension support this function.
//
// A nil config is equivalent to a zero tls.Config.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) startTLS(config *tls.Config) error {
	if err := c.hello(); err != nil {
		return err
	}
	_, _, err := c.cmd(220, "STARTTLS")
	if err != nil {
		return err
	}
	if config == nil {
		config = &tls.Config{}
	}
	if config.ServerName == "" && c.serverName != "" {
		// Make a copy to avoid polluting argument
		config = config.Clone()
		config.ServerName = c.serverName
	}
	if testHookStartTLS != nil {
		testHookStartTLS(config)
	}
	c.setConn(tls.Client(c.conn, config))
	c.didHello = false
	return nil
}

// TLSConnectionState returns the client's TLS connection state.
// The return values are their zero values if STARTTLS did
// not succeed.
func (c *Client) TLSConnectionState() (state tls.ConnectionState, ok bool) {
	tc, ok := c.conn.(*tls.Conn)
	if !ok {
		return
	}
	return tc.ConnectionState(), true
}

// Verify checks the validity of an email address on the server.
// If Verify returns nil, the address is valid. A non-nil return
// does not necessarily indicate an invalid address. Many servers
// will not verify addresses for security reasons.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) Verify(addr string) error {
	if err := validateLine(addr); err != nil {
		return err
	}
	if err := c.hello(); err != nil {
		return err
	}
	_, _, err := c.cmd(250, "VRFY %s", addr)
	return err
}

// Auth authenticates a client using the provided authentication mechanism.
// Only servers that advertise the AUTH extension support this function.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) Auth(a sasl.Client) error {
	if err := c.hello(); err != nil {
		return err
	}
	encoding := base64.StdEncoding
	mech, resp, err := a.Start()
	if err != nil {
		return err
	}
	var resp64 []byte
	if len(resp) > 0 {
		resp64 = make([]byte, encoding.EncodedLen(len(resp)))
		encoding.Encode(resp64, resp)
	} else if resp != nil {
		resp64 = []byte{'='}
	}
	var code int
	var msg64 string
	// 504 = 512 - len("AUTH") - 2*len(" ") - len("\r\n")
	if len(resp64) == 0 || len(mech)+len(resp64) > 504 {
		// An initial response that does not fit in the 512-octet command line (RFC 5321
		// section 4.5.3.1.4) is sent as the reply to the first challenge instead
		// (RFC 4954 section 4).
		code, msg64, err = c.cmd(0, "AUTH %s", mech)
		if err == nil && code == 334 && len(resp64) > 0 {
			if msg64 != "" {
				if c.quitMode == quitSendCommand {
					c.cmd(501, "*")
				}
				return errors.New("smtp: server sent a challenge instead of asking for the initial response")
			}
			code, msg64, err = c.cmd(0, "%s", resp64)
		}
	} else {
		code, msg64, err = c.cmd(0, "AUTH %s %s", mech, resp64)
	}
	for err == nil {
		var msg []byte
		unclean := false
		switch code {
		case 334:
			msg, err = encoding.DecodeString(msg64)
		case 235:
			// the last message isn't base64 because it isn't a challenge
			msg = []byte(msg64)
		default:
			unclean = code != 421 && !canQuitAfterErrorCode(code)
			err = toSMTPErr(&textproto.Error{Code: code, Msg: msg64})
		}
		if err == nil {
			if code == 334 {
				resp, err = a.Next(msg)
			} else {
				resp = nil
			}
		}
		if err != nil {
			if unclean {
				// A reply that is neither a challenge, a success, nor a
				// 4xx/5xx refusal leaves no exchange to cancel: the session
				// is desynchronized, so write nothing more onto it.
				c.quitMode = quitAbort
			} else if c.quitMode == quitSendCommand {
				// abort the AUTH
				c.cmd(501, "*")
			}
			break
		}
		if resp == nil {
			break
		}
		resp64 = make([]byte, encoding.EncodedLen(len(resp)))
		encoding.Encode(resp64, resp)
		code, msg64, err = c.cmd(0, "%s", string(resp64))
	}
	return err
}

// Mail issues a MAIL command to the server using the provided email address.
// If the server supports the 8BITMIME extension, Mail adds the BODY=8BITMIME
// parameter.
// This initiates a mail transaction and is followed by one or more Rcpt calls.
//
// If opts is not nil, MAIL arguments provided in the structure will be added
// to the command. Handling of unsupported options depends on the extension.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) Mail(from string, opts *MailOptions) error {
	if err := validateLine(from); err != nil {
		return err
	}
	if err := c.hello(); err != nil {
		return err
	}

	var sb strings.Builder
	// A high enough power of 2 than 510+14+26+11+9+9+39+500
	sb.Grow(2048)
	fmt.Fprintf(&sb, "MAIL FROM:<%s>", from)
	if _, ok := c.ext["8BITMIME"]; ok {
		sb.WriteString(" BODY=8BITMIME")
	}
	if _, ok := c.ext["SIZE"]; ok && opts != nil && opts.Size != 0 {
		fmt.Fprintf(&sb, " SIZE=%v", opts.Size)
	}
	if opts != nil && opts.RequireTLS {
		if _, ok := c.ext["REQUIRETLS"]; ok {
			sb.WriteString(" REQUIRETLS")
		} else {
			return errors.New("smtp: server does not support REQUIRETLS")
		}
	}
	if opts != nil && opts.UTF8 {
		if _, ok := c.ext["SMTPUTF8"]; ok {
			sb.WriteString(" SMTPUTF8")
		} else {
			return errors.New("smtp: server does not support SMTPUTF8")
		}
	}
	if _, ok := c.ext["DSN"]; ok && opts != nil {
		switch opts.Return {
		case DSNReturnFull, DSNReturnHeaders:
			fmt.Fprintf(&sb, " RET=%s", string(opts.Return))
		case "":
			// This space is intentionally left blank
		default:
			return errors.New("smtp: Unknown RET parameter value")
		}
		if opts.EnvelopeID != "" {
			if !isPrintableASCII(opts.EnvelopeID) {
				return errors.New("smtp: Malformed ENVID parameter value")
			}
			fmt.Fprintf(&sb, " ENVID=%s", encodeXtext(opts.EnvelopeID))
		}
	}
	if opts != nil && opts.Auth != nil {
		if _, ok := c.ext["AUTH"]; ok {
			fmt.Fprintf(&sb, " AUTH=%s", encodeXtext(*opts.Auth))
		}
		// We can safely discard parameter if server does not support AUTH.
	}
	if _, ok := c.ext["DELIVERBY"]; ok && opts != nil && opts.DeliverBy != nil {
		by := int(opts.DeliverBy.Time.Seconds())
		// Specified in rfc2852
		// by-time      = ["-" / "+"]1*9digit ; a negative or zero value is not
		//				      ; allowed with a by-mode of "R"
		if opts.DeliverBy.Mode == DeliverByReturn && (by < 1 || by > 999999999) {
			return errors.New("smtp: DELIVERBY mode must be between 1 and 999999999 with return mode")
		}
		if opts.DeliverBy.Mode == DeliverByNotify && (by < -999999999 || by > 999999999) {
			return errors.New("smtp: DELIVERBY mode must be between -999999999 and 999999999 with notify mode")
		}
		arg := fmt.Sprintf(" BY=%d;%s", by, opts.DeliverBy.Mode)
		if opts.DeliverBy.Trace {
			arg += "T"
		}
		sb.WriteString(arg)
	}
	if _, ok := c.ext["MT-PRIORITY"]; ok && opts != nil && opts.MTPriority != nil {
		if *opts.MTPriority < -9 || *opts.MTPriority > 9 {
			return errors.New("smtp: MT-PRIORITY must be between -9 and 9")
		}
		sb.WriteString(fmt.Sprintf(" MT-PRIORITY=%d", *opts.MTPriority))
	}
	if _, _, err := c.cmd(250, "%s", sb.String()); err != nil {
		return err
	}

	// A new transaction has started, forget the previous recipients.
	c.rcpts = nil

	return nil
}

// Rcpt issues a RCPT command to the server using the provided email address.
// A call to Rcpt must be preceded by a call to Mail and may be followed by
// a Data call or another Rcpt call.
//
// If opts is not nil, RCPT arguments provided in the structure will be added
// to the command. Handling of unsupported options depends on the extension.
//
// If server returns an error, it will be of type *SMTPError.
func (c *Client) Rcpt(to string, opts *RcptOptions) error {
	if err := validateLine(to); err != nil {
		return err
	}

	var sb strings.Builder
	// A high enough power of 2 than 510+29+501
	sb.Grow(2048)
	fmt.Fprintf(&sb, "RCPT TO:<%s>", to)
	if _, ok := c.ext["DSN"]; ok && opts != nil {
		if len(opts.Notify) != 0 {
			sb.WriteString(" NOTIFY=")
			if err := checkNotifySet(opts.Notify); err != nil {
				return errors.New("smtp: Malformed NOTIFY parameter value")
			}
			for i, v := range opts.Notify {
				if i != 0 {
					sb.WriteString(",")
				}
				sb.WriteString(string(v))
			}
		}
		if opts.OriginalRecipient != "" {
			var enc string
			switch opts.OriginalRecipientType {
			case DSNAddressTypeRFC822:
				if !isPrintableASCII(opts.OriginalRecipient) {
					return errors.New("smtp: Illegal address")
				}
				enc = encodeXtext(opts.OriginalRecipient)
			case DSNAddressTypeUTF8:
				if _, ok := c.ext["SMTPUTF8"]; ok {
					enc = encodeUTF8AddrUnitext(opts.OriginalRecipient)
				} else {
					enc = encodeUTF8AddrXtext(opts.OriginalRecipient)
				}
			default:
				return errors.New("smtp: Unknown address type")
			}
			fmt.Fprintf(&sb, " ORCPT=%s;%s", string(opts.OriginalRecipientType), enc)
		}
	}
	if _, ok := c.ext["RRVS"]; ok && opts != nil && !opts.RequireRecipientValidSince.IsZero() {
		sb.WriteString(fmt.Sprintf(" RRVS=%s", opts.RequireRecipientValidSince.Format(time.RFC3339)))
	}
	if _, _, err := c.cmd(25, "%s", sb.String()); err != nil {
		return err
	}
	c.rcpts = append(c.rcpts, to)
	return nil
}

// DataCommand is a pending DATA command. DataCommand is an io.WriteCloser.
// See Client.Data.
type DataCommand struct {
	client *Client
	wc     io.WriteCloser

	closeErr error
}

var _ io.WriteCloser = (*DataCommand)(nil)

// Write implements io.Writer.
func (cmd *DataCommand) Write(b []byte) (int, error) {
	return cmd.wc.Write(b)
}

// Flush sends buffered message data without terminating the DATA command.
// Subsequent writes continue the same dot-encoded stream. If Flush fails,
// abort the session: Close will return the same error without sending the
// terminator. The error matches ErrDataNotTerminated.
func (cmd *DataCommand) Flush() error {
	if cmd.closeErr != nil {
		return cmd.closeErr
	}

	if err := cmd.client.text.W.Flush(); err != nil {
		cmd.closeErr = &dataNotTerminatedError{err}
	}
	return cmd.closeErr
}

// Close implements io.Closer.
func (cmd *DataCommand) Close() error {
	var err error
	if cmd.client.lmtp {
		_, err = cmd.CloseWithLMTPResponse()
	} else {
		_, err = cmd.CloseWithResponse()
	}
	return err
}

// CloseWithResponse is equivalent to Close, but also returns the server
// response. It cannot be called when the LMTP protocol is used.
//
// If server returns an error, it will be of type *SMTPError.
func (cmd *DataCommand) CloseWithResponse() (*DataResponse, error) {
	if cmd.client.lmtp {
		return nil, errors.New("smtp: CloseWithResponse used with an LMTP client")
	}

	if err := cmd.close(); err != nil {
		return nil, err
	}
	cmd.client.dataOpen = false

	cmd.client.conn.SetDeadline(time.Now().Add(cmd.client.SubmissionTimeout))
	defer cmd.client.conn.SetDeadline(time.Time{})

	_, msg, err := cmd.client.readResponse(250)
	if err != nil {
		cmd.closeErr = err
		return nil, err
	}

	return &DataResponse{StatusText: msg}, nil
}

// CloseWithLMTPResponse is equivalent to Close, but also returns per-recipient
// server responses. It can only be called when the LMTP protocol is used.
//
// If server returns an error, it will be of type LMTPDataError.
func (cmd *DataCommand) CloseWithLMTPResponse() (map[string]*DataResponse, error) {
	if !cmd.client.lmtp {
		return nil, errors.New("smtp: CloseWithLMTPResponse used without an LMTP client")
	}

	if err := cmd.close(); err != nil {
		return nil, err
	}
	cmd.client.dataOpen = false

	cmd.client.conn.SetDeadline(time.Now().Add(cmd.client.SubmissionTimeout))
	defer cmd.client.conn.SetDeadline(time.Time{})

	resp := make(map[string]*DataResponse, len(cmd.client.rcpts))
	lmtpErr := make(LMTPDataError, len(cmd.client.rcpts))
	for i := 0; i < len(cmd.client.rcpts); i++ {
		rcpt := cmd.client.rcpts[i]
		_, msg, err := cmd.client.readResponse(250)
		if err != nil {
			if smtpErr, ok := err.(*SMTPError); ok {
				lmtpErr[rcpt] = smtpErr
			} else {
				if len(lmtpErr) > 0 {
					return resp, errors.Join(err, lmtpErr)
				}
				return resp, err
			}
		} else {
			resp[rcpt] = &DataResponse{StatusText: msg}
		}
	}

	if len(lmtpErr) > 0 {
		return resp, lmtpErr
	}
	return resp, nil
}

func (cmd *DataCommand) close() error {
	if cmd.closeErr != nil {
		return cmd.closeErr
	}

	// Send the buffered body before the terminator is written, so a failure
	// can tell whether any of the terminator left.
	if err := cmd.client.text.W.Flush(); err != nil {
		cmd.closeErr = &dataNotTerminatedError{err}
		return cmd.closeErr
	}
	sent := cmd.client.sent
	if err := cmd.wc.Close(); err != nil {
		if cmd.client.sent == sent {
			err = &dataNotTerminatedError{err}
		}
		cmd.closeErr = err
		return err
	}

	cmd.closeErr = errors.New("smtp: data writer closed twice")
	return nil
}

// DataResponse is the response returned by a DATA command. See
// DataCommand.CloseWithResponse.
type DataResponse struct {
	// StatusText is the status text returned by the server. It may contain
	// tracking information.
	StatusText string
}

// LMTPDataError is a collection of errors returned by an LMTP server for a
// DATA command. It holds per-recipient errors.
type LMTPDataError map[string]*SMTPError

// Error implements error.
func (lmtpErr LMTPDataError) Error() string {
	return errors.Join(lmtpErr.Unwrap()...).Error()
}

// Unwrap returns all per-recipient errors returned by the server.
func (lmtpErr LMTPDataError) Unwrap() []error {
	l := make([]error, 0, len(lmtpErr))
	for rcpt, smtpErr := range lmtpErr {
		l = append(l, fmt.Errorf("<%v>: %w", rcpt, smtpErr))
	}
	sort.Slice(l, func(i, j int) bool {
		return l[i].Error() < l[j].Error()
	})
	return l
}

// Data issues a DATA command to the server and returns a writer that
// can be used to write the mail headers and body. The caller should
// close the writer before calling any more methods on c. A call to
// Data must be preceded by one or more calls to Rcpt.
func (c *Client) Data() (*DataCommand, error) {
	_, _, err := c.cmd(354, "DATA")
	if err != nil {
		return nil, err
	}
	c.dataOpen = true
	return &DataCommand{client: c, wc: c.text.DotWriter()}, nil
}

// SendMail will use an existing connection to send an email from
// address from, to addresses to, with message r.
//
// This function does not start TLS, nor does it perform authentication. Use
// DialStartTLS and Auth before-hand if desirable.
//
// The addresses in the to parameter are the SMTP RCPT addresses.
//
// The r parameter should be an RFC 822-style email with headers
// first, a blank line, and then the message body. The lines of r
// should be CRLF terminated. The r headers should usually include
// fields such as "From", "To", "Subject", and "Cc".  Sending "Bcc"
// messages is accomplished by including an email address in the to
// parameter but not including it in the r headers.
func (c *Client) SendMail(from string, to []string, r io.Reader) error {
	var err error

	var opts *MailOptions
	if !isASCII(from) || !allASCII(to) {
		opts = &MailOptions{UTF8: true}
	}
	if err = c.Mail(from, opts); err != nil {
		return err
	}
	for _, addr := range to {
		if err = c.Rcpt(addr, nil); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	_, err = io.Copy(w, r)
	if err != nil {
		return err
	}
	return w.Close()
}

var testHookStartTLS func(*tls.Config) // nil, except for tests

func sendMail(addr string, implicitTLS bool, a sasl.Client, from string, to []string, r io.Reader) error {
	var (
		c   *Client
		err error
	)
	if implicitTLS {
		c, err = DialTLS(addr, nil)
	} else {
		c, err = DialStartTLS(addr, nil)
	}
	if err != nil {
		return err
	}
	defer c.Close()

	if a != nil {
		if ok, _ := c.Extension("AUTH"); !ok {
			return errors.New("smtp: server doesn't support AUTH")
		}
		if err = c.Auth(a); err != nil {
			return err
		}
	}

	if err := c.SendMail(from, to, r); err != nil {
		return err
	}

	return c.Quit()
}

// SendMail connects to the server at addr, switches to TLS, authenticates with
// the optional SASL client, and then sends an email from address from, to
// addresses to, with message r. The addr must include a port, as in
// "mail.example.com:smtp".
//
// The addresses in the to parameter are the SMTP RCPT addresses.
//
// The r parameter should be an RFC 822-style email with headers
// first, a blank line, and then the message body. The lines of r
// should be CRLF terminated. The r headers should usually include
// fields such as "From", "To", "Subject", and "Cc".  Sending "Bcc"
// messages is accomplished by including an email address in the to
// parameter but not including it in the r headers.
//
// SendMail is intended to be used for very simple use-cases. If you want to
// customize SendMail's behavior, use a Client instead.
//
// The SendMail function and the go-smtp package are low-level
// mechanisms and provide no support for DKIM signing (see go-msgauth), MIME
// attachments (see the mime/multipart package or the go-message package), or
// other mail functionality.
func SendMail(addr string, a sasl.Client, from string, to []string, r io.Reader) error {
	return sendMail(addr, false, a, from, to, r)
}

// SendMailTLS works like SendMail, but with implicit TLS.
func SendMailTLS(addr string, a sasl.Client, from string, to []string, r io.Reader) error {
	return sendMail(addr, true, a, from, to, r)
}

// Extension reports whether an extension is support by the server.
// The extension name is case-insensitive. If the extension is supported,
// Extension also returns a string that contains any parameters the
// server specifies for the extension.
func (c *Client) Extension(ext string) (bool, string) {
	if err := c.hello(); err != nil {
		return false, ""
	}
	ext = toUpperASCII(ext)
	param, ok := c.ext[ext]
	return ok, param
}

// SupportsAuth checks whether an authentication mechanism is supported.
func (c *Client) SupportsAuth(mech string) bool {
	if err := c.hello(); err != nil {
		return false
	}
	mechs, ok := c.ext["AUTH"]
	if !ok {
		return false
	}
	for _, m := range strings.Split(mechs, " ") {
		if strings.EqualFold(m, mech) {
			return true
		}
	}
	return false
}

// MaxMessageSize returns the maximum message size accepted by the server.
// 0 means unlimited.
//
// If the server doesn't convey this information, ok = false is returned.
func (c *Client) MaxMessageSize() (size int, ok bool) {
	if err := c.hello(); err != nil {
		return 0, false
	}
	v := c.ext["SIZE"]
	if v == "" {
		return 0, false
	}
	size, err := strconv.Atoi(v)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

// Reset sends the RSET command to the server, aborting the current mail
// transaction.
//
// The session stays greeted: RSET clears the mail transaction, not the
// EHLO/HELO state (RFC 5321 section 4.1.1.5), so the commands that follow
// (NOOP, MAIL, QUIT) are sent without a second EHLO, and Hello is refused as
// after any other command.
func (c *Client) Reset() error {
	if err := c.hello(); err != nil {
		return err
	}
	if _, _, err := c.cmd(250, "RSET"); err != nil {
		return err
	}
	c.rcpts = nil
	return nil
}

// Noop sends the NOOP command to the server. It does nothing but check
// that the connection to the server is okay.
func (c *Client) Noop() error {
	if err := c.hello(); err != nil {
		return err
	}
	_, _, err := c.cmd(250, "NOOP")
	return err
}

func (c *Client) quitTimeout() time.Duration {
	if c.QuitTimeout > 0 {
		return c.QuitTimeout
	}
	if c.CommandTimeout > defaultQuitTimeout {
		return defaultQuitTimeout
	}
	return c.CommandTimeout
}

// enforceDeadline keeps applying deadline to conn once it expires so an inner
// tls.Conn Close (even hidden behind a net.Conn decorator) cannot extend the
// wait with its own write deadline.
func enforceDeadline(conn net.Conn, deadline time.Time) func() {
	stop := make(chan struct{})
	stopped := make(chan struct{})
	timer := time.AfterFunc(time.Until(deadline), func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn.SetDeadline(deadline)
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	})
	return func() {
		close(stop)
		if !timer.Stop() {
			<-stopped
		}
	}
}

// abortClose closes the connection without waiting to flush a TLS close_notify
// alert. It also interrupts in-flight commands when called by Abort.
func (c *Client) abortClose() error {
	conn := c.conn
	past := time.Now().Add(-time.Second)
	conn.SetDeadline(past)

	tc, isTLS := conn.(*tls.Conn)
	var rawErr error
	if isTLS {
		// Closing the underlying transport directly unblocks any in-flight TLS
		// Read/Write at once and makes any concurrent or subsequent closeNotify
		// write fail immediately, independent of scheduler timing.
		rawErr = tc.NetConn().Close()
	}

	stop := make(chan struct{})
	stopped := make(chan struct{})
	timer := time.AfterFunc(time.Millisecond, func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			default:
			}
			conn.SetDeadline(past)
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	})

	// Close waits for any concurrent Client.Close to finish. Keep enforcing
	// the deadline for that whole wait: a wrapped TLS connection may install
	// close_notify's future write deadline after an arbitrary scheduler delay.
	err := c.Close()
	close(stop)
	if !timer.Stop() {
		<-stopped
	}

	if rawErr != nil && !errors.Is(rawErr, net.ErrClosed) {
		return rawErr
	}
	if err == nil || errors.Is(err, net.ErrClosed) || isTLSCloseNotifyError(err) {
		return nil
	}
	return err
}

func isTLSCloseNotifyError(err error) bool {
	// crypto/tls Conn.Close returns this alert error only after its underlying
	// net.Conn.Close() succeeded.
	return err != nil && strings.Contains(err.Error(), "tls: failed to send closeNotify alert (but connection was closed anyway)")
}

// closeWithoutQuit gives a writable TLS connection a short opportunity to
// send close_notify when SMTP has already stopped accepting commands.
func (c *Client) closeWithoutQuit(deadline time.Time) error {
	if c.quitMode != quitSendAlert || c.dataOpen || !time.Now().Before(deadline) {
		return c.abortClose()
	}
	if alertDeadline := time.Now().Add(200 * time.Millisecond); alertDeadline.Before(deadline) {
		deadline = alertDeadline
	}
	stop := enforceDeadline(c.conn, deadline)
	defer stop()
	err := c.Close()
	if errors.Is(err, net.ErrClosed) || isTLSCloseNotifyError(err) {
		return nil
	}
	return err
}

// closeAfterQuit exchanges TLS shutdown alerts after a successful QUIT.
func (c *Client) closeAfterQuit(deadline time.Time) error {
	if tc, ok := c.conn.(*tls.Conn); ok && tc.CloseWrite() == nil {
		// Some peers wait for transport EOF before closing their own side.
		if transport, ok := tc.NetConn().(interface{ CloseWrite() error }); ok {
			_ = transport.CloseWrite()
		}
		if drainDeadline := time.Now().Add(time.Second); drainDeadline.Before(deadline) {
			deadline = drainDeadline
		}
		if tc.SetReadDeadline(deadline) == nil {
			// A peer that does not finish TLS shutdown has still accepted QUIT.
			_, _ = io.Copy(io.Discard, tc)
		}
	}
	// tls.Conn.Close also returns an error from sending our close_notify.
	return c.Close()
}

// Quit sends the QUIT command and closes the connection to the server.
//
// The connection is always closed, also when QUIT is refused or its reply
// does not arrive within QuitTimeout; the error returned is that failure, if
// any. Quit never sends HELO/EHLO first: QUIT is valid at any point of a
// session (RFC 5321 section 4.1.1.10). After a greeting that refused the
// session with 554, QUIT is still sent, as RFC 5321 section 3.1 asks.
// If the greeting has not been read, Quit reads it within the same timeout.
// After a 421 reply, an out-of-range or desynchronized reply, a broken or
// timed-out command, an unclosed DATA stream, or a greeting that failed
// without a 4xx/5xx refusal, the connection is closed without sending QUIT.
// On a *tls.Conn, a successful QUIT allows up to one second within QuitTimeout
// for the peer's TLS shutdown alert. After a 421 or a response timeout, Quit
// makes a short best-effort attempt to send a TLS alert if the stream is writable.
func (c *Client) Quit() error {
	deadline := time.Now().Add(c.quitTimeout())
	stopDeadline := enforceDeadline(c.conn, deadline)
	defer stopDeadline()

	alreadyGreeted := c.didGreet
	if err := c.greetTimeout(time.Until(deadline)); !quitAfterGreeting(err) {
		if !alreadyGreeted {
			// greetTimeout has already closed the connection.
			return err
		}
		return c.closeWithoutQuit(deadline)
	}
	if c.quitMode != quitSendCommand || c.dataOpen {
		return c.closeWithoutQuit(deadline)
	}
	_, _, err := c.cmdTimeout(time.Until(deadline), 221, "QUIT")
	if err == nil {
		return c.closeAfterQuit(deadline)
	}
	if quitAfterGreeting(err) {
		_ = c.Close()
	} else {
		_ = c.closeWithoutQuit(deadline)
	}
	return err
}

// quitAfterGreeting reports whether QUIT may be sent after a greeting that
// ended with greetErr: always after a 220, and after a 4xx/5xx refusal other
// than 421 (RFC 5321 section 3.1 names 554 for refusing the session; 421 means
// the server is closing the channel), but not after an out-of-range or
// unexpected non-error code or a greeting that failed without a reply.
func quitAfterGreeting(greetErr error) bool {
	if greetErr == nil {
		return true
	}
	var smtpErr *SMTPError
	return errors.As(greetErr, &smtpErr) && canQuitAfterErrorCode(smtpErr.Code)
}

func parseEnhancedCode(s string) (EnhancedCode, error) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return EnhancedCode{}, fmt.Errorf("wrong amount of enhanced code parts")
	}

	code := EnhancedCode{}
	for i, part := range parts {
		num, err := strconv.Atoi(part)
		if err != nil {
			return code, err
		}
		code[i] = num
	}
	return code, nil
}

// toSMTPErr converts textproto.Error into SMTPError, parsing
// enhanced status code if it is present.
func toSMTPErr(protoErr *textproto.Error) *SMTPError {
	smtpErr := &SMTPError{
		Code:    protoErr.Code,
		Message: protoErr.Msg,
	}

	parts := strings.SplitN(protoErr.Msg, " ", 2)
	if len(parts) != 2 {
		return smtpErr
	}

	enchCode, err := parseEnhancedCode(parts[0])
	if err != nil {
		return smtpErr
	}

	msg := parts[1]

	// Per RFC 2034, enhanced code should be prepended to each line.
	msg = strings.ReplaceAll(msg, "\n"+parts[0]+" ", "\n")

	smtpErr.EnhancedCode = enchCode
	smtpErr.Message = msg
	return smtpErr
}

type clientDebugWriter struct {
	c *Client
}

func (cdw clientDebugWriter) Write(b []byte) (int, error) {
	if cdw.c.DebugWriter == nil {
		return len(b), nil
	}
	return cdw.c.DebugWriter.Write(b)
}

// validateLine checks to see if a line has CR or LF.
func validateLine(line string) error {
	if strings.ContainsAny(line, "\n\r") {
		return errors.New("smtp: a line must not contain CR or LF")
	}
	return nil
}

// SupportsXCLIENT checks whether the server supports the XCLIENT extension.
func (c *Client) SupportsXCLIENT() bool {
	if err := c.hello(); err != nil {
		return false
	}
	_, ok := c.ext["XCLIENT"]
	return ok
}

// XCLIENT sends the XCLIENT command to the server.
// This is a Postfix-specific extension.
// The client must be on a trusted network for this to work.
// After a successful XCLIENT command, the session is reset and the client
// should send HELO/EHLO again.
func (c *Client) XCLIENT(attrs map[string]string) error {
	if err := c.hello(); err != nil {
		return err
	}
	if !c.SupportsXCLIENT() {
		return errors.New("smtp: server doesn't support XCLIENT")
	}
	if len(attrs) == 0 {
		return errors.New("smtp: XCLIENT requires at least one attribute")
	}

	var parts []string
	for k, v := range attrs {
		parts = append(parts, fmt.Sprintf("%s=%s", k, v))
	}
	// Sort for deterministic command generation (good for testing)
	sort.Strings(parts)

	_, _, err := c.cmd(220, "XCLIENT %s", strings.Join(parts, " "))
	if err != nil {
		return err
	}

	// After a successful XCLIENT, the server resets the connection and
	// sends a new greeting. The client must send HELO/EHLO again.
	// We reset the client state to reflect this.
	c.didHello = false
	c.helloError = nil
	c.ext = nil

	return nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

func allASCII(ss []string) bool {
	for _, s := range ss {
		if !isASCII(s) {
			return false
		}
	}
	return true
}
