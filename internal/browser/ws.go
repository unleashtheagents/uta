// Package browser implements a zero-dependency headless Chrome DevTools
// Protocol (CDP) verification gate and minimal RFC 6455 WebSocket client.
package browser

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation byte = 0x0
	wsOpText         byte = 0x1
	wsOpBinary       byte = 0x2
	wsOpClose        byte = 0x8
	wsOpPing         byte = 0x9
	wsOpPong         byte = 0xA

	wsCloseNormalClosure uint16 = 1000

	// defaultMaxWSPayload caps reassembled incoming WebSocket messages at 32 MiB
	// (sufficient for large CDP Page.captureScreenshot PNG payloads).
	defaultMaxWSPayload = 32 * 1024 * 1024
)

// ErrWSClosed is returned when a WebSocket peer closes the connection.
var ErrWSClosed = errors.New("browser/ws: connection closed")

// WSCloseError describes an RFC 6455 Close control frame received from the peer.
type WSCloseError struct {
	Code   uint16
	Reason string
}

func (e *WSCloseError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("browser/ws: closed (%d: %s)", e.Code, e.Reason)
	}
	if e.Code != 0 {
		return fmt.Sprintf("browser/ws: closed (%d)", e.Code)
	}
	return ErrWSClosed.Error()
}

// Is allows errors.Is(err, ErrWSClosed) to match *WSCloseError.
func (e *WSCloseError) Is(target error) bool {
	return target == ErrWSClosed
}

// WSConn is a minimal, RFC 6455-compliant client WebSocket connection used
// exclusively to communicate with local Chrome DevTools Protocol endpoints.
type WSConn struct {
	conn       net.Conn
	br         *bufio.Reader
	maxPayload uint64

	writeMu   sync.Mutex
	closeOnce sync.Once
	sentClose sync.Once
}

// DialWS performs an RFC 6455 HTTP/1.1 WebSocket upgrade to a loopback CDP
// endpoint (ws://127.0.0.1:<port>/... or ws://localhost:<port>/... or ws://[::1]:<port>/...).
func DialWS(ctx context.Context, rawURL string) (*WSConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("browser/ws: invalid URL %q: %w", rawURL, err)
	}
	if !strings.EqualFold(u.Scheme, "ws") {
		return nil, fmt.Errorf("browser/ws: unsupported scheme %q (only loopback ws:// is supported)", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("browser/ws: refusing non-loopback CDP host %q", host)
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("browser/ws: dial %s: %w", rawURL, err)
	}

	// Abort handshake promptly if ctx is canceled or times out.
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-handshakeDone:
		}
	}()

	key, err := generateWSKey()
	if err != nil {
		close(handshakeDone)
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: generate key: %w", err)
	}

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}
	var reqBuf strings.Builder
	reqBuf.WriteString("GET ")
	reqBuf.WriteString(reqURI)
	reqBuf.WriteString(" HTTP/1.1\r\n")
	reqBuf.WriteString("Host: ")
	reqBuf.WriteString(u.Host)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: ")
	reqBuf.WriteString(key)
	reqBuf.WriteString("\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		close(handshakeDone)
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: write handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	close(handshakeDone)
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("browser/ws: handshake canceled: %w", ctx.Err())
		}
		return nil, fmt.Errorf("browser/ws: read handshake response: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: unexpected handshake status %d %s", resp.StatusCode, resp.Status)
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") {
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: invalid Upgrade header %q", resp.Header.Get("Upgrade"))
	}
	if !headerContainsToken(resp.Header.Values("Connection"), "upgrade") {
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: invalid Connection header %q", resp.Header.Get("Connection"))
	}
	wantAccept := computeWSAccept(key)
	gotAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if gotAccept != wantAccept {
		_ = conn.Close()
		return nil, fmt.Errorf("browser/ws: Sec-WebSocket-Accept mismatch")
	}

	// Clear handshake deadline for steady-state I/O (callers set per-op deadlines).
	_ = conn.SetDeadline(time.Time{})

	return &WSConn{
		conn:       conn,
		br:         br,
		maxPayload: defaultMaxWSPayload,
	}, nil
}

// SetReadDeadline sets the deadline for future Read calls on the connection.
func (c *WSConn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

// SetWriteDeadline sets the deadline for future Write calls on the connection.
func (c *WSConn) SetWriteDeadline(t time.Time) error {
	return c.conn.SetWriteDeadline(t)
}

// SetDeadline sets the read and write deadlines on the connection.
func (c *WSConn) SetDeadline(t time.Time) error {
	return c.conn.SetDeadline(t)
}

// WriteText sends a single RFC 6455 client-masked text frame.
func (c *WSConn) WriteText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

// WritePing sends an RFC 6455 client-masked ping control frame.
func (c *WSConn) WritePing(payload []byte) error {
	return c.writeFrame(wsOpPing, payload)
}

// WriteClose sends an RFC 6455 client-masked close control frame once.
func (c *WSConn) WriteClose(code uint16, reason string) error {
	var err error
	c.sentClose.Do(func() {
		var payload []byte
		if code != 0 {
			if len(reason) > 123 {
				reason = reason[:123]
			}
			payload = make([]byte, 2+len(reason))
			binary.BigEndian.PutUint16(payload[:2], code)
			copy(payload[2:], reason)
		}
		err = c.writeFrame(wsOpClose, payload)
	})
	return err
}

// Close sends a normal Close frame (best-effort) and closes the underlying TCP socket.
func (c *WSConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		_ = c.conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
		_ = c.WriteClose(wsCloseNormalClosure, "")
		closeErr = c.conn.Close()
	})
	return closeErr
}

// ReadText reads the next complete text message (reassembling fragmented
// frames and transparently replying to interleaved Ping frames with Pong).
func (c *WSConn) ReadText() ([]byte, error) {
	for {
		op, payload, err := c.ReadMessage()
		if err != nil {
			return nil, err
		}
		if op == wsOpText {
			return payload, nil
		}
	}
}

// ReadMessage reads the next complete data message (text or binary),
// reassembling RFC 6455 fragmented frames and transparently handling
// interleaved Ping, Pong, and Close control frames.
func (c *WSConn) ReadMessage() (byte, []byte, error) {
	var (
		assembling bool
		fragOp     byte
		fragBuf    []byte
	)

	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}

		// Control frames (0x8..0xF) may arrive between fragments of a data message.
		if op >= 0x8 {
			switch op {
			case wsOpPing:
				_ = c.writeFrame(wsOpPong, payload)
				continue
			case wsOpPong:
				continue
			case wsOpClose:
				var code uint16
				var reason string
				if len(payload) == 1 {
					return 0, nil, errors.New("browser/ws: invalid 1-byte close frame")
				}
				if len(payload) >= 2 {
					code = binary.BigEndian.Uint16(payload[:2])
					reason = string(payload[2:])
				}
				_ = c.WriteClose(wsCloseNormalClosure, "")
				return 0, nil, &WSCloseError{Code: code, Reason: reason}
			default:
				return 0, nil, fmt.Errorf("browser/ws: unsupported control opcode 0x%x", op)
			}
		}

		if !assembling {
			if op == wsOpContinuation {
				return 0, nil, errors.New("browser/ws: unexpected continuation frame")
			}
			if op != wsOpText && op != wsOpBinary {
				return 0, nil, fmt.Errorf("browser/ws: unsupported data opcode 0x%x", op)
			}
			if fin {
				return op, payload, nil
			}
			assembling = true
			fragOp = op
			fragBuf = append(fragBuf[:0], payload...)
			continue
		}

		// Currently assembling a fragmented message.
		if op != wsOpContinuation {
			return 0, nil, fmt.Errorf("browser/ws: expected continuation frame, got opcode 0x%x", op)
		}
		if uint64(len(fragBuf))+uint64(len(payload)) > c.maxPayload {
			return 0, nil, fmt.Errorf("browser/ws: fragmented message exceeds %d bytes", c.maxPayload)
		}
		fragBuf = append(fragBuf, payload...)
		if fin {
			return fragOp, fragBuf, nil
		}
	}
}

func (c *WSConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}

	fin = (hdr[0] & 0x80) != 0
	rsv := hdr[0] & 0x70
	if rsv != 0 {
		return false, 0, nil, fmt.Errorf("browser/ws: non-zero RSV bits 0x%x", rsv)
	}
	op = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	if masked {
		// RFC 6455 §5.1: server-to-client frames must not be masked.
		return false, 0, nil, errors.New("browser/ws: received masked frame from server")
	}

	plen := uint64(hdr[1] & 0x7F)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
		if plen&(1<<63) != 0 {
			return false, 0, nil, errors.New("browser/ws: invalid 64-bit frame length (MSB set)")
		}
	}

	if op >= 0x8 {
		if !fin {
			return false, 0, nil, errors.New("browser/ws: fragmented control frame")
		}
		if plen > 125 {
			return false, 0, nil, fmt.Errorf("browser/ws: control frame payload too large (%d)", plen)
		}
	}

	if plen > c.maxPayload {
		return false, 0, nil, fmt.Errorf("browser/ws: frame payload %d exceeds limit %d", plen, c.maxPayload)
	}

	if plen == 0 {
		return fin, op, nil, nil
	}

	payload = make([]byte, plen)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	return fin, op, payload, nil
}

func (c *WSConn) writeFrame(opcode byte, payload []byte) error {
	if opcode >= 0x8 && len(payload) > 125 {
		return fmt.Errorf("browser/ws: control frame payload too large (%d)", len(payload))
	}

	var maskKey [4]byte
	if _, err := io.ReadFull(rand.Reader, maskKey[:]); err != nil {
		return fmt.Errorf("browser/ws: mask entropy: %w", err)
	}

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F) // FIN=1
	n := len(payload)
	hdrLen := 2
	switch {
	case n <= 125:
		hdr[1] = 0x80 | byte(n) // MASK=1
	case n <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}
	copy(hdr[hdrLen:hdrLen+4], maskKey[:])
	hdrLen += 4

	frame := make([]byte, hdrLen+n)
	copy(frame[:hdrLen], hdr[:hdrLen])
	for i := 0; i < n; i++ {
		frame[hdrLen+i] = payload[i] ^ maskKey[i&3]
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.conn.Write(frame); err != nil {
		return err
	}
	return nil
}

func generateWSKey() (string, error) {
	var nonce [16]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(nonce[:]), nil
}

func computeWSAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

func headerContainsToken(values []string, want string) bool {
	for _, val := range values {
		for _, tok := range strings.Split(val, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), want) {
				return true
			}
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}
