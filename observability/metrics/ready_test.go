package metrics

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadyAllCallsChecksInOrder(t *testing.T) {
	var calls []string
	ready := ReadyAll(
		func(context.Context) error {
			calls = append(calls, "db")
			return nil
		},
		func(context.Context) error {
			calls = append(calls, "redis")
			return nil
		},
	)

	require.NoError(t, ready(context.Background()), "ready error")
	if len(calls) != 2 || calls[0] != "db" || calls[1] != "redis" {
		t.Fatalf("calls = %v, want db then redis", calls)
	}
}

func TestReadyAllReturnsFirstFailure(t *testing.T) {
	dbErr := errors.New("db unavailable")
	calledRedis := false
	ready := ReadyAll(
		func(context.Context) error {
			return dbErr
		},
		func(context.Context) error {
			calledRedis = true
			return nil
		},
	)

	require.ErrorIs(t, ready(context.Background()), dbErr, "ready error")
	require.False(t, calledRedis, "redis check ran after db failure")
}

func TestReadyAllReturnsRedisFailure(t *testing.T) {
	redisErr := errors.New("redis unavailable")
	ready := ReadyAll(
		func(context.Context) error {
			return nil
		},
		func(context.Context) error {
			return redisErr
		},
	)

	require.ErrorIs(t, ready(context.Background()), redisErr, "ready error")
}
