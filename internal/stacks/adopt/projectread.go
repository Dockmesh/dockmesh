package adopt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/projectfiles"
	"github.com/moby/moby/api/types/container"
)

const (
	labelWorkingDir  = "com.docker.compose.project.working_dir"
	labelConfigFiles = "com.docker.compose.project.config_files"
	labelEnvFile     = "com.docker.compose.project.environment_file"
	labelManaged     = docker.LabelManaged
)

var (
	// ErrProjectFilesAgent: the agent predates project reads, so the
	// project is adopted by pasting its files.
	ErrProjectFilesAgent = host.ErrProjectFilesAgentOld
	// ErrNoWorkingDir: the containers don't name the project folder, or
	// they name different ones.
	ErrNoWorkingDir = errors.New("the project's containers don't name one project folder")
	// ErrProjectChanged: the files differ from the ones the preview showed.
	ErrProjectChanged = errors.New("the project files changed since they were shown; review them again")
)

// projectReader is a host that reads project folders on its own machine:
// agents, which apply their own refused folders.
type projectReader interface {
	ReadProjectFiles(ctx context.Context, req agents.ProjectFilesReq) (*projectfiles.Project, error)
}

// ReadProject reads the files of the compose project name on hostID from
// the folder its containers' compose labels name. refused are folders
// that are never read (Dockmesh's own data); an agent adds its own.
func (s *Service) ReadProject(ctx context.Context, hostID, name string, withEnv bool, refused []string) (*projectfiles.Project, error) {
	target, err := s.Hosts.Pick(hostID)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", hostID, err)
	}
	reader, agentReads := target.(projectReader)
	if target.ID() == "local" {
		agentReads = false
	} else if !agentReads {
		return nil, ErrProjectFilesAgent
	}
	containers, err := target.ListContainers(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list containers on host %s: %w", target.ID(), err)
	}
	// Dockmesh's own deploys don't name a project folder of their own;
	// their labels came from a compose file and are not trusted here.
	matching := slices.DeleteFunc(filterByProject(containers, name), func(c container.Summary) bool {
		return c.Labels[labelManaged] == "true"
	})
	if len(matching) == 0 {
		return nil, ErrNoRunning
	}
	labels := matching[0].Labels
	for _, c := range matching[1:] {
		for _, l := range []string{labelWorkingDir, labelConfigFiles, labelEnvFile} {
			if c.Labels[l] != labels[l] {
				return nil, ErrNoWorkingDir
			}
		}
	}
	dir := labels[labelWorkingDir]
	if dir == "" {
		return nil, ErrNoWorkingDir
	}
	var config []string
	for _, f := range strings.Split(labels[labelConfigFiles], ",") {
		if f = strings.TrimSpace(f); f != "" {
			config = append(config, f)
		}
	}
	if agentReads {
		return reader.ReadProjectFiles(ctx, agents.ProjectFilesReq{
			Dir: dir, ConfigFiles: config, EnvFile: labels[labelEnvFile], WithEnv: withEnv, Refused: refused,
		})
	}
	return projectfiles.Read(dir, projectfiles.Options{
		ConfigFiles: config,
		EnvFile:     labels[labelEnvFile],
		WithEnv:     withEnv,
		Refused:     refused,
	})
}
