// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package dispatcher

import (
	"context"
	"sync"

	"github.com/5vnetwork/vx-core/common/errors"
	"github.com/5vnetwork/vx-core/common/session"
)

// SessionTracker tracks live selector-routed sessions by outbound tag so they
// can be interrupted when a selector's filtered handler set changes.
type SessionTracker struct {
	mu sync.Mutex
	// selectorTag -> outboundTag -> sessionID -> cancel
	sessions map[string]map[string]map[session.ID]context.CancelCauseFunc
}

func NewSessionTracker() *SessionTracker {
	return &SessionTracker{
		sessions: make(map[string]map[string]map[session.ID]context.CancelCauseFunc),
	}
}

func (t *SessionTracker) Track(selectorTag, outboundTag string, id session.ID, cancel context.CancelCauseFunc) {
	if t == nil || selectorTag == "" || outboundTag == "" || cancel == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	byOutbound, ok := t.sessions[selectorTag]
	if !ok {
		byOutbound = make(map[string]map[session.ID]context.CancelCauseFunc)
		t.sessions[selectorTag] = byOutbound
	}
	byID, ok := byOutbound[outboundTag]
	if !ok {
		byID = make(map[session.ID]context.CancelCauseFunc)
		byOutbound[outboundTag] = byID
	}
	byID[id] = cancel
}

func (t *SessionTracker) Untrack(selectorTag, outboundTag string, id session.ID) {
	if t == nil || selectorTag == "" || outboundTag == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	byOutbound, ok := t.sessions[selectorTag]
	if !ok {
		return
	}
	byID, ok := byOutbound[outboundTag]
	if !ok {
		return
	}
	delete(byID, id)
	if len(byID) == 0 {
		delete(byOutbound, outboundTag)
	}
	if len(byOutbound) == 0 {
		delete(t.sessions, selectorTag)
	}
}

// InterruptExcept cancels sessions for selectorTag whose outbound tag is not in allowed.
func (t *SessionTracker) InterruptExcept(selectorTag string, allowed map[string]struct{}) {
	if t == nil || selectorTag == "" {
		return
	}
	t.mu.Lock()
	byOutbound, ok := t.sessions[selectorTag]
	if !ok {
		t.mu.Unlock()
		return
	}
	var toCancel []context.CancelCauseFunc
	for outboundTag, byID := range byOutbound {
		if _, keep := allowed[outboundTag]; keep {
			continue
		}
		for id, cancel := range byID {
			toCancel = append(toCancel, cancel)
			delete(byID, id)
		}
		delete(byOutbound, outboundTag)
	}
	if len(byOutbound) == 0 {
		delete(t.sessions, selectorTag)
	}
	t.mu.Unlock()

	for _, cancel := range toCancel {
		cancel(errors.ErrHandlerFilteredOut)
	}
}

// InterruptAll cancels every tracked session for the given selector.
func (t *SessionTracker) InterruptAll(selectorTag string) {
	if t == nil || selectorTag == "" {
		return
	}
	t.mu.Lock()
	byOutbound, ok := t.sessions[selectorTag]
	if !ok {
		t.mu.Unlock()
		return
	}
	var toCancel []context.CancelCauseFunc
	for outboundTag, byID := range byOutbound {
		for id, cancel := range byID {
			toCancel = append(toCancel, cancel)
			delete(byID, id)
		}
		delete(byOutbound, outboundTag)
	}
	delete(t.sessions, selectorTag)
	t.mu.Unlock()

	for _, cancel := range toCancel {
		cancel(errors.ErrHandlerFilteredOut)
	}
}
