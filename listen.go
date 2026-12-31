package main

// The web interface's connections. A device in the network that opens more and
// more of them, or stops reading in the middle of an answer, must not use up
// what the others need.

import (
	"io"
	"net"
	"sync"
	"time"
)

// A client that takes nothing for this long is gone, whatever its network says.
const writeLimit = 2 * time.Minute

type fairListener struct {
	net.Listener
	most int // connections from one address

	mu    sync.Mutex
	count map[string]int
}

// newFairListener leaves room for eight addresses that take all they get.
// There are that many so that a proxy or a router with hundreds of viewers
// behind one address does not notice.
func newFairListener(l net.Listener) *fairListener {
	_, limit := openFiles()
	return &fairListener{Listener: l, most: max(64, limit/8), count: map[string]int{}}
}

func (l *fairListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tcp, ok := c.(*net.TCPConn)
		if !ok {
			return c, nil
		}
		ip, _, _ := net.SplitHostPort(c.RemoteAddr().String())
		if isLoopback(c.RemoteAddr().String()) { // this server's own check, or a proxy on this machine
			return &fairConn{TCPConn: tcp, done: func() {}}, nil
		}
		l.mu.Lock()
		full := l.count[ip] >= l.most
		if !full {
			l.count[ip]++
		}
		l.mu.Unlock()
		if full {
			calmLog.print("web interface", ip+" has too many connections, new ones are refused")
			c.Close()
			continue
		}
		return &fairConn{TCPConn: tcp, done: sync.OnceFunc(func() { l.release(ip) })}, nil
	}
}

func (l *fairListener) release(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.count[ip]--; l.count[ip] <= 0 {
		delete(l.count, ip)
	}
}

type fairConn struct {
	*net.TCPConn
	done func()
}

func (c *fairConn) Write(b []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(writeLimit))
	return c.TCPConn.Write(b)
}

// ReadFrom keeps the time limit, which the one of TCPConn does not know.
func (c *fairConn) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{c}, r)
}

func (c *fairConn) Close() error {
	c.done()
	return c.TCPConn.Close()
}
