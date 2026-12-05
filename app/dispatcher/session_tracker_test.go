// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package dispatcher

import (
	"context"
	"testing"

	"github.com/5vnetwork/vx-core/common/errors"
	"github.com/5vnetwork/vx-core/common/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionTracker_InterruptExcept(t *testing.T) {
	tracker := NewSessionTracker()

	ctxA, cancelA := context.WithCancelCause(context.Background())
	ctxB, cancelB := context.WithCancelCause(context.Background())
	tracker.Track("proxy", "handler-a", session.ID(1), cancelA)
	tracker.Track("proxy", "handler-b", session.ID(2), cancelB)

	tracker.InterruptExcept("proxy", map[string]struct{}{"handler-a": {}})

	require.Error(t, ctxB.Err())
	assert.ErrorIs(t, context.Cause(ctxB), errors.ErrHandlerFilteredOut)
	assert.NoError(t, ctxA.Err())

	tracker.Untrack("proxy", "handler-b", session.ID(2))
	tracker.Untrack("proxy", "handler-a", session.ID(1))
	assert.NoError(t, ctxA.Err())
}

func TestSessionTracker_UntrackIdempotent(t *testing.T) {
	tracker := NewSessionTracker()
	_, cancel := context.WithCancelCause(context.Background())
	tracker.Track("proxy", "handler-a", session.ID(1), cancel)

	tracker.Untrack("proxy", "handler-a", session.ID(1))
	tracker.Untrack("proxy", "handler-a", session.ID(1))
	tracker.Untrack("proxy", "missing", session.ID(99))
	tracker.Untrack("", "handler-a", session.ID(1))
}

func TestSessionTracker_InterruptAll(t *testing.T) {
	tracker := NewSessionTracker()

	ctxA, cancelA := context.WithCancelCause(context.Background())
	ctxB, cancelB := context.WithCancelCause(context.Background())
	tracker.Track("proxy", "handler-a", session.ID(1), cancelA)
	tracker.Track("proxy", "handler-b", session.ID(2), cancelB)

	tracker.InterruptAll("proxy")

	assert.ErrorIs(t, context.Cause(ctxA), errors.ErrHandlerFilteredOut)
	assert.ErrorIs(t, context.Cause(ctxB), errors.ErrHandlerFilteredOut)
}

func TestSessionTracker_NilSafe(t *testing.T) {
	var tracker *SessionTracker
	tracker.Track("proxy", "a", 1, func(error) {})
	tracker.Untrack("proxy", "a", 1)
	tracker.InterruptExcept("proxy", nil)
	tracker.InterruptAll("proxy")
}
