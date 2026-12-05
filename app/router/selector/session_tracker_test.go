// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package selector

import (
	"context"
	"testing"

	"github.com/5vnetwork/vx-core/app/dispatcher"
	"github.com/5vnetwork/vx-core/common/errors"
	"github.com/5vnetwork/vx-core/common/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelector_Load_InterruptsRemovedHandlers(t *testing.T) {
	tracker := dispatcher.NewSessionTracker()
	ctxKeep, cancelKeep := context.WithCancelCause(context.Background())
	ctxDrop, cancelDrop := context.WithCancelCause(context.Background())
	tracker.Track("test-selector", "handler1", session.ID(1), cancelKeep)
	tracker.Track("test-selector", "handler2", session.ID(2), cancelDrop)

	filter1 := NewMockFilter()
	filter1.AddMockHandler("handler1", 100, 50, 1, 1)
	filter1.AddMockHandler("handler2", 200, 60, 1, 1)

	sel := newSelector(selectorConfig{
		Tag:                "test-selector",
		Strategy:           &allStrategy{},
		Filter:             filter1,
		Balancer:           NewMockBalancer(),
		Tester:             NewMockTester(),
		SessionInterrupter: tracker,
	})
	sel.Load()
	assert.NoError(t, ctxKeep.Err())
	assert.NoError(t, ctxDrop.Err())

	filter2 := NewMockFilter()
	filter2.AddMockHandler("handler1", 100, 50, 1, 1)
	sel.UpdateFilter(filter2)

	assert.NoError(t, ctxKeep.Err())
	require.Error(t, ctxDrop.Err())
	assert.ErrorIs(t, context.Cause(ctxDrop), errors.ErrHandlerFilteredOut)
}

func TestSelector_SetHandlers_DoesNotInterrupt(t *testing.T) {
	tracker := dispatcher.NewSessionTracker()
	ctx, cancel := context.WithCancelCause(context.Background())
	tracker.Track("test-selector", "handler1", session.ID(1), cancel)

	filter := NewMockFilter()
	filter.AddMockHandler("handler1", 100, 50, 1, 1)
	filter.AddMockHandler("handler2", 200, 60, 1, 1)

	sel := newSelector(selectorConfig{
		Tag:                "test-selector",
		Strategy:           &allStrategy{},
		Filter:             filter,
		Balancer:           NewMockBalancer(),
		Tester:             NewMockTester(),
		SessionInterrupter: tracker,
	})
	sel.Load()
	require.NoError(t, ctx.Err())

	sel.SetHandlers()
	assert.NoError(t, ctx.Err())
}
