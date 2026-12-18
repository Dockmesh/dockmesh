package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
)

// ErrProjectFilesAgentOld: the agent can't read project folders yet.
var ErrProjectFilesAgentOld = errors.New("reading project files on this agent host needs a newer agent; update the agent, or paste the files")

// ReadProjectFiles reads the folder of a compose project running on the
// agent's host, with the rules of projectfiles.Read on the agent. The
// checksums of the answer are computed here from the content.
func (h *RemoteHost) ReadProjectFiles(ctx context.Context, req agents.ProjectFilesReq) (*projectfiles.Project, error) {
	ag, err := h.live()
	if err != nil {
		return nil, err
	}
	if !ag.Hello.Has(agents.CapProjectFiles) {
		return nil, ErrProjectFilesAgentOld
	}
	data, err := h.request(ctx, agents.FrameReqProjectFiles, req)
	if err != nil {
		// The agent's error is text; give the refusals the caller tells
		// apart their sentinel back.
		for _, known := range []error{projectfiles.ErrUnsafeDir, projectfiles.ErrNoComposeFile, projectfiles.ErrWireTooLarge} {
			if strings.Contains(err.Error(), known.Error()) {
				return nil, fmt.Errorf("%w (%w)", known, err)
			}
		}
		return nil, err
	}
	var w projectfiles.Wire
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("decode project files: %w", err)
	}
	return w.Project()
}
