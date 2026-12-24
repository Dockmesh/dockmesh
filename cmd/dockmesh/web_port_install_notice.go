package main

import (
	"context"

	"github.com/dockmesh/dockmesh/internal/notices"
)

const webPortInstallNoticeKey = "agents.web-port-install"

// resolveWebPortInstallNotice closes the notice 0.6 left open; nothing
// raises it any more.
func resolveWebPortInstallNotice(ctx context.Context, n *notices.Service) error {
	return n.Resolve(ctx, webPortInstallNoticeKey)
}
