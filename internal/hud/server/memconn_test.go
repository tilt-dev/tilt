package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemConnDialAccept(t *testing.T) {
	p := ProvideMemConn()
	l, err := p.Listen("tcp", "localhost:1")
	require.NoError(t, err)
	defer l.Close()

	go func() {
		c, err := l.Accept()
		if err == nil {
			_, _ = c.Write([]byte("hi"))
			_ = c.Close()
		}
	}()

	c, err := p.DialContext(context.Background(), "tcp", "localhost:1")
	require.NoError(t, err)
	buf := make([]byte, 2)
	_, err = c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "hi", string(buf))
}

func TestMemConnDialUnknownAddress(t *testing.T) {
	p := ProvideMemConn()
	_, err := p.DialContext(context.Background(), "tcp", "localhost:1")
	assert.ErrorContains(t, err, "connection refused")
}

// A dial that nobody accepts must not block the listener from closing.
func TestMemConnCloseWithPendingDial(t *testing.T) {
	p := ProvideMemConn()
	l, err := p.Listen("tcp", "localhost:1")
	require.NoError(t, err)

	dialErr := make(chan error)
	go func() {
		_, err := p.DialContext(context.Background(), "tcp", "localhost:1")
		dialErr <- err
	}()

	// Give the dial time to block.
	time.Sleep(10 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		_ = l.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("listener Close blocked on a pending dial")
	}

	select {
	case err := <-dialErr:
		assert.ErrorContains(t, err, "connection refused")
	case <-time.After(time.Second):
		t.Fatal("dial did not return after listener closed")
	}

	// The address is free again.
	l2, err := p.Listen("tcp", "localhost:1")
	require.NoError(t, err)
	_ = l2.Close()
}
