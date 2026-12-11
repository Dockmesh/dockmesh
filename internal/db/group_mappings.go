package db

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/dockmesh/dockmesh/internal/rbac"
)

var groupMappingTables = []string{
	"oidc_provider_group_mappings",
	"saml_provider_group_mappings",
	"ldap_provider_group_mappings",
	"oauth2_provider_group_mappings",
}

type untrimmedMapping struct {
	id    int64
	value string
}

// trimGroupMappings stores group mapping names without the outer
// whitespace sign-in ignores. The migration's SQL already dropped names
// that are only whitespace; a name that becomes a duplicate of an existing
// mapping is dropped too.
func trimGroupMappings(ctx context.Context, tx *sql.Tx) error {
	changed := 0
	for _, table := range groupMappingTables {
		rows, err := tx.QueryContext(ctx, `SELECT id, group_value FROM `+table) //nolint:gosec // G202: table is one of groupMappingTables
		if err != nil {
			return err
		}
		var todo []untrimmedMapping
		for rows.Next() {
			var m untrimmedMapping
			if err := rows.Scan(&m.id, &m.value); err != nil {
				rows.Close()
				return err
			}
			if rbac.TrimGroup(m.value) != m.value {
				todo = append(todo, m)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, m := range todo {
			if err := trimGroupMapping(ctx, tx, table, m); err != nil {
				return err
			}
		}
		changed += len(todo)
	}
	if changed > 0 {
		slog.Info("sso: trimmed outer whitespace of group mapping names", "mappings", changed)
	}
	return nil
}

func trimGroupMapping(ctx context.Context, tx *sql.Tx, table string, m untrimmedMapping) error {
	res, err := tx.ExecContext(ctx, `UPDATE OR IGNORE `+table+` SET group_value = ? WHERE id = ?`, rbac.TrimGroup(m.value), m.id) //nolint:gosec // G202: table is one of groupMappingTables
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id = ?`, m.id) //nolint:gosec // G202: table is one of groupMappingTables
	return err
}
