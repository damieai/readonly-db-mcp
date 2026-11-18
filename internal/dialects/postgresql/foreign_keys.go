package postgresql

import (
	"context"

	"github.com/your-org/readonly-db-mcp/internal/core"
)

const foreignKeysSQL = `
SELECT cn.nspname, child.relname, fk.conname, pn.nspname, parent.relname,
       pos.i, ca.attname, pa.attname
  FROM pg_catalog.pg_constraint fk
  JOIN pg_catalog.pg_class child ON child.oid = fk.conrelid
  JOIN pg_catalog.pg_namespace cn ON cn.oid = child.relnamespace
  JOIN pg_catalog.pg_class parent ON parent.oid = fk.confrelid
  JOIN pg_catalog.pg_namespace pn ON pn.oid = parent.relnamespace
 CROSS JOIN LATERAL pg_catalog.generate_subscripts(fk.conkey, 1) pos(i)
  JOIN pg_catalog.pg_attribute ca ON ca.attrelid = child.oid AND ca.attnum = fk.conkey[pos.i]
  JOIN pg_catalog.pg_attribute pa ON pa.attrelid = parent.oid AND pa.attnum = fk.confkey[pos.i]
 WHERE fk.contype = 'f'
   AND ((cn.nspname = $1 AND child.relname = $2) OR (pn.nspname = $1 AND parent.relname = $2))
   AND pg_catalog.has_schema_privilege(cn.oid, 'USAGE') AND pg_catalog.has_schema_privilege(pn.oid, 'USAGE')
   AND pg_catalog.has_table_privilege(child.oid, 'SELECT') AND pg_catalog.has_table_privilege(parent.oid, 'SELECT')
 ORDER BY fk.oid, pos.i`

func (t *Target) describeForeignKeys(ctx context.Context, schema, table string) (*[]core.ForeignKey, error) {
	rows, err := t.db.QueryContext(ctx, foreignKeysSQL, schema, table)
	if err != nil {
		return nil, sanitize(err)
	}
	defer rows.Close()
	return core.ReadForeignKeys(rows, t.allowed, t.denied, t.limits.MaxResultBytes)
}
