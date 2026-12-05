// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package selector

import (
	"strings"
	"sync/atomic"

	router "buf.build/gen/go/vvvvv/vx/protocolbuffers/go/vx/router"
	"github.com/5vnetwork/vx-core/app/outbound"
	"github.com/5vnetwork/vx-core/i"
)

type Filter interface {
	GetHandlers() ([]OutHandler, error)
}

type FilterUpdate interface {
	UpdateFilterConfig(filterConfig *router.SelectorConfig_Filter)
}

type omFilter struct {
	om           *outbound.Manager
	filterConfig atomic.Value
}

func NewOmFilter(filterConfig *router.SelectorConfig_Filter, om *outbound.Manager) *omFilter {
	o := &omFilter{
		om: om,
	}
	o.filterConfig.Store(filterConfig)
	return o
}

func (f *omFilter) UpdateFilterConfig(filterConfig *router.SelectorConfig_Filter) {
	f.filterConfig.Store(filterConfig)
}

type handlerWithStats struct {
	i.Outbound
	Stats
}

func (h *handlerWithStats) GetHandler() (i.Outbound, error) {
	return h.Outbound, nil
}

func (h *handlerWithStats) Name() string {
	return h.Outbound.Tag()
}

func (f *omFilter) GetHandlers() ([]OutHandler, error) {
	handlers := f.om.GetAllHandlers()
	var ret []OutHandler
	filterConfig := f.filterConfig.Load().(*router.SelectorConfig_Filter)
	for _, h := range handlers {
		if !inSubset(h, filterConfig) {
			continue
		}
		if outHandler, ok := h.(OutHandler); ok {
			ret = append(ret, outHandler)
			continue
		}

		o := Stats{}
		if handlerWithSupport6Info, ok := h.(i.HandlerWith6Info); ok {
			if handlerWithSupport6Info.Support6() {
				o.Support6 = 1
			} else {
				o.Support6 = -1
			}
		}
		ret = append(ret, &handlerWithStats{
			Outbound: h,
			Stats:    o,
		})
	}
	return ret, nil
}

func inSubset(h i.Outbound, filterConfig *router.SelectorConfig_Filter) bool {
	for _, prefix := range filterConfig.Prefixes {
		if strings.HasPrefix(h.Tag(), prefix) {
			return !filterConfig.Inverse
		}
	}
	for _, t := range filterConfig.Tags {
		if t == h.Tag() {
			return !filterConfig.Inverse
		}
	}
	return filterConfig.Inverse
}
