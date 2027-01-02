package redistore_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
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

func TestSubscribeCancelsWhileAckIsWithheld(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen")
	t.Cleanup(func() { _ = listener.Close() })

	subscribed := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveStalledSubscribe(conn, subscribed)
		}
	}()

	client, err := redistore.NewWithTimeout("redis://"+listener.Addr().String(), 5*time.Second)
	require.NoError(t, err, "create client")
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, subErr := client.Subscribe(ctx, "omnara:test", nil, func(context.Context, string, []byte) {})
		done <- subErr
	}()

	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SUBSCRIBE command")
	}

	started := time.Now()
	cancel()
	select {
	case subErr := <-done:
		require.ErrorIs(t, subErr, context.Canceled)
		require.Less(t, time.Since(started), time.Second)
	case <-time.After(2 * time.Second):
		t.Fatal("Subscribe did not return after context cancellation")
	}
}

func serveStalledSubscribe(conn net.Conn, subscribed chan<- struct{}) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		cmd, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		if len(cmd) == 0 {
			continue
		}
		switch strings.ToUpper(cmd[0]) {
		case "HELLO":
			_, _ = conn.Write([]byte("-ERR unknown command\r\n"))
		case "CLIENT":
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "SUBSCRIBE":
			select {
			case subscribed <- struct{}{}:
			default:
			}
			_, _ = io.Copy(io.Discard, reader)
			return
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for range count {
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		header = strings.TrimRight(header, "\r\n")
		length, err := strconv.Atoi(strings.TrimPrefix(header, "$"))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:length]))
	}
	return args, nil
}
