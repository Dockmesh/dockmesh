package migration

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
)

// runPreflight executes all pre-flight checks and returns the result.
// If any check fails, the migration should not proceed.
func (s *Service) runPreflight(ctx context.Context, m *Migration) (*PreflightResult, error) {
	result := &PreflightResult{Passed: true}
	addStatus := func(name, status, detail string) {
		result.Checks = append(result.Checks, PreflightCheck{
			Name: name, Passed: status != CheckFail, Status: status, Detail: detail,
		})
		if status == CheckFail {
			result.Passed = false
		}
	}
	add := func(name string, passed bool, detail string) {
		status := CheckPass
		if !passed {
			status = CheckFail
		}
		addStatus(name, status, detail)
	}

	// 1. Target agent online
	target, err := s.hosts.Pick(m.TargetHostID)
	if err != nil {
		add("target_online", false, fmt.Sprintf("target host unavailable: %v", err))
		return result, nil
	}
	add("target_online", true, target.Name())
	if sc, ok := target.(host.SetupChecker); ok {
		if err := sc.SetupError(ctx); err != nil {
			add("target_setup", false, err.Error())
			return result, nil
		}
	}


	// 2. No other active migration for this stack (already checked at
	//    initiation, but re-verify since we may have been queued).
	hasActive, _ := s.store.HasActive(ctx, m.StackName)
	// Discount our own migration.
	activeMigs, _ := s.store.ListActive(ctx)
	otherActive := 0
	for _, am := range activeMigs {
		if am.StackName == m.StackName && am.ID != m.ID {
			otherActive++
		}
	}
	if otherActive > 0 && hasActive {
		add("no_concurrent", false, "another migration is already active for this stack")
	} else {
		add("no_concurrent", true, "")
	}

	// 3. Source host metrics.
	source, err := s.hosts.Pick(m.SourceHostID)
	if err != nil {
		add("source_online", false, fmt.Sprintf("source host unavailable: %v", err))
		return result, nil
	}
	add("source_online", true, source.Name())
	if vols, err := s.volumePlan(ctx, m, source, target); err != nil {
		add("named_volumes", false, err.Error())
	} else if len(vols) == 0 {
		add("named_volumes", true, "no volume data to copy")
	} else {
		names := make([]string, len(vols))
		for i, v := range vols {
			names[i] = v.name
		}
		add("named_volumes", true, "copied to the target while the stack is stopped: "+strings.Join(names, ", "))
	}
	if err := s.checkSwarm(ctx, source, m.StackName); err != nil {
		add("swarm", false, err.Error())
	} else {
		add("swarm", true, "host stack")
	}

	srcMetrics, err := source.SystemMetrics(ctx)
	if err != nil {
		add("source_metrics", false, fmt.Sprintf("cannot read source metrics: %v", err))
	} else {
		add("source_metrics", true, fmt.Sprintf("CPU: %.0f%%, Mem: %.0f%%", srcMetrics.CPUPercent, srcMetrics.MemPercent))
	}

	// 4. The stack's needs against what the target has free.
	proj, projErr := s.loadProject(ctx, m)
	tgtImages, err := target.ListImages(ctx, false)
	if err != nil {
		slog.Warn("migration preflight target images", "id", m.ID, "err", err)
	}
	tgtMetrics, err := target.SystemMetrics(ctx)
	switch {
	case err != nil:
		add("target_capacity", false, fmt.Sprintf("cannot read target metrics: %v", err))
	case projErr != nil:
		add("target_capacity", false, fmt.Sprintf("cannot read the stack's compose file: %v", projErr))
	default:
		srcList, err := source.ListContainers(ctx, false)
		if err != nil {
			slog.Warn("migration preflight source containers", "id", m.ID, "err", err)
		}
		srcImages, err := source.ListImages(ctx, false)
		if err != nil {
			slog.Warn("migration preflight source images", "id", m.ID, "err", err)
		}
		usage := s.measuredUsage(ctx, m.SourceHostID, m.StackName, srcList, srcMetrics.CPUCores)
		for _, c := range capacityChecks(computeNeeds(proj, usage, srcImages, tgtImages), tgtMetrics) {
			addStatus(c.Name, c.Status, c.Detail)
		}
	}

	// 5. Platform match.
	srcInfo, srcErr := s.hosts.DaemonInfo(ctx, m.SourceHostID)
	tgtInfo, tgtErr := s.hosts.DaemonInfo(ctx, m.TargetHostID)
	if srcErr != nil || tgtErr != nil {
		slog.Warn("migration preflight daemon info", "id", m.ID, "source_err", srcErr, "target_err", tgtErr)
	}
	status, archDetail := archCheck(srcInfo, tgtInfo)
	addStatus("arch_match", status, archDetail)

	// 6. Images available on target.
	if projErr != nil {
		add("images", false, fmt.Sprintf("cannot parse compose: %v", projErr))
	} else {
		var missing []string
		tgtImageSet := make(map[string]bool)
		for _, img := range tgtImages {
			for _, tag := range img.RepoTags {
				tgtImageSet[tag] = true
			}
		}
		for _, svc := range proj.Services {
			if svc.Image != "" && !tgtImageSet[svc.Image] {
				missing = append(missing, svc.Image)
			}
		}
		if len(missing) > 0 {
			// Not a hard failure — images will be pulled in prepare phase.
			add("images", true,
				fmt.Sprintf("%d image(s) to pull on target: %v", len(missing), missing))
		} else {
			add("images", true, "all images present on target")
		}
	}

	slog.Info("migration preflight",
		"id", m.ID, "stack", m.StackName,
		"passed", result.Passed, "checks", len(result.Checks))
	return result, nil
}

// loadProject parses the stack of m: from the files the migration was
// started with while it runs, else (a preflight on its own) as they are now.
func (s *Service) loadProject(ctx context.Context, m *Migration) (*types.Project, error) {
	if snap := s.startedWith(m.ID); snap != nil {
		return project(ctx, snap)
	}
	detail, err := s.stacks.Get(m.StackName)
	if err != nil {
		return nil, err
	}
	dir, err := s.stacks.Dir(m.StackName)
	if err != nil {
		return nil, err
	}
	return compose.LoadProject(ctx, dir, m.StackName, detail.Env)
}

// archCheck compares the platforms the two daemons report. A host whose
// agent doesn't report one makes the result unknown: guessing "pass"
// would move an amd64-only stack onto an arm64 host unchecked.
func archCheck(src, tgt *agents.DaemonInfo) (status, detail string) {
	platform := func(d *agents.DaemonInfo) string {
		if d == nil || d.Arch == "" {
			return ""
		}
		if d.OS == "" {
			return d.Arch
		}
		return d.OS + "/" + d.Arch
	}
	sp, tp := platform(src), platform(tgt)
	switch {
	case sp == "" && tp == "":
		return CheckUnknown, "neither host reports its architecture; update their agents"
	case sp == "":
		return CheckUnknown, "source host doesn't report its architecture; update its agent (target " + tp + ")"
	case tp == "":
		return CheckUnknown, "target host doesn't report its architecture; update its agent (source " + sp + ")"
	case sp != tp:
		return CheckFail, fmt.Sprintf("source=%s, target=%s", sp, tp)
	}
	return CheckPass, tp
}
