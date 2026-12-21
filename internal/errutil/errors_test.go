package errutil

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOnlyMatches(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "direct", err: context.Canceled, want: true},
		{name: "wrapped", err: fmt.Errorf("query: %w", context.Canceled), want: true},
		{name: "joined", err: errors.Join(context.Canceled, context.Canceled), want: true},
		{name: "mixed", err: errors.Join(context.Canceled, errors.New("connection refused"))},
		{name: "unrelated", err: errors.New("connection refused")},
		{name: "nil"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, OnlyMatches(test.err, context.Canceled), "OnlyMatches(%v", test.err)
		})
	}
}
