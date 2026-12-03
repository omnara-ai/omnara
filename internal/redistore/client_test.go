package redistore_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/redistore"
	"github.com/stretchr/testify/require"
)

func TestNewWithTimeoutBoundsUnresponsiveRedis(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen")
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		var conns []net.Conn
		for {
			conn, err := listener.Accept()
			if err != nil {
				for _, conn := range conns {
					_ = conn.Close()
				}
				return
			}
			conns = append(conns, conn)
		}
	}()
	client, err := redistore.NewWithTimeout("redis://"+listener.Addr().String(), 50*time.Millisecond)
	require.NoError(t, err, "create client")
	t.Cleanup(func() { _ = client.Close() })

	started := time.Now()
	_, err = client.EvalInt(context.Background(), "return 1", nil)
	require.Error(t, err, "eval against an unresponsive server succeeded")
	require.LessOrEqual(t, time.Since(started), time.Second, "eval took")
}
