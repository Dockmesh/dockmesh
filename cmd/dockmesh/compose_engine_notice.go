package main

import (
	"context"
	"log/slog"
	"strconv"
	"sync"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
)

const (
	classicEngineNoticeKey = "compose.classic-hosts"
	classicEngineNoticeMax = 20
)

// syncClassicEngineNotice keeps one info notice for admins that names the
// hosts still deploying with the classic engine, which 0.8.0 removes.
func syncClassicEngineNotice(ctx context.Context, n *notices.Service, reg *host.Registry) error {
	list, err := reg.List(ctx)
	if err != nil {
		return err
	}
	var names []string
	for _, h := range list {
		if h.ComposeEngine != nil && h.ComposeEngine.Setting == compose.EngineClassic {
			names = append(names, h.Name)
		}
	}
	if len(names) == 0 {
		return n.Resolve(ctx, classicEngineNoticeKey)
	}
	items := make(i18n.Bullets, 0, min(len(names), classicEngineNoticeMax+1))
	for i, name := range names {
		if i == classicEngineNoticeMax {
			items = append(items, i18n.Msg("notice.and_more", len(names)-i))
			break
		}
		items = append(items, name)
	}
	body := i18n.Msg("notice.classic_engine.body", items)
	same, err := n.OpenWithBody(ctx, classicEngineNoticeKey, body)
	if err != nil || same {
		return err
	}
	if err := n.Resolve(ctx, classicEngineNoticeKey); err != nil {
		return err
	}
	return n.Raise(ctx, notices.RaiseInput{
		Key:      classicEngineNoticeKey,
		Audience: notices.Admins(),
		Severity: notices.SevInfo,
		Title:    i18n.Msg("notice.classic_engine.title", strconv.Itoa(len(names))),
		Body:     body,
		Link:     "/hosts",
	})
}

// watchClassicEngineNotice syncs the notice at start, after every engine
// change and whenever open notices are listed.
func watchClassicEngineNotice(n *notices.Service, reg *host.Registry, engines *host.EngineStore) {
	// Two engine changes at once must not leave the older host list.
	var mu sync.Mutex
	syncNotice := func(ctx context.Context, n *notices.Service) error {
		mu.Lock()
		defer mu.Unlock()
		return syncClassicEngineNotice(ctx, n, reg)
	}
	n.Register(classicEngineNoticeKey, syncNotice)
	n.RegisterRefresh(classicEngineNoticeKey, syncNotice)
	engines.OnChange(func(ctx context.Context) {
		if err := syncNotice(context.WithoutCancel(ctx), n); err != nil {
			slog.Warn("classic engine notice", "err", err)
		}
	})
}
