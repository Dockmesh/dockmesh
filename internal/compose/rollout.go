package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/client"
)

// libraryRolls reports whether a rolling update with opts on the compose
// engine goes through the library. The library replaces a container in
// place: it can't run a new replica beside the old one (start-first), and
// a replica that failed would be replaced again by the next run
// (continue). Those keep creating containers from the recorded config.
func libraryRolls(opts RollingOptions) bool {
	opts = opts.Defaults()
	return opts.Order == OrderStopFirst && opts.FailureAction != FailureContinue
}

// libraryRollout replaces the running replicas of service one after the
// other with what proj says about it now, each once the one before is
// ready. Every replica is one library run that sees the replicas replaced
// so far plus the next one, marked outdated, so the library sets up hooks
// and secrets or configs without a file as a deploy does. When a replica
// fails, the rollout stops there; with FailureRollback the replicas it
// replaced are put on rollbackImage again the same way.
func (s *Service) libraryRollout(ctx context.Context, cli *client.Client, proj *composetypes.Project, service string, opts RollingOptions, rollbackImage string, res *RollingResult) error {
	if err := checkRefused(proj); err != nil {
		return err
	}
	release, err := lockStack(ctx, proj.Name)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, deployLimit)
	defer cancel()
	// The library pulls without Dockmesh's registry credentials, so images
	// missing on the host are pulled here.
	if err := s.pullNeeded(ctx, cli, proj, []string{service}, true); err != nil {
		return err
	}
	canRollBack := opts.FailureAction == FailureRollback && rollbackImage != "" && rollbackImage != proj.Services[service].Image
	if canRollBack {
		if _, err := cli.ImageInspect(ctx, rollbackImage); err != nil {
			return fmt.Errorf("the image to roll back to, %s, is not on this host: %w", rollbackImage, err)
		}
	}
	replaced, err := s.rolloutRuns(ctx, cli, proj, service, opts, res)
	if err == nil || opts.FailureAction != FailureRollback {
		return err
	}
	if !canRollBack {
		return fmt.Errorf("%w (nothing to roll back to)", err)
	}
	res.RolledBack = true
	back, perr := withServiceImage(proj, service, rollbackImage)
	if perr != nil {
		return errors.Join(err, perr)
	}
	rb := &RollingResult{}
	// Its own limit: a hook that hangs must not hold the stack forever.
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), deployLimit)
	defer rcancel()
	if _, rerr := s.rolloutRuns(rctx, cli, back, service, RollingOptions{}.limit(replaced), rb); rerr != nil {
		slog.Error("rolling update: roll back failed", "stack", proj.Name, "service", service, "err", rerr)
		return fmt.Errorf("%w; rolling back: %w (rolled back %d)", err, rerr, rb.Updated)
	}
	return fmt.Errorf("%w (rolled back %d)", err, rb.Updated)
}

// limit makes rolloutRuns replace only the first n replicas.
func (o RollingOptions) limit(n int) RollingOptions {
	o.only = max(n, 0)
	o.limited = true
	return o
}

// rolloutRuns is the stepwise part of libraryRollout. It returns how many
// replicas it touched, the failed one included.
func (s *Service) rolloutRuns(ctx context.Context, cli *client.Client, proj *composetypes.Project, service string, opts RollingOptions, res *RollingResult) (int, error) {
	opts = opts.Defaults()
	r, err := s.newLibraryRun(ctx, cli, proj, []string{service})
	if err != nil {
		return 0, err
	}
	r.view.keepNetworks = true
	existing := numberReplicas(r.existing(service), proj.Name, service)
	if opts.limited {
		existing = existing[:min(opts.only, len(existing))]
	}
	res.TotalReplicas = len(existing)
	for _, c := range existing {
		r.view.renew[c.ID] = true
	}
	for i := range existing {
		n := i + 1
		r.view.shown[service] = n
		err := r.up(ctx, map[string]int{service: n}, service)
		if err == nil {
			err = r.gate(ctx, []string{service}, false, &DeployResult{})
		}
		if err != nil {
			res.Failed++
			res.Skipped = len(existing) - res.Updated - res.Failed
			res.Errors = append(res.Errors, fmt.Sprintf("replica %d: %v", n, err))
			return n, fmt.Errorf("rolling update stopped at replica %d of %d: %w", n, len(existing), err)
		}
		res.Updated++
		if opts.Delay > 0 && n%opts.Parallelism == 0 && n < len(existing) {
			if err := sleepCtx(ctx, opts.Delay); err != nil {
				res.Skipped = len(existing) - res.Updated
				return n, err
			}
		}
	}
	return len(existing), nil
}

// withServiceImage is proj with service running image.
func withServiceImage(proj *composetypes.Project, service, image string) (*composetypes.Project, error) {
	return proj.WithServicesTransform(func(name string, svc composetypes.ServiceConfig) (composetypes.ServiceConfig, error) {
		if name == service {
			svc.Image = image
		}
		return svc, nil
	})
}

// ReplaceService puts the replicas of service on image, one by one, on a
// host with the compose engine; the image updater calls it after the pull.
// When one fails, those already replaced go back to fallback.
func (s *Service) ReplaceService(ctx context.Context, proj *composetypes.Project, service, image, fallback string) (*RollingResult, error) {
	if s.docker == nil {
		return &RollingResult{Service: service}, errors.New("docker unavailable")
	}
	res := &RollingResult{Service: service, NewImage: image, PreviousImage: fallback}
	p, err := withServiceImage(proj, service, image)
	if err != nil {
		return res, err
	}
	cli := s.docker.Raw()
	if err := checkBeforeReplace(ctx, cli, p, p.Services[service]); err != nil {
		return res, err
	}
	return res, s.libraryRollout(ctx, cli, p, service, RollingOptions{FailureAction: FailureRollback}, fallback, res)
}
