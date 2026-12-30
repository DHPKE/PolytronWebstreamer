package main

// WebSocket (RFC 6455), the server's side: as much as the NMOS control
// protocol needs. No extensions, and only text.

import (
	"bufio"
	"cmp"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	wsMost    = 64 << 10         // the largest message that is taken
	wsPing    = 25 * time.Second // so that a peer that is gone is noticed
	wsSilence = 3 * wsPing
	wsWrite   = 10 * time.Second
)

const (
	wsText   = 1
	wsClose  = 8
	wsPinged = 9
	wsPong   = 10
)

type webSocket struct {
	conn  net.Conn
	r     *bufio.Reader
	small chan []byte // frames that must not wait: whoever does not read them is dropped
	large chan []byte // answers: the reader waits until they are on their way
	over  chan struct{}
	once  sync.Once
	last  []byte // the frame that closes the connection
}

func hasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// openWebSocket takes over a request that asks for a WebSocket. After an error
// the request can still be answered, unless it says errHijacked.
func openWebSocket(w http.ResponseWriter, r *http.Request) (*webSocket, error) {
	if r.Method != http.MethodGet {
		return nil, refuse(http.StatusMethodNotAllowed, "Method Not Allowed")
	}
	if !hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", "websocket") || r.Header.Get("Sec-WebSocket-Version") != "13" {
		w.Header().Set("Upgrade", "websocket")
		w.Header().Set("Sec-WebSocket-Version", "13")
		return nil, refuse(http.StatusUpgradeRequired, "this is a WebSocket")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 16 {
		return nil, refuse(http.StatusBadRequest, "Sec-WebSocket-Key is not right")
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Time{}) // the server's own ones are for requests
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	s := &webSocket{conn: conn, r: rw.Reader, small: make(chan []byte, 256), large: make(chan []byte), over: make(chan struct{})}
	conn.SetWriteDeadline(time.Now().Add(wsWrite))
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(sum[:])); err != nil {
		conn.Close()
		return nil, errHijacked
	}
	go s.write()
	return s, nil
}

var errHijacked = errors.New("the connection ended")

func wsFrame(kind byte, data []byte) []byte {
	b := []byte{0x80 | kind}
	switch n := len(data); {
	case n < 126:
		b = append(b, byte(n))
	case n < 1<<16:
		b = binary.BigEndian.AppendUint16(append(b, 126), uint16(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 127), uint64(n))
	}
	return append(b, data...)
}

// write is the only one that writes to the connection, and closes it.
func (s *webSocket) write() {
	defer s.conn.Close()
	tick := time.NewTicker(wsPing)
	defer tick.Stop()
	for {
		var b []byte
		select {
		case b = <-s.small:
		case b = <-s.large:
		case <-tick.C:
			b = wsFrame(wsPinged, nil)
		case <-s.over:
			s.conn.SetWriteDeadline(time.Now().Add(time.Second))
			s.conn.Write(s.last)
			return
		}
		s.conn.SetWriteDeadline(time.Now().Add(wsWrite))
		if _, err := s.conn.Write(b); err != nil {
			s.end(1006, "")
			return
		}
	}
}

// end closes the connection. Only the first reason is told.
func (s *webSocket) end(code int, why string) {
	s.once.Do(func() {
		if code != 1006 { // that one is never sent
			s.last = wsFrame(wsClose, append(binary.BigEndian.AppendUint16(nil, uint16(code)), why...))
		}
		close(s.over)
	})
}

// tell sends a message without waiting.
func (s *webSocket) tell(text []byte) { s.push(wsFrame(wsText, text)) }

func (s *webSocket) push(frame []byte) {
	select {
	case s.small <- frame:
	default:
		s.end(1008, "the messages are not read")
	}
}

// answer sends a message and waits until the ones before it are gone.
func (s *webSocket) answer(text []byte) {
	select {
	case s.large <- wsFrame(wsText, text):
	case <-s.over:
	}
}

// read gives the next message. After an error the connection is over.
func (s *webSocket) read() ([]byte, error) {
	b, code, err := s.message()
	if err != nil {
		s.end(code, err.Error())
	}
	select {
	case <-s.over: // what still arrives counts no more: the token may have expired
		return nil, cmp.Or(err, net.ErrClosed)
	default:
		return b, err
	}
}

func (s *webSocket) message() (text []byte, code int, err error) {
	bad := func(code int, why string) ([]byte, int, error) { return nil, code, errors.New(why) }
	begun := false
	for {
		s.conn.SetReadDeadline(time.Now().Add(wsSilence))
		var h [14]byte
		if _, err := io.ReadFull(s.r, h[:2]); err != nil {
			return nil, 1006, err
		}
		last, kind, size := h[0]&0x80 != 0, h[0]&0x0f, uint64(h[1]&0x7f)
		if h[0]&0x70 != 0 || h[1]&0x80 == 0 {
			return bad(1002, "this frame is not right")
		}
		more := map[uint64]int{126: 2, 127: 8}[size]
		if _, err := io.ReadFull(s.r, h[2:2+more+4]); err != nil {
			return nil, 1006, err
		}
		switch more {
		case 2:
			size = uint64(binary.BigEndian.Uint16(h[2:]))
		case 8:
			size = binary.BigEndian.Uint64(h[2:])
		}
		control := kind >= wsClose
		if control && (size > 125 || !last) {
			return bad(1002, "this frame is not right")
		}
		if size > wsMost || !control && size+uint64(len(text)) > wsMost {
			return bad(1009, "the message is too large")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(s.r, data); err != nil {
			return nil, 1006, err
		}
		for i := range data {
			data[i] ^= h[2+more+i%4]
		}
		switch kind {
		case wsPinged:
			s.push(wsFrame(wsPong, data))
			continue
		case wsPong:
			continue
		case wsClose:
			return bad(1000, "")
		case wsText, 0:
			if (kind == 0) != begun {
				return bad(1002, "this frame is not right")
			}
		case 2:
			return bad(1003, "only text is understood")
		default:
			return bad(1002, "this frame is not right")
		}
		begun = true
		if text = append(text, data...); last {
			if !utf8.Valid(text) {
				return bad(1007, "this is no UTF-8")
			}
			return text, 0, nil
		}
	}
}
