package localipc

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLocalIPCRoundTrip(t *testing.T) {

	endpoint := filepath.Join(t.TempDir(), "runner.sock")
	roundTripEndpoint(t, endpoint)
}

func TestLocalIPCRoundTripLongEndpoint(t *testing.T) {

	endpoint := filepath.Join(t.TempDir(), "this", "is", "a", "very", "long", "endpoint", "path", "that", "exceeds",
		"the", "usual", "unix", "domain", "socket", "limit", "runner.sock")
	roundTripEndpoint(t, endpoint)
}

func roundTripEndpoint(t *testing.T, endpoint string) {
	t.Helper()
	listener, err := Listen(context.Background(), endpoint)
	require.NoError(t, err, "listen")
	defer listener.Close()
	t.Cleanup(func() { _ = Cleanup(endpoint) })
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			done <- err
			return
		}
		if line != "ping\n" {
			done <- &net.OpError{Op: "read", Err: unexpectedLineError(line)}
			return
		}
		_, err = conn.Write([]byte("pong\n"))
		done <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := Dial(ctx, endpoint)
	require.NoError(t, err, "dial")
	_, err = conn.Write([]byte("ping\n"))
	require.NoError(t, err, "write")
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err, "read")
	require.Equal(t, "pong\n", line, "line")
	require.NoError(t, conn.Close(), "close conn")
	require.NoError(t, <-done, "server")
}

type unexpectedLineError string

func (e unexpectedLineError) Error() string {
	return "unexpected line: " + string(e)
}
