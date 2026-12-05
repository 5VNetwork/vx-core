// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package dbfilter

import "github.com/5vnetwork/vx-core/app/xsqlite"

// Db is the sqlite-backed handler lookup used by DbFilter / HandlerStore.
type Db interface {
	GetAllHandlers() ([]*xsqlite.OutboundHandler, error)
	GetHandlersByGroup(group string) ([]*xsqlite.OutboundHandler, error)
	GetBatchedHandlers(batchSize int, offset int) ([]*xsqlite.OutboundHandler, error)
	GetHandler(id int) *xsqlite.OutboundHandler
}
