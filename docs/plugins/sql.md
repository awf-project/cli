# Run SQL operations in a workflow

Use `awf-plugin-sql` to call a database adapter and read structured results in later steps.
This guide uses PostgreSQL to return a single bound value without creating a table.
The manifest targets AWF 0.13.0 or later. Release compatibility with the
tagged binaries and live database behavior still need verification.
This checkout includes the SQL plugin. The example below requires a separately
installed `sql-postgres` adapter from Feature 34 that advertises `query`
with the inputs and outputs shown here. The adapter handles connections,
parameter binding and transaction execution.

## Install and authorize the plugin

From the repository root, build the plugin and copy its [manifest](../../plugins/sql/plugin.yaml)
into a fresh project plugin directory.

```sh
export AWF_PLUGINS_PATH="$PWD/.awf/plugins"
export AWF_WORKFLOWS_PATH="$PWD/.awf/workflows"
export SQL_STORAGE="$(mktemp -d)"
mkdir -p "$AWF_PLUGINS_PATH/sql" "$AWF_WORKFLOWS_PATH" "$SQL_STORAGE/plugins"
go build -o "$AWF_PLUGINS_PATH/sql/awf-plugin-sql" ./plugins/sql
cp plugins/sql/plugin.yaml "$AWF_PLUGINS_PATH/sql/"
```

Place the adapter's `plugin.yaml` and `awf-plugin-sql-postgres` executable in
`$AWF_PLUGINS_PATH/sql-postgres/`. The shipped SQL manifest allows the six
canonical operations on each of the three named SQL adapters. AWF checks that
the target is installed, enabled and advertises the requested operation.
Adapter-specific operations are outside the allowlist. You can narrow the
installed manifest to the calls a deployment needs.

Save these entries in `$SQL_STORAGE/plugins/plugins.json` before starting AWF.
Replace the placeholder with the adapter's connection string for a read-only role.
This example uses private temporary storage. Remove it after testing. Keep credentials
in the adapter configuration and out of workflows.

```json
{
  "sql": {"enabled": true, "config": {"backend": "postgres", "default_limit": 10}},
  "sql-postgres": {"enabled": true, "config": {"connection_string": "<your PostgreSQL DSN>"}}
}
```

## Run a bound query

Save this workflow as `$AWF_WORKFLOWS_PATH/sql-read.yaml`.

```yaml
name: sql-read
version: "1.0.0"
inputs:
  - name: value
    type: string
    required: true
states:
  initial: read
  read:
    type: operation
    operation: sql.query
    inputs:
      sql: 'SELECT $1::text AS value'
      params: ["{{inputs.value}}"]
      limit: 1
      timeout: 5
    on_success: done
  done:
    type: terminal
    status: success
```

Run both commands from the same directory and shell.

```sh
awf --storage "$SQL_STORAGE" validate sql-read
awf --storage "$SQL_STORAGE" run sql-read --input "value=O'Reilly"
```

The apostrophe stays in the parameter. Expect this object at `States.read.Response`
in the saved execution state. A later step can read `{{states.read.Response.count}}`.

```json
{
  "columns": ["value"],
  "rows": [{"value": "O'Reilly"}],
  "count": 1,
  "output": "SQL operation succeeded"
}
```

Keep SQL text and identifiers under workflow author control. AWF expands templates
before dispatch, so put user values only in `params`, even inside transactions.
Supply strings, numbers, booleans or null in placeholder order.

## Choose an operation

Every operation accepts a `backend` override. The plugin still requires a configured
default of `postgres`, `mysql` or `mariadb`. It routes each call to
`sql-<backend>.<verb>` without rewriting SQL. For example, to switch the query to
MySQL, enable and configure `sql-mysql`, set
`backend: mysql` in the step inputs and use `SELECT ? AS value`.

A question mark marks an optional field. Each successful response also has `output`.

| Operation | Inputs | Response fields |
| --- | --- | --- |
| `sql.query` | `sql`, `params?`, `limit?`, `timeout?` | `rows`, `columns`, `count` |
| `sql.execute` | `sql`, `params?`, `timeout?` | `rows_affected`, `last_id?` |
| `sql.transaction` | `statements`, `timeout?` | `results`, `committed` |
| `sql.schema` | `table`, `schema?`, `database?` | `columns`, `constraints`, `indexes` |
| `sql.tables` | `schema?`, `database?`, `pattern?` | `tables` |
| `sql.explain` | `sql`, `params?`, `analyze?` | `plan`, `execution_time?`, `rows?` |

- A query uses `limit`, then `default_limit`, then 100 rows. Both settings accept integers from 1 to 1,000. The adapter must bound the read. The plugin rejects excess rows and any projected result larger than 1 MiB.
- A positive integer `timeout` sets a deadline in seconds. Omitting the field leaves it unset. An explicit zero passes through to the adapter. Neither adds a local deadline. Parent cancellation still applies.
- Use `sql.execute` for a single insert, update or delete. For a transaction, supply a nonempty ordered list of statements, each with its own `sql` and optional `params`. AWF sends the whole batch to the adapter in one call.
- The adapter must commit the batch atomically or roll it back on failure. The plugin accepts success only with `committed: true` and one query or write result per statement, in order. The batch can return up to 1,000 rows in total.
- `analyze` defaults to false. Check adapter support before enabling it, as analysis can execute the statement.

## Adapter response contract

- Query results contain `columns` as an ordered array of unique strings, `rows`
  as an array of JSON objects with exactly those column names as keys, and
  `count` equal to the number of rows. Return empty arrays as `[]` and preserve
  SQL NULL as JSON `null`.
- Write results contain a nonnegative integer `rows_affected`. If an ID is
  available, return `last_id` as an unsigned decimal string, such as `"42"`,
  with no leading zeros except for `"0"`. Omit the field when unavailable.
- Schema metadata contains three arrays. Column objects have string `name` and
  `type` plus boolean `nullable`. Constraint objects have string `name` and
  `type` plus an ordered string array `columns`. Index objects have string
  `name`, boolean `unique` and an ordered string array `columns`. Table listings
  contain objects with string `name` and optional string `schema` and `database`.
- A successful transaction returns `committed: true` and one result per input
  statement in the same order. Each entry has either the query fields or the
  write fields. Report a failed transaction as an operation failure without
  publishing partial results.
- Explain results contain a string `plan` and may include `execution_time` in
  nonnegative milliseconds and `rows` as a nonnegative integer.

The adapter and database role enforce read-only execution. `sql.query` forwards
SQL to the adapter and does not by itself guarantee read-only behavior.

## Troubleshoot a failed call

If delegation is denied, check the exact operation in the installed SQL manifest.
For an unavailable adapter,
check its directory, executable and enabled state in the same storage used by
`awf run`. If you see `Invalid SQL adapter response`, check the returned fields
and limits. For a write, verify the database state before retrying.

## Verify routing without a database

From the repository root, run the [recording adapter test](../../tests/integration/sql_operations_test.go)
to check the query above, its bound value and the response available to later
steps. This test needs no credentials. Testing database execution and rollback
is covered by [Feature 34](https://github.com/awf-project/airlock-vault/issues/34)
and requires the real adapters and disposable databases. CI runs the recorded
SQL workflows through AWF and RPC with simulated adapters.

```sh
go test -tags=integration -count=1 -run '^TestWorkflowSQLRoutesOperations$/^postgres_bound_query$' ./tests/integration
```
