package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/imagecheck"
	"github.com/dockmesh/dockmesh/internal/swarmwrite"
)

// ErrAgentNoSwarmWrite: the agent predates the Swarm write frames.
var ErrAgentNoSwarmWrite = errors.New("the agent is too old to deploy to a Swarm; upgrade it")

// ErrAgentNoContainerOptions: the agent predates the container options of
// the Swarm deploy frame.
var ErrAgentNoContainerOptions = errors.New("the manager agent is too old for these container options; update it")

// ErrAgentNoStackObjects: the agent predates the secrets and configs a
// stack owns.
var ErrAgentNoStackObjects = errors.New("the manager agent is too old for stack secrets and configs; update it")

// ErrSwarmWriteUnknown wraps a write frame that got no answer: the manager
// may have applied all of it, part of it or nothing.
var ErrSwarmWriteUnknown = errors.New("the manager did not answer; the outcome of the write is unknown")

type swarmWriter interface {
	swarmDeploy(ctx context.Context, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error)
	swarmRemove(ctx context.Context, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error)
	swarmCollectObjects(ctx context.Context, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error)
}

func (r *Registry) writer(id string) (swarmWriter, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	sw, ok := h.(swarmWriter)
	if !ok {
		return nil, ErrUnknownHost
	}
	return sw, nil
}

// SwarmDeploy sends a stack deploy to manager host id. The request is
// validated here too, so a malformed one never leaves the server.
func (r *Registry) SwarmDeploy(ctx context.Context, id string, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmDeployResp{}, err
	}
	w, err := r.writer(id)
	if err != nil {
		return agents.SwarmDeployResp{}, err
	}
	return w.swarmDeploy(ctx, req)
}

// SwarmRemove sends a stack remove to manager host id.
func (r *Registry) SwarmRemove(ctx context.Context, id string, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmRemoveResp{}, err
	}
	w, err := r.writer(id)
	if err != nil {
		return agents.SwarmRemoveResp{}, err
	}
	return w.swarmRemove(ctx, req)
}

// SwarmCollectObjects removes the unused secrets and configs of a stack
// through manager host id.
func (r *Registry) SwarmCollectObjects(ctx context.Context, id string, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmObjectsGCResp{}, err
	}
	w, err := r.writer(id)
	if err != nil {
		return agents.SwarmObjectsGCResp{}, err
	}
	return w.swarmCollectObjects(ctx, req)
}

// RegistryAuthFor maps each image with credentials for host id to its
// X-Registry-Auth blob.
func (r *Registry) RegistryAuthFor(ctx context.Context, id string, images []string) (map[string]string, error) {
	if r.auth == nil {
		return map[string]string{}, nil
	}
	return r.auth.AuthForImages(ctx, id, images)
}

func (h *RemoteHost) swarmWrite(ctx context.Context, frameType string, payload, out any) error {
	return h.swarmFrame(ctx, agents.CapSwarmWrite, ErrAgentNoSwarmWrite, frameType, payload, out)
}

// swarmFrame sends a frame that writes to the Swarm to an agent with
// capability cap; tooOld answers an agent without it.
func (h *RemoteHost) swarmFrame(ctx context.Context, cap string, tooOld error, frameType string, payload, out any) error {
	ag, err := h.live()
	if err != nil {
		return err
	}
	if !ag.Hello.Has(cap) {
		return tooOld
	}
	data, err := h.request(ctx, frameType, payload)
	if err != nil {
		return agentSwarmWriteError(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: decode %s: %s", ErrSwarmWriteUnknown, frameType, err.Error())
	}
	return nil
}

// agentAnswerError maps an answered error of a read frame to the agents'
// sentinels; no answer stays the transport error.
func agentAnswerError(err error) error {
	msg, answered := strings.CutPrefix(err.Error(), "agent: ")
	switch {
	case !answered:
		return err
	case msg == agents.ErrNotSwarmManager.Error():
		return agents.ErrNotSwarmManager
	case strings.HasPrefix(msg, agents.ErrSwarmWriteRefused.Error()):
		return fmt.Errorf("%w%s", agents.ErrSwarmWriteRefused, strings.TrimPrefix(msg, agents.ErrSwarmWriteRefused.Error()))
	}
	return errors.New(msg)
}

// agentSwarmWriteError tells an error the agent answered from no answer
// at all. The agent answers with an error only before its first write.
func agentSwarmWriteError(err error) error {
	if !strings.HasPrefix(err.Error(), "agent: ") {
		return fmt.Errorf("%w: %s", ErrSwarmWriteUnknown, err.Error())
	}
	return agentAnswerError(err)
}

// SwarmTakesContainerOptions reports whether host id's Swarm deploy frame
// takes the container options of agents.SwarmContainerOptions. An offline
// agent does not.
func (r *Registry) SwarmTakesContainerOptions(id string) bool {
	h, err := r.Pick(id)
	if err != nil {
		return false
	}
	rh, ok := h.(*RemoteHost)
	if !ok {
		return true
	}
	ag, err := rh.live()
	return err == nil && ag.Hello.Has(agents.CapSwarmContainerOptions)
}

// SwarmTakesStackObjects reports whether host id's agent creates and
// removes the secrets and configs a stack owns. An offline agent does not.
func (r *Registry) SwarmTakesStackObjects(id string) bool {
	h, err := r.Pick(id)
	if err != nil {
		return false
	}
	rh, ok := h.(*RemoteHost)
	if !ok {
		return true
	}
	ag, err := rh.live()
	return err == nil && ag.Hello.Has(agents.CapSwarmStackObjects)
}

func (h *RemoteHost) stackObjectsGuard(objects bool) error {
	if !objects {
		return nil
	}
	ag, err := h.live()
	if err != nil {
		return err
	}
	if !ag.Hello.Has(agents.CapSwarmStackObjects) {
		return ErrAgentNoStackObjects
	}
	return nil
}

func (h *RemoteHost) swarmDeploy(ctx context.Context, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error) {
	if err := h.stackObjectsGuard(len(req.Objects) > 0); err != nil {
		return agents.SwarmDeployResp{}, err
	}
	if b, err := json.Marshal(req); err != nil {
		return agents.SwarmDeployResp{}, err
	} else if len(b) > agents.MaxFrameBytes-64<<10 {
		return agents.SwarmDeployResp{}, fmt.Errorf("%w: the deploy is about %d MiB, more than one request carries to an agent (%d MiB)",
			agents.ErrSwarmWriteRefused, len(b)>>20, agents.MaxFrameBytes>>20)
	}
	if opts := req.ContainerOptions(); len(opts) > 0 {
		if ag, err := h.live(); err != nil {
			return agents.SwarmDeployResp{}, err
		} else if !ag.Hello.Has(agents.CapSwarmContainerOptions) {
			return agents.SwarmDeployResp{}, fmt.Errorf("%w: %s", ErrAgentNoContainerOptions, strings.Join(opts, ", "))
		}
	}
	var out agents.SwarmDeployResp
	err := h.swarmWrite(ctx, agents.FrameReqSwarmStackDeploy, req, &out)
	return out, err
}

func (h *RemoteHost) swarmRemove(ctx context.Context, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error) {
	if err := h.stackObjectsGuard(len(req.Secrets)+len(req.Configs) > 0); err != nil {
		return agents.SwarmRemoveResp{}, err
	}
	var out agents.SwarmRemoveResp
	err := h.swarmWrite(ctx, agents.FrameReqSwarmStackRemove, req, &out)
	return out, err
}

func (h *RemoteHost) swarmCollectObjects(ctx context.Context, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	var out agents.SwarmObjectsGCResp
	err := h.swarmFrame(ctx, agents.CapSwarmStackObjects, ErrAgentNoStackObjects, agents.FrameReqSwarmObjectsGC, req, &out)
	return out, err
}

func (h *LocalHost) swarmCollectObjects(ctx context.Context, req agents.SwarmObjectsGCReq) (agents.SwarmObjectsGCResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmObjectsGCResp{}, ErrNoDocker
	}
	return swarmwrite.CollectObjects(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmDeploy(ctx context.Context, req agents.SwarmDeployReq) (agents.SwarmDeployResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmDeployResp{}, ErrNoDocker
	}
	return swarmwrite.Deploy(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmRemove(ctx context.Context, req agents.SwarmRemoveReq) (agents.SwarmRemoveResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmRemoveResp{}, ErrNoDocker
	}
	return swarmwrite.Remove(ctx, h.cli.Raw(), req)
}

// ErrAgentNoSwarmAdopt: the agent predates the Swarm adopt frames.
var ErrAgentNoSwarmAdopt = errors.New("the agent is too old to adopt a Swarm stack; upgrade it")

type swarmAdopter interface {
	swarmExport(ctx context.Context, req agents.SwarmExportReq) (agents.SwarmExportResp, error)
	swarmAdopt(ctx context.Context, req agents.SwarmAdoptReq) (agents.SwarmAdoptResp, error)
}

func (r *Registry) adopter(id string) (swarmAdopter, error) {
	h, err := r.Pick(id)
	if err != nil {
		return nil, err
	}
	sa, ok := h.(swarmAdopter)
	if !ok {
		return nil, ErrUnknownHost
	}
	return sa, nil
}

// SwarmExport reads the full specs of a stack's services through manager
// host id.
func (r *Registry) SwarmExport(ctx context.Context, id string, req agents.SwarmExportReq) (agents.SwarmExportResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmExportResp{}, err
	}
	a, err := r.adopter(id)
	if err != nil {
		return agents.SwarmExportResp{}, err
	}
	return a.swarmExport(ctx, req)
}

// SwarmAdopt labels a stack's services as Dockmesh's through manager host
// id.
func (r *Registry) SwarmAdopt(ctx context.Context, id string, req agents.SwarmAdoptReq) (agents.SwarmAdoptResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmAdoptResp{}, err
	}
	a, err := r.adopter(id)
	if err != nil {
		return agents.SwarmAdoptResp{}, err
	}
	return a.swarmAdopt(ctx, req)
}

func (h *RemoteHost) swarmExport(ctx context.Context, req agents.SwarmExportReq) (agents.SwarmExportResp, error) {
	var out agents.SwarmExportResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapSwarmAdopt) {
		return out, ErrAgentNoSwarmAdopt
	}
	data, err := h.request(ctx, agents.FrameReqSwarmStackExport, req)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmStackExport, err)
	}
	return out, nil
}

func (h *RemoteHost) swarmAdopt(ctx context.Context, req agents.SwarmAdoptReq) (agents.SwarmAdoptResp, error) {
	var out agents.SwarmAdoptResp
	err := h.swarmFrame(ctx, agents.CapSwarmAdopt, ErrAgentNoSwarmAdopt, agents.FrameReqSwarmStackAdopt, req, &out)
	return out, err
}

func (h *LocalHost) swarmExport(ctx context.Context, req agents.SwarmExportReq) (agents.SwarmExportResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmExportResp{}, ErrNoDocker
	}
	return swarmwrite.Export(ctx, h.cli.Raw(), req)
}

func (h *LocalHost) swarmAdopt(ctx context.Context, req agents.SwarmAdoptReq) (agents.SwarmAdoptResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmAdoptResp{}, ErrNoDocker
	}
	return swarmwrite.Adopt(ctx, h.cli.Raw(), req)
}

// ErrAgentNoSwarmService: the agent predates the Swarm service actions.
var ErrAgentNoSwarmService = errors.New("the agent is too old for this action on a Swarm service; upgrade it")

type swarmServiceActor interface {
	swarmServiceAction(ctx context.Context, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error)
}

// SwarmServiceAction rolls back or resumes one service through manager
// host id.
func (r *Registry) SwarmServiceAction(ctx context.Context, id string, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmWriteResult{}, err
	}
	h, err := r.Pick(id)
	if err != nil {
		return agents.SwarmWriteResult{}, err
	}
	a, ok := h.(swarmServiceActor)
	if !ok {
		return agents.SwarmWriteResult{}, ErrUnknownHost
	}
	return a.swarmServiceAction(ctx, req)
}

func (h *RemoteHost) swarmServiceAction(ctx context.Context, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error) {
	var out agents.SwarmWriteResult
	cap := agents.CapSwarmService
	if req.Action == agents.SwarmServiceScale {
		cap = agents.CapSwarmScale
	}
	err := h.swarmFrame(ctx, cap, ErrAgentNoSwarmService, agents.FrameReqSwarmServiceAction, req, &out)
	return out, err
}

func (h *LocalHost) swarmServiceAction(ctx context.Context, req agents.SwarmServiceActionReq) (agents.SwarmWriteResult, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmWriteResult{}, ErrNoDocker
	}
	return swarmwrite.ServiceAction(ctx, h.cli.Raw(), req)
}

// ErrAgentNoSwarmImages: the agent predates the Swarm image check.
var ErrAgentNoSwarmImages = errors.New("the agent is too old to check the images of a Swarm stack; upgrade it")

type swarmImageChecker interface {
	swarmCheckImages(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error)
}

// SwarmCheckImages reads the registry digests of images through manager
// host id.
func (r *Registry) SwarmCheckImages(ctx context.Context, id string, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	h, err := r.Pick(id)
	if err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	c, ok := h.(swarmImageChecker)
	if !ok {
		return agents.SwarmImageCheckResp{}, ErrUnknownHost
	}
	return c.swarmCheckImages(ctx, req)
}

func (h *RemoteHost) swarmCheckImages(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	var out agents.SwarmImageCheckResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapSwarmImages) {
		return out, ErrAgentNoSwarmImages
	}
	data, err := h.request(ctx, agents.FrameReqSwarmImagesCheck, req)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqSwarmImagesCheck, err)
	}
	return out, nil
}

func (h *LocalHost) swarmCheckImages(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmImageCheckResp{}, ErrNoDocker
	}
	return swarmwrite.CheckImages(ctx, h.cli.Raw(), req)
}

// ErrAgentNoImageDigests: the agent predates image lookups on any host.
var ErrAgentNoImageDigests = errors.New("the agent is too old to look up image digests; upgrade it")

type imageDigester interface {
	imageDigests(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error)
}

// ImageDigests reads the registry digests of images through the daemon
// of host id, for registries the server can't reach itself.
func (r *Registry) ImageDigests(ctx context.Context, id string, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	if err := req.Validate(); err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	h, err := r.Pick(id)
	if err != nil {
		return agents.SwarmImageCheckResp{}, err
	}
	d, ok := h.(imageDigester)
	if !ok {
		return agents.SwarmImageCheckResp{}, ErrUnknownHost
	}
	return d.imageDigests(ctx, req)
}

func (h *RemoteHost) imageDigests(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	var out agents.SwarmImageCheckResp
	ag, err := h.live()
	if err != nil {
		return out, err
	}
	if !ag.Hello.Has(agents.CapImageDigests) {
		return out, ErrAgentNoImageDigests
	}
	data, err := h.request(ctx, agents.FrameReqImageDigests, req)
	if err != nil {
		return out, agentAnswerError(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decode %s: %w", agents.FrameReqImageDigests, err)
	}
	return out, nil
}

func (h *LocalHost) imageDigests(ctx context.Context, req agents.SwarmImageCheckReq) (agents.SwarmImageCheckResp, error) {
	if h.cli == nil || !h.cli.Connected() {
		return agents.SwarmImageCheckResp{}, ErrNoDocker
	}
	return imagecheck.DaemonDigests(ctx, h.cli.Raw(), req.Images), nil
}
