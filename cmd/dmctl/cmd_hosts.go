package main

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func newHostsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "hosts", Aliases: []string{"host"}, Short: "Host operations"}
	cmd.AddCommand(hostsEngineCheckCmd())
	return cmd
}

type keyWarning struct {
	Service string `json:"service"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

type engineCheckStack struct {
	Name       string       `json:"name"`
	State      string       `json:"state"`
	NowApplied []keyWarning `json:"now_applied"`
	Refused    []keyWarning `json:"refused"`
	Replicas   []struct {
		Service string `json:"service"`
		File    int    `json:"file"`
		Running int    `json:"running"`
	} `json:"replicas"`
	EnvReading    string   `json:"env_reading"`
	EnvKeys       []string `json:"env_keys"`
	EnvUnreadable bool     `json:"env_unreadable,omitempty"`
	EnvHidden     bool     `json:"env_hidden,omitempty"`
	ChecksHidden  bool     `json:"checks_hidden,omitempty"`
	Error         string   `json:"error,omitempty"`
}

type engineCheck struct {
	HostID string `json:"host_id"`
	Engine struct {
		Setting string `json:"setting"`
		Active  string `json:"active"`
	} `json:"engine"`
	Stacks []engineCheckStack `json:"stacks"`
}

func hostsEngineCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "engine-check [host-id]",
		Short: "Show what switching a host to the compose engine would change",
		Long: "Lists per stack of the host (default: --host, else the server's own) the settings that start to apply,\n" +
			"refused keys (the deploy would fail), replica counts that stay as they run, and the .env keys that read\n" +
			"differently for stacks on the legacy .env reading (names only). Changes nothing.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := cmp.Or(flagHost, "local")
			if len(args) == 1 {
				id = args[0]
			}
			c, err := newClient()
			if err != nil {
				return err
			}
			var out engineCheck
			if err := c.request("GET", "/api/v1/hosts/"+url.PathEscape(id)+"/compose-engine/check", nil, nil, &out); err != nil {
				return err
			}
			return printResult(out, func() ([]string, [][]string) { return engineCheckRows(out) })
		},
	}
}

func engineCheckRows(c engineCheck) ([]string, [][]string) {
	rows := make([][]string, 0, len(c.Stacks))
	for _, s := range c.Stacks {
		var applied, refused, replicas []string
		for _, w := range s.NowApplied {
			applied = append(applied, w.Service+": "+w.Key)
		}
		for _, w := range s.Refused {
			refused = append(refused, w.Service+": "+w.Key)
		}
		for _, r := range s.Replicas {
			replicas = append(replicas, fmt.Sprintf("%s: keeps %d (file %d)", r.Service, r.Running, r.File))
		}
		env := "-"
		switch {
		case s.EnvReading != "legacy":
		case s.EnvHidden:
			env = "legacy (keys hidden)"
		case s.EnvUnreadable:
			env = "legacy (unreadable with compose's rules)"
		case len(s.EnvKeys) > 0:
			env = "legacy: " + strings.Join(s.EnvKeys, ", ")
		default:
			env = "legacy"
		}
		errText := cmp.Or(s.Error, "-")
		if s.ChecksHidden {
			errText = "not shown: depends on .env values you may not see"
		}
		rows = append(rows, []string{s.Name, s.State, joinOrDash(applied), joinOrDash(refused), joinOrDash(replicas), env, errText})
	}
	return []string{"STACK", "STATE", "NOW APPLIES", "REFUSED", "REPLICAS", ".ENV READING", "ERROR"}, rows
}

func joinOrDash(items []string) string {
	return cmp.Or(strings.Join(items, "; "), "-")
}
