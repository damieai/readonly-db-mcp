# SQL plan preflight and cancellation

The fixture runs `query_explain` over an order/payment join with `LIMIT 10`.
It checks that both the native row and the scan/join summary reach the MCP
client. Counts describe optimizer nodes. In particular, PostgreSQL's plan
rows estimate the output of a node, including its filters. MySQL's legacy
format distinguishes examined rows per scan from rows produced by a join
prefix. Root cost uses engine-specific units.
[PostgreSQL EXPLAIN](https://www.postgresql.org/docs/17/sql-explain.html) ·
[MySQL EXPLAIN formats](https://dev.mysql.com/blog-archive/new-json-format-for-explain/)

The cancellation probe submits a read-only aggregate over the four fixture
orders. A second connection using the same reader observes the marked SQL in
MySQL's process list or PostgreSQL's activity view. After observing the probe
running, the test cancels the MCP call or waits for its deadline, polls until
the server stops showing the active statement, and runs a fresh SELECT through
the one-connection MCP pool. The observer polls at 10 ms intervals. A successful
follow-up demonstrates pool capacity is available, including when the driver
replaces a closed physical connection.

## Observations on local disposable instances

MySQL 8.4.13 passed with both versions of its JSON plan format. With format
v2 the limited join reported two full scans and one hash join. PostgreSQL 17.6
reported two sequential scans and one nested loop for the same SQL.

| Engine | Scenario | Client returned | Server observed inactive | Follow-up completed |
| --- | --- | ---: | ---: | ---: |
| MySQL 8.4.13 | Client cancellation | <1 ms | 1002 ms | 1007 ms |
| MySQL 8.4.13 | 400 ms deadline | 402 ms | 403 ms | 409 ms |
| PostgreSQL 17.6 | Client cancellation | <1 ms | 13 ms | 23 ms |
| PostgreSQL 17.6 | 400 ms deadline | 155 ms | 155 ms | 158 ms |

Times are from one run. For explicit cancellation the clock starts at cancel;
for the deadline scenario it starts at dispatch. The manually cancelled request
had a one-second timeout. MySQL's server-side SELECT timer is set from the
remaining request budget. Closing the client connection can leave a CPU-bound
statement active until that timer fires. PostgreSQL used the configured 250 ms
statement-timeout margin. Observed termination times depend on the plan, the
engine's interruption points, network conditions and load.

## Run the verification

Provision the [four-order reconciliation fixture](../../examples/reconciliation/README.md)
on disposable loopback targets. Use the fixture reader and the ordinary target
configuration with `environment: test`, `tls.mode: disabled`,
`limits.per_target_concurrency: 1`, and both connection pool sizes set to one.
Run from the repository root:

```sh
READONLY_DB_MCP_PLAN_CONFIG=/absolute/path/to/fixture-targets.yaml \
  go test ./internal/mcpserver -run '^TestLocalSQLPlanAndCancellation$' -count=1 -v
```

The test prints the observed plan format and all three durations for each engine.
