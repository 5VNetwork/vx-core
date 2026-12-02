// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

//go:build windows

package nic

import (
	"errors"
	"fmt"
	"sync"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

// DefaultRouteMetricGuard keeps the physical default NIC's effective route
// metric above zero while a TUN interface owns a default route (0.0.0.0/0 or
// ::/0). Windows may recreate that physical default with metric 0 (DHCP,
// Wi-Fi reconnect, Automatic Metric); without this, it ties TUN at metric 0
// and traffic can bypass the tunnel.
type DefaultRouteMetricGuard struct {
	mu          sync.Mutex
	tunIdx      int
	guard4      bool
	guard6      bool
	unregisters []ChangeCallbackUnregister
}

func NewDefaultRouteMetricGuard(tunIdx int) *DefaultRouteMetricGuard {
	return &DefaultRouteMetricGuard{tunIdx: tunIdx}
}

// SetEnabled selects which address families to guard. Registers route and
// interface change callbacks while any family is enabled; unregisters when
// none are. Enforces immediately when enabling.
func (g *DefaultRouteMetricGuard) SetEnabled(v4, v6 bool) error {
	g.mu.Lock()
	g.guard4 = v4
	g.guard6 = v6
	tunIdx := g.tunIdx
	if !v4 && !v6 {
		err := g.unregisterLocked()
		g.mu.Unlock()
		return err
	}
	err := g.registerLocked()
	g.mu.Unlock()
	if err != nil {
		return err
	}
	g.enforce(tunIdx, v4, v6)
	return nil
}

func (g *DefaultRouteMetricGuard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.guard4 = false
	g.guard6 = false
	return g.unregisterLocked()
}

func (g *DefaultRouteMetricGuard) registerLocked() error {
	if len(g.unregisters) > 0 {
		return nil
	}
	cbr, err := winipcfg.RegisterRouteChangeCallback(func(_ winipcfg.MibNotificationType, route *winipcfg.MibIPforwardRow2) {
		if route != nil && route.DestinationPrefix.PrefixLength == 0 {
			g.onChange()
		}
	})
	if err != nil {
		return fmt.Errorf("failed to register route change callback: %w", err)
	}
	cbi, err := winipcfg.RegisterInterfaceChangeCallback(func(notificationType winipcfg.MibNotificationType, _ *winipcfg.MibIPInterfaceRow) {
		if notificationType == winipcfg.MibParameterNotification {
			g.onChange()
		}
	})
	if err != nil {
		_ = cbr.Unregister()
		return fmt.Errorf("failed to register interface change callback: %w", err)
	}
	g.unregisters = []ChangeCallbackUnregister{cbr, cbi}
	return nil
}

func (g *DefaultRouteMetricGuard) unregisterLocked() error {
	var err error
	for _, cb := range g.unregisters {
		err = errors.Join(err, cb.Unregister())
	}
	g.unregisters = nil
	return err
}

func (g *DefaultRouteMetricGuard) onChange() {
	g.mu.Lock()
	tunIdx := g.tunIdx
	v4, v6 := g.guard4, g.guard6
	g.mu.Unlock()
	g.enforce(tunIdx, v4, v6)
}

func (g *DefaultRouteMetricGuard) enforce(tunIdx int, v4, v6 bool) {
	if v4 {
		if err := EnsureDefaultRouteMetricAboveZero(windows.AF_INET, tunIdx); err != nil {
			log.Warn().Err(err).Msg("failed to raise default IPv4 NIC route metric")
		}
	}
	if v6 {
		if err := EnsureDefaultRouteMetricAboveZero(windows.AF_INET6, tunIdx); err != nil {
			log.Warn().Err(err).Msg("failed to raise default IPv6 NIC route metric")
		}
	}
}

// EnsureDefaultRouteMetricAboveZero finds the default NIC (excluding excludeIdx) and, if its
// default route has an effective metric of 0 (route + interface), raises the route metric so
// it no longer ties with a VPN default route that also uses metric 0.
func EnsureDefaultRouteMetricAboveZero(family winipcfg.AddressFamily, excludeIdx int) error {
	const raisedMetric uint32 = 25

	r, err := winipcfg.GetIPForwardTable2(family)
	if err != nil {
		return err
	}
	lowestMetric := ^uint32(0)
	var best *winipcfg.MibIPforwardRow2
	for i := range r {
		if r[i].DestinationPrefix.PrefixLength != 0 || r[i].InterfaceIndex == uint32(excludeIdx) {
			continue
		}
		ifrow, err := r[i].InterfaceLUID.Interface()
		if err != nil || ifrow.OperStatus != winipcfg.IfOperStatusUp {
			continue
		}
		iface, err := r[i].InterfaceLUID.IPInterface(family)
		if err != nil {
			continue
		}
		metric := r[i].Metric + iface.Metric
		if metric < lowestMetric {
			lowestMetric = metric
			best = &r[i]
		}
	}
	if best == nil || lowestMetric > 0 {
		return nil
	}

	name := ""
	if ifrow, err := best.InterfaceLUID.Interface(); err == nil {
		name = ifrow.Alias()
	}
	best.Metric = raisedMetric
	if err := best.Set(); err != nil {
		return fmt.Errorf("failed to raise default route metric on %s (idx %d): %w", name, best.InterfaceIndex, err)
	}
	log.Info().
		Str("interface", name).
		Uint32("index", best.InterfaceIndex).
		Uint32("metric", raisedMetric).
		Msg("raised default NIC route metric from 0 to avoid competing with VPN")
	return nil
}
