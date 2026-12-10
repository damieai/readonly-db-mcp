package mysql

import (
	"context"

	"github.com/your-org/readonly-db-mcp/internal/core"
)

// KEY_COLUMN_USAGE can hide individual columns of a composite key. Require a
// whole-table or schema SELECT on each endpoint before collecting its pairs.
// These privilege views expose this SELECT-only account's grants.
//
// The statement is split after its top-level SELECT keyword, the only place
// where MySQL honors the per-statement deadline hint.
const foreignKeysHead = `
WITH readable AS (
    SELECT TABLE_SCHEMA AS db_name, TABLE_NAME AS tbl
      FROM information_schema.TABLE_PRIVILEGES WHERE PRIVILEGE_TYPE = 'SELECT'
    UNION ALL
    SELECT TABLE_SCHEMA, NULL
      FROM information_schema.SCHEMA_PRIVILEGES WHERE PRIVILEGE_TYPE = 'SELECT'
)
SELECT `

const foreignKeysTail = ` k.TABLE_SCHEMA, k.TABLE_NAME, k.CONSTRAINT_NAME,
       p.TABLE_SCHEMA, p.TABLE_NAME, k.ORDINAL_POSITION, k.COLUMN_NAME, k.REFERENCED_COLUMN_NAME
  FROM information_schema.KEY_COLUMN_USAGE k
  JOIN information_schema.TABLES p
    ON BINARY p.TABLE_SCHEMA = BINARY k.REFERENCED_TABLE_SCHEMA
   AND BINARY p.TABLE_NAME = BINARY k.REFERENCED_TABLE_NAME
 WHERE ((k.TABLE_SCHEMA = ? AND k.TABLE_NAME = ?) OR (p.TABLE_SCHEMA = ? AND p.TABLE_NAME = ?))
   AND EXISTS (SELECT 1 FROM readable r WHERE BINARY r.db_name = BINARY k.TABLE_SCHEMA
               AND (r.tbl IS NULL OR BINARY r.tbl = BINARY k.TABLE_NAME))
   AND EXISTS (SELECT 1 FROM readable r WHERE BINARY r.db_name = BINARY p.TABLE_SCHEMA
               AND (r.tbl IS NULL OR BINARY r.tbl = BINARY p.TABLE_NAME))
 ORDER BY BINARY k.TABLE_SCHEMA, BINARY k.TABLE_NAME, BINARY k.CONSTRAINT_NAME, k.ORDINAL_POSITION`

func (t *Target) describeForeignKeys(ctx context.Context, schema, table string) (*[]core.ForeignKey, error) {
	hint, err := catalogDeadlineHint(ctx)
	if err != nil {
		return nil, sanitizeDBError(err)
	}
	rows, err := t.db.QueryContext(ctx, foreignKeysHead+hint+foreignKeysTail, schema, table, schema, table)
	if err != nil {
		return nil, sanitizeDBError(err)
	}
	defer rows.Close()
	return core.ReadForeignKeys(rows, t.allowedSchemas, t.deniedTables, t.limits.MaxResultBytes)
}
