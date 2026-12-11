package saml

import (
	"context"
	"strings"

	crewjam "github.com/crewjam/saml"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

// GroupValuesNoticeKey is the admin notice about providers from before
// group values were no longer split by default.
const GroupValuesNoticeKey = "saml.group-values"

// groupValues returns the user's groups. Values are not split unless the
// provider says its IdP delimits them: whoever may name a group could
// otherwise write another group's name into it.
func groupValues(p *Provider, a *crewjam.Assertion) []string {
	vals := attributeValues(a, p.GroupsAttribute)
	if !p.GroupsDelimited {
		return vals
	}
	var out []string
	for _, v := range vals {
		out = append(out, splitGroups(v)...)
	}
	return out
}

func splitGroups(raw string) []string {
	parts := []string{raw}
	for _, sep := range []string{";", ",", "\n"} {
		if strings.Contains(raw, sep) {
			parts = strings.Split(raw, sep)
			break
		}
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// groupAssignments returns what the groups give, and whether the provider
// has mappings but none matched.
func groupAssignments(p *Provider, groups []string) (assignments []rbac.Assignment, unmatched bool) {
	via, rules := "SAML "+p.DisplayName, GroupRules(p.GroupMappings)
	unmatched = len(rules) > 0 && len(rbac.IdPAssignments(via, groups, rules, "", nil)) == 0
	return rbac.IdPAssignments(via, groups, rules, p.DefaultRole, nil), unmatched
}

// SyncGroupValuesNotice asks admins to check each enabled provider with
// group mappings that was last saved before groups_delimited existed (NULL).
// Saving the provider with the option set either way settles it.
func (s *Service) SyncGroupValuesNotice(ctx context.Context, n *notices.Service) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT display_name, slug FROM saml_providers p
		 WHERE enabled = 1 AND groups_delimited IS NULL
		   AND EXISTS (SELECT 1 FROM saml_provider_group_mappings m WHERE m.provider_id = p.id)
		 ORDER BY slug`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name, slug string
		if err := rows.Scan(&name, &slug); err != nil {
			return err
		}
		if name == "" {
			name = slug
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(names) == 0 {
		return n.Resolve(ctx, GroupValuesNoticeKey)
	}
	body := i18n.Msg("notice.saml_groups.body", notices.Bullets(names))
	open, err := n.OpenWithBody(ctx, GroupValuesNoticeKey, body)
	if err != nil || open {
		return err
	}
	if err := n.Resolve(ctx, GroupValuesNoticeKey); err != nil {
		return err
	}
	return n.Raise(ctx, notices.RaiseInput{
		Key:      GroupValuesNoticeKey,
		Audience: notices.Admins(),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.saml_groups.title"),
		Body:     body,
		Link:     "/authentication",
	})
}
