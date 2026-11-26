package linkstats

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/5vnetwork/vx-core/common"
	"github.com/rs/zerolog/log"
)

const (
	// Samples shorter than this are dominated by scheduling/buffering bursts and are unreliable.
	minSampleElapsed = 10 * time.Millisecond
	// Above ~1 GB/s is almost certainly a bad sample even on fast links.
	maxReliableRate = 1024 * 1024 * 1024
)

type linkStatsAdder interface {
	AddThroughput(uint64)
	AddPing(uint64)
}
type LinkStats struct {
	ctx                    context.Context
	ohStats                linkStatsAdder
	initialWriteTime       time.Time
	prevWriteTime          time.Time
	writeCounter           atomic.Uint64
	hasDoneCalculatingRate bool
	initialReadTime        time.Time
	hadAddedPing           bool
	size                   uint64
}

func NewLinkStats(ctx context.Context, ohStats linkStatsAdder, size uint64) *LinkStats {
	if size == 0 {
		size = common.OneKB * 20
	}
	return &LinkStats{
		ctx:     ctx,
		ohStats: ohStats,
		size:    size,
	}
}

func (w *LinkStats) UpTraffic(n uint64) {
	if w.initialReadTime.IsZero() {
		w.initialReadTime = time.Now()
	}
}

func (w *LinkStats) DownTraffic(n uint64) {
	if !w.hadAddedPing {
		w.ohStats.AddPing(uint64(time.Since(w.initialReadTime).Milliseconds()))
		w.hadAddedPing = true
	}
	if !w.hasDoneCalculatingRate {
		if w.initialWriteTime.IsZero() {
			w.initialWriteTime = time.Now()
		} else if !w.prevWriteTime.IsZero() && time.Since(w.prevWriteTime).Seconds() > 1 {
			w.hasDoneCalculatingRate = true
		} else {
			w.prevWriteTime = time.Now()
			w.writeCounter.Add(n)
			if w.writeCounter.Load() >= w.size {
				elapsed := time.Since(w.initialWriteTime)
				if elapsed < minSampleElapsed {
					// Keep accumulating until the window is long enough for a stable rate.
					return
				}
				rate := float64(w.writeCounter.Swap(0)) / elapsed.Seconds()
				if rate > maxReliableRate {
					log.Ctx(w.ctx).Debug().Float64("elapsed", elapsed.Seconds()).Uint64("rate", uint64(rate)).Msg("throughput sample discarded")
				} else {
					log.Ctx(w.ctx).Debug().Float64("rate(MBps)", rate/1000/1000).Msg("throughput")
					w.ohStats.AddThroughput(uint64(rate))
				}
				w.initialWriteTime = time.Now()
			}
		}
	}
}
