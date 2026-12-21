package agentexecution

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

type LockPlanError struct {
	Agents  []lifecyclelock.AgentRef
	claimed uuid.UUID
}

func (e *LockPlanError) Error() string {
	return fmt.Sprintf("%s: required agents %v", ErrLockPlan, e.Agents)
}
func (e *LockPlanError) Unwrap() error { return ErrLockPlan }

type lockPlanKey struct{}
type retryPlan struct {
	agents  []lifecyclelock.AgentRef
	claimed uuid.UUID
}

func Retry[T any](ctx context.Context, operation string, run func(context.Context) (T, error)) (T, error) {
	if _, nested := ctx.Value(lockPlanKey{}).(retryPlan); nested {
		return run(ctx)
	}
	return storeutil.RetryTransaction(ctx, operation, func() (T, error) {
		return replan(ctx, run)
	})
}

func (u *Unit) expandPlan(refs ...lifecyclelock.AgentRef) error {
	var held []lifecyclelock.AgentRef
	for _, h := range u.handles {
		if !h.created {
			held = append(held, h.route.ref())
		}
	}
	agents := mergeAgentRefs(held, refs)
	u.aborted = true
	return &LockPlanError{Agents: agents, claimed: u.claimedAgent}
}

func mergeAgentRefs(a, b []lifecyclelock.AgentRef) []lifecyclelock.AgentRef {
	refs := slices.Concat(a, b)
	slices.SortFunc(refs, lifecyclelock.CompareAgentRefs)
	return slices.Compact(refs)
}

func replan[T any](ctx context.Context, run func(context.Context) (T, error)) (T, error) {
	plan := retryPlan{}
	for attempt := 0; ; attempt++ {
		result, err := run(context.WithValue(ctx, lockPlanKey{}, plan))
		var missing *LockPlanError
		if !errors.As(err, &missing) || attempt == 7 || ctx.Err() != nil {
			return result, err
		}
		previous := len(plan.agents)
		plan.agents = mergeAgentRefs(plan.agents, missing.Agents)
		if len(plan.agents) == previous {
			return result, err
		}
		if missing.claimed != uuid.Nil {
			plan.claimed = missing.claimed
		}
	}
}
