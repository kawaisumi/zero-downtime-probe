package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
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
	// Dropped is a request that was due but never sent, because this machine ran
	// out of something. The service is not to blame, but the run has a blind
	// spot, so it cannot count as a pass.
	Dropped Class = "DROPPED"
)

// classifyError maps a transport error to a class and a short detail.
//
// Details are fixed texts, never the message of an unknown error. Those quote
// what the server sent, which can hold request secrets it echoed, links or
// mentions, and all of that would end up in a public pull request.
func classifyError(err error, connected, inTLSHandshake bool) (Class, string) {
	var handshakeErr *handshakeError
	if errors.As(err, &handshakeErr) {
		inTLSHandshake = true
	}
	for _, local := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.EADDRNOTAVAIL, syscall.ENOBUFS} {
		if errors.Is(err, local) {
			return Dropped, "this machine ran out of sockets, ports or file descriptors"
		}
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

	if isTimeout(err) {
		switch {
		case inTLSHandshake:
			return Timeout, "during TLS handshake"
		case !connected:
			return Timeout, "while connecting"
		}
		return Timeout, "no complete response in time"
	}

	disconnect, isDisconnect := disconnectDetail(err)
	var opErr *net.OpError
	switch {
	case inTLSHandshake:
		if isDisconnect {
			return TLSErr, disconnect
		}
		return TLSErr, tlsDetail(err)
	case errors.As(err, &opErr) && opErr.Op == "dial":
		var errno syscall.Errno
		if errors.As(err, &errno) {
			return TCPDialErr, errno.Error()
		}
		return TCPDialErr, "could not connect"
	case isDisconnect:
		return ConnReset, disconnect
	}
	return ProtocolErr, "not a valid HTTP response"
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// Windows reports these instead of ECONNABORTED and ECONNRESET.
const (
	wsaeConnAborted = syscall.Errno(10053)
	wsaeConnReset   = syscall.Errno(10054)
)

func disconnectDetail(err error) (string, bool) {
	for _, d := range []struct {
		target error
		detail string
	}{
		{io.ErrUnexpectedEOF, "unexpected EOF"},
		{io.EOF, "EOF"},
		{syscall.ECONNRESET, "connection reset by peer"},
		{wsaeConnReset, "connection reset by peer"},
		{syscall.EPIPE, "broken pipe"},
		{syscall.ECONNABORTED, "connection aborted"},
		{wsaeConnAborted, "connection aborted"},
		{net.ErrClosed, "connection closed"},
	} {
		if errors.Is(err, d.target) {
			return d.detail, true
		}
	}
	// This net/http error is private. Compare the whole text: a server can put
	// any words it likes inside other messages.
	if err.Error() == "http: server closed idle connection" {
		return "EOF", true
	}
	return "", false
}

func tlsDetail(err error) string {
	var (
		unknownCA x509.UnknownAuthorityError
		hostname  x509.HostnameError
		invalid   x509.CertificateInvalidError
		notTLS    tls.RecordHeaderError
	)
	switch {
	case errors.As(err, &unknownCA):
		return "certificate signed by unknown authority"
	case errors.As(err, &hostname):
		return "certificate is for another host"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "certificate expired or not yet valid"
	case errors.As(err, &invalid):
		return "certificate is not valid"
	case errors.As(err, &notTLS):
		return "the server does not speak TLS on this port"
	}
	return "handshake failed"
}
