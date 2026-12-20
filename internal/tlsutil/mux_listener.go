package tlsutil

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type peekedConn struct {
	net.Conn
	first byte
	used  bool
}

func (c *peekedConn) Read(p []byte) (int, error) {
	if !c.used {
		if len(p) == 0 {
			return 0, nil
		}
		p[0] = c.first
		c.used = true
		if len(p) == 1 {
			return 1, nil
		}
		n, err := c.Conn.Read(p[1:])
		return n + 1, err
	}
	return c.Conn.Read(p)
}

type chanListener struct {
	ch   chan net.Conn
	addr net.Addr
	done chan struct{}
	once sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// MuxListener splits a single TCP listener into plain HTTP and TLS listeners by peeking the first byte.
type MuxListener struct {
	base      net.Listener
	enabledFn func() bool
	httpLn    *chanListener
	tlsLn     *chanListener
	done      chan struct{}
	closeOnce sync.Once
}

// NewMuxListener starts routing incoming connections to HTTP() or TLS().
func NewMuxListener(base net.Listener, enabledFn func() bool) *MuxListener {
	m := &MuxListener{
		base:      base,
		enabledFn: enabledFn,
		httpLn:    &chanListener{ch: make(chan net.Conn, 64), addr: base.Addr(), done: make(chan struct{})},
		tlsLn:     &chanListener{ch: make(chan net.Conn, 64), addr: base.Addr(), done: make(chan struct{})},
		done:      make(chan struct{}),
	}
	go m.serve()
	return m
}

func (m *MuxListener) HTTP() net.Listener { return m.httpLn }
func (m *MuxListener) TLS() net.Listener  { return m.tlsLn }

func (m *MuxListener) Close() error {
	var err error
	m.closeOnce.Do(func() {
		close(m.done)
		err = m.base.Close()
	})
	return err
}

func (m *MuxListener) serve() {
	defer func() {
		_ = m.httpLn.Close()
		_ = m.tlsLn.Close()
	}()
	for {
		conn, err := m.base.Accept()
		if err != nil {
			return
		}
		go m.dispatch(conn)
	}
}

func (m *MuxListener) dispatch(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var b [1]byte
	n, err := io.ReadFull(conn, b[:])
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil || n == 0 {
		_ = conn.Close()
		return
	}
	pc := &peekedConn{Conn: conn, first: b[0]}
	target := m.httpLn
	if m.enabledFn != nil && m.enabledFn() && b[0] == 0x16 {
		target = m.tlsLn
	}
	select {
	case target.ch <- pc:
	case <-target.done:
		_ = conn.Close()
	case <-m.done:
		_ = conn.Close()
	}
}

// WrapHTTPWithRedirect redirects plain HTTP requests to HTTPS when mgr.Enabled() is true.
// When HTTPS is disabled, requests pass straight through to next (live toggle, no restart needed).
func WrapHTTPWithRedirect(mgr *Manager, port string, isOnlineFn func() bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mgr == nil || !mgr.Enabled() || r.TLS != nil {
			next.ServeHTTP(w, r)
			return
		}
		host := strings.TrimSpace(r.Host)
		if d := mgr.ActiveTrustedDomain(); d != "" && (isOnlineFn == nil || isOnlineFn()) {
			host = net.JoinHostPort(d, port)
		} else if _, _, err := net.SplitHostPort(host); err != nil {
			host = net.JoinHostPort(strings.Trim(host, "[]"), port)
		}
		code := http.StatusFound
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			code = http.StatusTemporaryRedirect
		}
		http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), code)
	})
}
