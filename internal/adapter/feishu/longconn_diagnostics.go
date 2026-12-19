package feishu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"

	"github.com/gorilla/websocket"
)

// Error text can contain endpoint URLs, credentials or peer-supplied payloads.
// Keep diagnostic classes and OS/close codes, never arbitrary error strings.
func gatewayWSErrorClass(err error) string {
	if err == nil {
		return "none"
	}
	if gatewayErr, ok := err.(*gatewayRunnerError); ok {
		if gatewayErr.handshakeStatus != 0 {
			class := fmt.Sprintf("%s:handshake_%d", gatewayErr.Code(), gatewayErr.handshakeStatus)
			if gatewayErr.handshakeAuthCode != 0 {
				class += fmt.Sprintf(":auth_%d", gatewayErr.handshakeAuthCode)
			}
			return class
		}
		return gatewayErr.Code() + ":" + gatewayWSErrorClass(gatewayErr.Unwrap())
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return fmt.Sprintf("websocket_close_%d", closeErr.Code)
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	if errors.Is(err, net.ErrClosed) {
		return "connection_closed"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "network_timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns_error"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Sprintf("os_error_%d", errno)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected_eof"
	}
	if underlying := errors.Unwrap(err); underlying != nil {
		return gatewayWSErrorClass(underlying)
	}
	return fmt.Sprintf("%T", err)
}
