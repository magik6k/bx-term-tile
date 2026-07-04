package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

// Minimal RFC 6455 WebSocket implementation (no external deps). Server→client
// frames are unmasked; client→server frames are masked (we unmask on read).

const (
	opContinuation byte = 0x0
	opText         byte = 0x1
	opBinary       byte = 0x2
	opClose        byte = 0x8
	opPing         byte = 0x9
	opPong         byte = 0xA
)

var wsGUID = []byte("258EAFA5-E914-47DA-95CA-C5AB0DC85B11")

type wsConn struct {
	rw   *bufio.ReadWriter
	conn net.Conn
	mu   sync.Mutex // serializes frame writes
	once sync.Once  // single close
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.rw.Write(makeFrame(opcode, payload)); err != nil {
		return err
	}
	return c.rw.Flush()
}

func (c *wsConn) writeBinary(p []byte) error { return c.writeFrame(opBinary, p) }

func (c *wsConn) writeText(s string) { _ = c.writeFrame(opText, []byte(s)) }

func (c *wsConn) readFrame() (byte, []byte, error) { return readFrame(c.rw) }

func (c *wsConn) Close() error {
	c.once.Do(func() { _ = c.conn.Close() })
	return nil
}

func wsIsUpgrade(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Upgrade")), "websocket") &&
		r.Header.Get("Sec-WebSocket-Key") != ""
}

// wsUpgrade performs the handshake and returns a framed connection. The
// caller owns the connection and must Close it.
func wsUpgrade(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("server does not support hijack")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(append([]byte(key), wsGUID...))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n" +
		"\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{rw: rw, conn: conn}, nil
}

// makeFrame builds a single FIN frame (server→client, unmasked).
func makeFrame(opcode byte, payload []byte) []byte {
	l := len(payload)
	var b []byte
	switch {
	case l < 126:
		b = make([]byte, 0, 2+l)
		b = append(b, 0x80|opcode, byte(l))
	case l < 65536:
		b = make([]byte, 0, 4+l)
		b = append(b, 0x80|opcode, 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(l))
		b = append(b, ext[:]...)
	default:
		b = make([]byte, 0, 10+l)
		b = append(b, 0x80|opcode, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(l))
		b = append(b, ext[:]...)
	}
	return append(b, payload...)
}

// readFrame reads one (unfragmented) frame from the client. Client frames are
// masked; the payload is returned unmasked.
func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	l := int(hdr[1] & 0x7f)
	if l == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		l = int(binary.BigEndian.Uint16(ext[:]))
	} else if l == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		l = int(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, l)
	if l > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
	}
	return opcode, payload, nil
}
