package server

import (
	"context"
	"errors"
	"net"
	"sync"

	"github.com/tilt-dev/tilt-apiserver/pkg/server/apiserver"
)

// ProvideMemConn creates an in-memory network for the apiserver.
//
// Listen and Dial on the same address connect to each other.
// The network argument is ignored.
func ProvideMemConn() apiserver.ConnProvider {
	return &memConnProvider{listeners: map[string]*memListener{}}
}

type memConnProvider struct {
	mu        sync.Mutex
	listeners map[string]*memListener
}

func (p *memConnProvider) Listen(network, address string) (net.Listener, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := p.listeners[address]; ok {
		return nil, memOpError("listen", address, errors.New("address already in use"))
	}

	l := &memListener{
		provider: p,
		addr:     memAddr(address),
		conns:    make(chan net.Conn),
		done:     make(chan struct{}),
	}
	p.listeners[address] = l
	return l, nil
}

func (p *memConnProvider) Dial(network, address string) (net.Conn, error) {
	return p.DialContext(context.Background(), network, address)
}

// DialContext blocks until the listener accepts the connection,
// the listener closes, or the context is done.
func (p *memConnProvider) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	p.mu.Lock()
	l := p.listeners[address]
	p.mu.Unlock()

	if l == nil {
		return nil, memOpError("dial", address, errors.New("connection refused"))
	}

	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		_ = client.Close()
		_ = server.Close()
		return nil, memOpError("dial", address, errors.New("connection refused"))
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, memOpError("dial", address, ctx.Err())
	}
}

type memListener struct {
	provider *memConnProvider
	addr     memAddr
	conns    chan net.Conn
	done     chan struct{}
	once     sync.Once
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, memOpError("accept", string(l.addr), net.ErrClosed)
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() {
		close(l.done)

		p := l.provider
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.listeners[string(l.addr)] == l {
			delete(p.listeners, string(l.addr))
		}
	})
	return nil
}

func (l *memListener) Addr() net.Addr {
	return l.addr
}

type memAddr string

func (a memAddr) Network() string { return "mem" }
func (a memAddr) String() string  { return string(a) }

func memOpError(op, address string, err error) error {
	return &net.OpError{Op: op, Net: "mem", Addr: memAddr(address), Err: err}
}
