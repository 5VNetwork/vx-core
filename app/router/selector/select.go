// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package selector

import (
	"context"

	"github.com/5vnetwork/vx-core/common/session"
	"github.com/5vnetwork/vx-core/i"
	"github.com/rs/zerolog/log"
)

type HandlerErrorChangeSubject interface {
	AddHandlerErrorObserver(observer i.HandlerErrorObserver)
	RemoveHandlerErrorObserver(observer i.HandlerErrorObserver)
}

type Tester interface {
	// test speed with given size and retry
	TestSpeed(ctx context.Context, outbound i.Outbound, size uint32, retry bool) int64
	TestUsable(ctx context.Context, outbound i.Outbound, retry bool) bool
	TestIPv6(context.Context, i.Outbound) bool
	TestPing(context.Context, i.Outbound) int
}

type OutHandler interface {
	GetHandler() (i.Outbound, error)
	Name() string
	GetOk() int
	SetOk(ok int)
	GetPing() int
	SetPing(ping int)
	GetSpeed() int
	SetSpeed(speed int)
	GetSupport6() int
	SetSupport6(support6 int)
}

type handler struct {
	i.Outbound
	OutHandler
}

func (h *handler) GetHandler() (i.Outbound, error) {
	return h, nil
}
func (h *handler) Support6() bool {
	if handlerWithSupport6Info, yes := h.Outbound.(i.HandlerWith6Info); yes {
		return handlerWithSupport6Info.Support6()
	}
	return h.GetSupport6() > 0
}

// Stats holds probe metrics for an OutHandler implementation.
type Stats struct {
	Ok       int
	Ping     int
	Speed    int
	Support6 int
}

func (o *Stats) GetSupport6() int {
	return o.Support6
}

func (o *Stats) SetSupport6(support6 int) {
	o.Support6 = support6
}

func (o *Stats) GetSpeed() int {
	return o.Speed
}

func (o *Stats) SetSpeed(speed int) {
	o.Speed = speed
}

func (o *Stats) GetPing() int {
	return o.Ping
}

func (o *Stats) SetPing(ping int) {
	o.Ping = ping
}

func (o *Stats) GetOk() int {
	return o.Ok
}

func (o *Stats) SetOk(ok int) {
	o.Ok = ok
}

func TestHandlerPing(ctx context.Context, s Tester, item OutHandler) {
	logger := log.With().Uint32("sid", uint32(session.NewID())).
		Str("handler", item.Name()).Logger()
	logger.Debug().Msg("test ping start")
	ctx = logger.WithContext(ctx)

	oh, err := item.GetHandler()
	if err != nil {
		logger.Error().Err(err).Msg("failed to get handler")
		return
	}
	ping := s.TestPing(ctx, oh)
	item.SetPing(ping)
	item.SetOk(ping)
	logger.Debug().Int("ping", ping).Msg("test ping result")
}

func TestHandler6(ctx context.Context, s Tester, item OutHandler) {
	logger := log.With().Uint32("sid", uint32(session.NewID())).
		Str("handler", item.Name()).Logger()
	logger.Debug().Msg("test 6 start")
	ctx = logger.WithContext(ctx)

	h, err := item.GetHandler()
	if err != nil {
		logger.Error().Err(err).Msg("failed to get handler")
		return
	}
	if h == nil {
		logger.Fatal().Any("item", item).Msg("handler is nil")
		return
	}
	ok := s.TestIPv6(ctx, h)
	if ok {
		item.SetSupport6(1)
		item.SetOk(1)
	} else {
		item.SetSupport6(-1)
	}
	logger.Debug().Bool("yes", ok).Msg("ipv6 test done")
}

// used to test unusable handlers
func TestHandlerUsable(ctx context.Context, s Tester, item OutHandler) {
	logger := log.With().Uint32("sid", uint32(session.NewID())).
		Str("handler", item.Name()).Logger()
	logger.Debug().Msg("usable test start")
	ctx = logger.WithContext(ctx)

	oh, err := item.GetHandler()
	if err != nil {
		logger.Error().Err(err).Msg("failed to get handler")
		return
	}
	usable := s.TestUsable(ctx, oh, false)
	if usable {
		item.SetOk(1)
		if item.GetPing() < 0 {
			item.SetPing(0)
		}
		if item.GetSpeed() < 0 {
			item.SetSpeed(0)
		}
	} else {
		item.SetOk(-1)
		// item.SetSpeed(-1)
		// item.SetPing(-1)
	}
	logger.Debug().Bool("usable", usable).Msg("usable test result")
}

func TestHandlerSpeed(ctx context.Context, s Tester, item OutHandler, size uint32) {
	logger := log.With().Uint32("sid", uint32(session.NewID())).
		Str("handler", item.Name()).Logger()
	logger.Debug().Msg("speed test start")
	ctx = logger.WithContext(ctx)

	oh, err := item.GetHandler()
	if err != nil {
		logger.Error().Err(err).Msg("failed to get handler")
		return
	}
	speed := s.TestSpeed(ctx, oh, size, false)
	if speed <= 0 {
		// item.SetSpeed(-1)
		item.SetOk(-1)
	} else {
		item.SetSpeed(int(speed))
		item.SetOk(int(speed))
	}
	logger.Debug().Int64("speed", speed).Msg("speed test result")
}
