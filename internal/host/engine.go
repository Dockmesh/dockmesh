package host

import (
	"context"
	"database/sql"
	"fmt"
	"sync"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
)

// defaultEngineRow holds the engine of hosts without their own.
const defaultEngineRow = "*"

// EngineStore keeps which compose engine each host uses.
type EngineStore struct {
	db *sql.DB

	mu      sync.RWMutex
	engines map[string]compose.Engine
	changed func(context.Context)
}

// OnChange registers fn to run after every Set and Forget.
func (s *EngineStore) OnChange(fn func(context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = fn
}

// LoadEngines reads the engine settings into memory.
func LoadEngines(ctx context.Context, db *sql.DB) (*EngineStore, error) {
	s := &EngineStore{db: db, engines: map[string]compose.Engine{}}
	rows, err := db.QueryContext(ctx, `SELECT host_id, engine FROM host_engines`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if s.engines[id], err = compose.ParseEngine(name); err != nil {
			return nil, fmt.Errorf("host %s: %w", id, err)
		}
	}
	return s, rows.Err()
}

// Get returns the engine set for a host, or the default.
func (s *EngineStore) Get(hostID string) compose.Engine {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if e, ok := s.engines[hostID]; ok {
		return e
	}
	if e, ok := s.engines[defaultEngineRow]; ok {
		return e
	}
	return compose.EngineClassic
}

// Set changes the engine of a host.
func (s *EngineStore) Set(ctx context.Context, hostID string, e compose.Engine) error {
	s.mu.Lock()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO host_engines (host_id, engine) VALUES (?, ?)
		ON CONFLICT (host_id) DO UPDATE SET engine = excluded.engine, updated_at = CURRENT_TIMESTAMP`,
		hostID, string(e)); err != nil {
		s.mu.Unlock()
		return err
	}
	s.engines[hostID] = e
	changed := s.changed
	s.mu.Unlock()
	if changed != nil {
		changed(ctx)
	}
	return nil
}

// Forget drops the setting of a deleted host.
func (s *EngineStore) Forget(ctx context.Context, hostID string) error {
	s.mu.Lock()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM host_engines WHERE host_id = ?`, hostID); err != nil {
		s.mu.Unlock()
		return err
	}
	delete(s.engines, hostID)
	changed := s.changed
	s.mu.Unlock()
	if changed != nil {
		changed(ctx)
	}
	return nil
}

// Reasons why a host set to the compose engine deploys with classic.
const (
	EngineIssueAgentOutdated = "agent_outdated"
	EngineIssueAgentOffline  = "agent_offline"
)

// EngineInfo is the compose engine of a host as the API shows it.
type EngineInfo struct {
	// Setting is what was chosen; Active is what a deploy uses now.
	Setting compose.Engine `json:"setting"`
	Active  compose.Engine `json:"active"`
	// Issue says why the two differ.
	Issue string `json:"issue,omitempty"`
}

// SetEngines installs the engine settings. Without them every host uses
// the classic engine.
func (r *Registry) SetEngines(s *EngineStore) {
	r.engines = s
	if r.local != nil {
		r.local.engines = s
	}
}

// Engines returns the engine settings, nil when there are none.
func (r *Registry) Engines() *EngineStore { return r.engines }

// Engine returns the compose engine of a host.
func (r *Registry) Engine(hostID string) EngineInfo {
	if r.engines == nil {
		return EngineInfo{Setting: compose.EngineClassic, Active: compose.EngineClassic}
	}
	if hostID == "" {
		hostID = "local"
	}
	set := r.engines.Get(hostID)
	info := EngineInfo{Setting: set, Active: set}
	if set != compose.EngineCompose || hostID == "local" || r.agents == nil {
		return info
	}
	if info.Issue = engineIssue(r.agents.GetConnected(hostID)); info.Issue != "" {
		info.Active = compose.EngineClassic
	}
	return info
}

// engineIssue says why an agent can't deploy with the compose engine, empty
// when it can.
func engineIssue(ag *agents.ConnectedAgent) string {
	switch {
	case ag == nil:
		return EngineIssueAgentOffline
	case !ag.Hello.Has(agents.CapComposeEngine):
		return EngineIssueAgentOutdated
	}
	return ""
}

// WithEngine selects the engine h uses, for a caller that loads or merges
// the compose files it deploys there.
func WithEngine(ctx context.Context, h Host) context.Context {
	if e, ok := h.(interface {
		EngineContext(context.Context) context.Context
	}); ok {
		return e.EngineContext(ctx)
	}
	return ctx
}

// EngineContext is WithEngine for this host.
func (h *RemoteHost) EngineContext(ctx context.Context) context.Context {
	if h.engine() == "" {
		return compose.WithEngine(ctx, compose.EngineClassic)
	}
	return compose.WithEngine(ctx, compose.EngineCompose)
}

// EngineContext is WithEngine for this host.
func (h *LocalHost) EngineContext(ctx context.Context) context.Context {
	if h.engines == nil {
		return ctx
	}
	return compose.WithEngine(ctx, h.engines.Get(h.ID()))
}

// engine is what a request tells the agent to use, empty for classic, which
// agents without the capability always use.
func (h *RemoteHost) engine() string {
	if h.engines == nil || h.engines.Get(h.id) != compose.EngineCompose {
		return ""
	}
	if ag, err := h.live(); err != nil || engineIssue(ag) != "" {
		return ""
	}
	return string(compose.EngineCompose)
}
