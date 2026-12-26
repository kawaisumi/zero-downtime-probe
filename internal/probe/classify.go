package probe

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"unicode"
)

// Class says which layer a failed request broke at.
type Class string

const (
	OK            Class = ""
	DNSErr        Class = "DNS_ERR"
	TCPDialErr    Class = "TCP_DIAL_ERR"
	TLSErr        Class = "TLS_ERR"
	ConnReset     Class = "CONN_RESET_OR_EOF"
	Timeout       Class = "TIMEOUT"
	HTTP5xx       Class = "HTTP_5XX"
	AssertionFail Class = "ASSERTION_FAIL"
	// ProtocolErr is a reply that is not valid HTTP.
	ProtocolErr Class = "PROTOCOL_ERR"
	// Dropped is a request that was due but never sent, because too many
	// earlier requests were still in flight. The blame is on this machine, but
	// the run has a blind spot, so it cannot count as a pass.
	Dropped Class = "DROPPED"
)

// classifyError maps a transport error to a class and a short detail. The
// detail leaves out addresses and URLs, so equal causes group together and
// reports do not leak query strings.
func classifyError(err error, connected, inTLSHandshake bool) (Class, string) {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		switch {
		case dnsErr.IsNotFound:
			return DNSErr, "no such host"
		case dnsErr.IsTimeout:
			return DNSErr, "lookup timed out"
		}
		return DNSErr, "lookup failed"
	}

	var opErr *net.OpError
	dialing := errors.As(err, &opErr) && opErr.Op == "dial"

	if isTimeout(err) {
		switch {
		case inTLSHandshake:
			return Timeout, "during TLS handshake"
		case !connected:
			return Timeout, "while connecting"
		}
		return Timeout, "no complete response in time"
	}
	if dialing {
		return TCPDialErr, rootMessage(err)
	}
	if inTLSHandshake {
		return TLSErr, rootMessage(err)
	}
	if isDisconnect(err) {
		return ConnReset, rootMessage(err)
	}
	// The error text quotes the reply, which could hold anything, so leave it out.
	return ProtocolErr, "not a valid HTTP response"
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isDisconnect(err error) bool {
	for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE, syscall.ECONNABORTED, net.ErrClosed} {
		if errors.Is(err, target) {
			return true
		}
	}
	// net/http keeps some of its errors private, and Windows uses its own codes.
	msg := err.Error()
	for _, s := range []string{"server closed idle connection", "forcibly closed", "connection was aborted"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func rootMessage(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return clean(err.Error())
		}
		err = next
	}
}

// clean makes a message safe to print. Certificate names, for one, come from
// the server, and must not be able to send escape codes to a terminal.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}
