# Order, payment and refund reconciliation

Ask the agent: “Using the declared relationships in the billing schema, which
orders have a difference between net receipts and the amount due? Show the
entries behind tenant 1's order 11.” The same fixture and queries work on MySQL
8 and PostgreSQL 15–17. The acceptance run below exercises the public MCP tools.

## Discover the joins

Use `schema_list_tables` to find the visible billing tables. Call
`schema_describe_table` on `billing.orders`, `billing.payments` and
`billing.refunds`. Start from either end of a relationship. The child owns the
constraint and the parent owns the referenced columns. On `billing.orders`,
the visible incoming constraint looks like this:

```json
{
  "name": "payments_order",
  "child_schema": "billing",
  "child_table": "payments",
  "parent_schema": "billing",
  "parent_table": "orders",
  "columns": [
    {"child": "tenant_id", "parent": "tenant_id"},
    {"child": "order_id", "parent": "id"}
  ]
}
```

Use every pair in the returned order. Tenant 1 and tenant 2 reuse order and
payment IDs. A join on the ID alone mixes their money. Describing
`billing.provider_notes` returns `"foreign_keys": []` even though it has an
`order_id` column. Only the database declaration supplies an edge.

Relationship discovery uses the target's allowed schemas and denied tables at
both ends. This release reports constraints when it can establish whole-table
SELECT access on both endpoints. Column-only grants can expose part of a
composite key in a native catalog, so these edges are omitted. This also means
an empty array describes the visible scope. Existing metadata caching, fresh
reads and result-byte limits apply to the full table description.

## Run the reconciliation

Send [differences.sql](differences.sql) and [entries.sql](entries.sql) together
in one `query_batch` for the same target. In the entries template, replace the
two named slots with the target's parameter markers (`?, ?` on MySQL,
`$1, $2` on PostgreSQL), then pass `parameters: [1, 11]`. The acceptance test
does this automatically. Check that both results completed without row or cell
truncation before reporting a total.

The fixture uses one currency and integer cents. Each payment and refund is
posted. The order's `due_cents` is the expected final net amount. First total
refunds per payment, then total payments and refunds per order. This counts
each payment once even when it has multiple refunds. A left join from orders
keeps unpaid orders in the report.

| Tenant | Order | Due | Paid | Refunded | Net received minus due |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 11 | 4500 | 5000 | 1000 | −500 |
| 2 | 10 | 7000 | 7500 | 0 | +500 |
| 2 | 12 | 2000 | 0 | 0 | −2000 |

Total difference is **−2000 cents**. Tenant 1's order 10 balances despite
two payments and two refunds. For tenant 1's order 11 the underlying entries
are payment 23 (+5000) and refund 33 (−1000).

## Reproduce the acceptance run

1. Create a fresh MySQL database or PostgreSQL schema named `billing` in a
   disposable instance. Run [fixture.sql](fixture.sql) once as the provisioning
   identity. All MCP operations in the example use a separate SELECT-only reader.
2. Give the reader table-level SELECT on `orders`, `payments`, `refunds`,
   `provider_notes` and `private_adjustments`. On `partial_allocations` grant
   only `SELECT (tenant_id)`. For PostgreSQL also grant schema USAGE and apply
   the repository's normal read-only role setup.
3. Use the MySQL and/or PostgreSQL target settings from
   [the example configuration](../../configs/example.yaml). Configure
   `allowed_schemas: [billing]` and `denied_tables: [billing.private_adjustments]`.
   Put only the prepared fixture targets in this configuration. The test
   runs the same assertions against every included target.

```sh
READONLY_DB_MCP_RECONCILIATION_CONFIG=/path/to/fixture-targets.yaml \
  go test ./internal/mcpserver -run '^TestReconciliationMCP$' -count=1 -v
```
