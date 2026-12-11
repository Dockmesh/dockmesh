package db

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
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

// trimGroupMappings stores group mapping names without outer whitespace,
// which sign-in ignores. A name that becomes a duplicate of an existing
// mapping is dropped.
func trimGroupMappings(ctx context.Context, tx *sql.Tx) error {
	changed := 0
	for _, table := range groupMappingTables {
		rows, err := tx.QueryContext(ctx, `SELECT id, group_value FROM `+table)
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
			if strings.TrimSpace(m.value) != m.value {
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
	trimmed := strings.TrimSpace(m.value)
	if trimmed != "" {
		res, err := tx.ExecContext(ctx, `UPDATE OR IGNORE `+table+` SET group_value = ? WHERE id = ?`, trimmed, m.id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE id = ?`, m.id)
	return err
}
