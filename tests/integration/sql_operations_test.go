//go:build integration

// Feature: 35

package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/awf-project/cli/internal/infrastructure/store"
	"github.com/awf-project/cli/internal/interfaces/cli"
	"github.com/awf-project/cli/pkg/plugin/sdk"
	pluginv1 "github.com/awf-project/cli/proto/plugin/v1"
	"github.com/google/uuid"
	goplugin "github.com/hashicorp/go-plugin"
	_ "github.com/lib/pq" // Independent connection for observing adapter writes and cancellation.
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	sqlPostgres  delegationFixtureRole = "sql-postgres"
	sqlMySQL     delegationFixtureRole = "sql-mysql"
	sqlMariaDB   delegationFixtureRole = "sql-mariadb"
	sqlPrivate                         = "adapter-private-marker"
	sqlCancelled                       = "sql-cancelled"
	sqlQuery                           = "SELECT $1::text AS value"
	sqlBatch                           = `{"statements":[{"sql":"INSERT INTO items VALUES ($1)","params":["first"]},{"sql":"UPDATE items SET value=$1 WHERE value=$2","params":["second","first"]}]}`
)

func (p *delegationFixturePlugin) recordSQL(ctx context.Context, name string, in map[string]any) (*sdk.OperationResult, error) {
	if err := p.record(delegationEventExecute, name, in); err != nil {
		return nil, err
	}
	scenario := p.config["scenario"]
	switch scenario {
	case "deadline":
		<-ctx.Done()
		if err := p.record(sqlCancelled, name, nil); err != nil {
			return nil, err
		}
		return nil, ctx.Err()
	case "failed_transaction", "unsupported_analyze":
		return &sdk.OperationResult{Error: sqlPrivate, Output: sqlPrivate, Data: map[string]any{"results": []any{map[string]any{"rows_affected": 1}}}}, nil
	}
	data := map[string]any{"adapter_only": sqlPrivate, "output": sqlPrivate}
	switch name {
	case "query":
		data["columns"] = []string{"value"}
		data["rows"] = []any{map[string]any{"value": "O'Reilly"}}
		data["count"] = 1
		if scenario == "malformed_response" {
			data["count"] = 2
		}
	case "execute":
		data["rows_affected"] = 1
		if scenario == "insert" {
			data["last_id"] = "42"
		}
		if scenario == "delete" {
			data["rows_affected"] = 0
		}
	case "transaction":
		data["results"] = []any{map[string]any{"rows_affected": 1, "last_id": "42"}, map[string]any{"rows_affected": 2}}
		data["committed"] = true
	case "schema":
		data["columns"] = []any{map[string]any{"name": "id", "type": "int", "nullable": false}}
		data["constraints"] = []any{map[string]any{"name": "pk", "type": "primary", "columns": []string{"id"}}}
		data["indexes"] = []any{map[string]any{"name": "idx", "unique": true, "columns": []string{"id"}}}
	case "tables":
		data["tables"] = []any{map[string]any{"name": "items"}}
	case "explain":
		data["plan"] = "index scan"
	default:
		return nil, errors.New("unexpected SQL recorder operation")
	}
	return sdk.NewSuccessResult(sqlPrivate, data), nil
}

func sqlFixture(t *testing.T, binary, scenario string, target delegationFixtureRole) *delegationFixture {
	t.Helper()
	manifests := []delegationManifest{{role: "sql", binaryPath: binary, manifestPath: "../../plugins/sql/plugin.yaml"}, {role: delegationFixtureRoleCaller}}
	config := map[string]any{"backend": "postgres"}
	if scenario != "fallback_limit" {
		config["default_limit"] = 10
	}
	states := map[delegationFixtureRole]delegationPluginState{"sql": {Enabled: true, Config: config}, delegationFixtureRoleCaller: {Enabled: true}}
	if scenario != "missing" {
		manifests = append(manifests, delegationManifest{role: target})
		states[target] = delegationPluginState{Enabled: scenario != "disabled", Config: map[string]any{"scenario": scenario, "connection_string": "dsn-private-marker"}}
	}
	f := prepareDelegationFixture(t, manifests)
	t.Setenv("AWF_SQL_RECORDER_UNAVAILABLE", "")
	if scenario == "unavailable" {
		t.Setenv("AWF_SQL_RECORDER_UNAVAILABLE", string(target))
	}
	if scenario == "denied" {
		path := filepath.Join(f.paths.Plugins, "sql", "plugin.yaml")
		source, err := os.ReadFile(path)
		require.NoError(t, err)
		updated := strings.Replace(string(source), "    - sql-postgres.query\n", "", 1)
		require.NotEqual(t, string(source), updated)
		require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
	}
	f.writePluginState(f.paths.Storage, states)
	return f
}

func sqlWorkflow(verb, inputs string, fields ...string) string {
	var capture strings.Builder
	for _, field := range fields {
		fmt.Fprintf(&capture, "      %s: '{{states.read.Response.%s}}'\n", field, field)
	}
	return fmt.Sprintf(`name: sql-read
version: "1.0.0"
inputs:
  - name: value
    type: string
    required: true
  - name: selector
    type: string
    default: postgres
states:
  initial: read
  read:
    type: operation
    operation: sql.%s
    inputs: %s
    on_success: capture
  capture:
    type: operation
    operation: caller.capture
    inputs:
%s    on_success: done
  done:
    type: terminal
    status: success
`, verb, inputs, capture.String())
}

type sqlInfoClient struct {
	goplugin.NetRPCUnsupportedPlugin
}

func (*sqlInfoClient) GRPCServer(*goplugin.GRPCBroker, *grpc.Server) error {
	return errors.New("client only")
}

func (*sqlInfoClient) GRPCClient(_ context.Context, _ *goplugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return pluginv1.NewPluginServiceClient(conn), nil
}

func probeSQLVersion(t *testing.T, binary string) {
	t.Helper()
	client := goplugin.NewClient(&goplugin.ClientConfig{
		HandshakeConfig: sdk.Handshake, Plugins: goplugin.PluginSet{"awf-plugin": &sqlInfoClient{}},
		Cmd:              exec.CommandContext(t.Context(), binary), //nolint:gosec // Built from this checkout in a test-owned directory.
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC}, AutoMTLS: true,
	})
	defer client.Kill()
	rpc, err := client.Client()
	require.NoError(t, err)
	dispensed, err := rpc.Dispense("awf-plugin")
	require.NoError(t, err)
	service, ok := dispensed.(pluginv1.PluginServiceClient)
	require.True(t, ok)
	info, err := service.GetInfo(t.Context(), &pluginv1.GetInfoRequest{})
	require.NoError(t, err)
	require.Equal(t, "1.0.0", info.Version)
	_, err = service.Shutdown(t.Context(), &pluginv1.ShutdownRequest{})
	require.NoError(t, err)
}

func sqlExecutions(records []delegationFixtureRecord) int {
	return countDelegationRecords(records, func(r delegationFixtureRecord) bool {
		return r.Event == delegationEventExecute || r.Event == delegationEventCapture
	})
}

func TestWorkflowSQLUsesInstalledSchemas(t *testing.T) {
	binary := buildTrackerFunctionalBinary(t, "sql")
	for _, name := range []string{"valid_workflow", "missing_required_fields"} {
		t.Run(name, func(t *testing.T) {
			f := sqlFixture(t, binary, name, sqlPostgres)
			inputs := `{"sql":"SELECT 1"}`
			if name == "valid_workflow" {
				probeSQLVersion(t, filepath.Join(f.paths.Plugins, "sql", "awf-plugin-sql"))
			} else {
				inputs = `{"limit":1}`
			}
			f.writeWorkflow("sql-read", sqlWorkflow("query", inputs, "count"))
			cmd, cleanup := cli.NewRootCommandAutoFacade()
			defer cleanup()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"--storage", f.paths.Storage, "--no-color", "validate", "sql-read"})
			err := cmd.ExecuteContext(t.Context())
			assert.Zero(t, sqlExecutions(f.coordinator.snapshot()))
			if name == "valid_workflow" {
				require.NoError(t, err, out.String())
				assert.Contains(t, out.String(), "is valid")
			} else {
				require.Error(t, err)
				diagnostic := out.String() + err.Error()
				assert.Contains(t, diagnostic, `required field "sql"`)
			}
		})
	}
}

func sqlState(t *testing.T, storage string) map[string]any {
	t.Helper()
	states := store.NewJSONStore(filepath.Join(storage, "states"))
	ids, err := states.List(t.Context())
	require.NoError(t, err)
	require.Len(t, ids, 1)
	execution, err := states.Load(t.Context(), ids[0])
	require.NoError(t, err)
	require.Contains(t, execution.States, "read")
	return execution.States["read"].Response
}

func sqlEncoded(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

func TestWorkflowSQLRoutesOperations(t *testing.T) {
	binary := buildTrackerFunctionalBinary(t, "sql")
	const (
		queryResult   = `{"columns":["value"],"rows":[{"value":"O'Reilly"}],"count":1}`
		queryInputs   = `{"sql":"SELECT $1::text AS value","params":["{{inputs.value}}"],"limit":1,"timeout":5}`
		override      = `{"backend":"{{inputs.selector}}","sql":"SELECT ? AS value","params":["{{inputs.value}}"],"limit":1,"timeout":5}`
		overrideCall  = `{"sql":"SELECT ? AS value","params":["O'Reilly"],"limit":1,"timeout":5}`
		defaultInputs = `{"sql":"SELECT $1::text AS value","params":["{{inputs.value}}"]}`
	)
	cases := []struct {
		name, verb             string
		target                 delegationFixtureRole
		inputs, call, response string
		capture                map[string]string
	}{
		{"postgres_bound_query", "query", sqlPostgres, queryInputs, `{"sql":"SELECT $1::text AS value","params":["O'Reilly"],"limit":1,"timeout":5}`, queryResult, map[string]string{"count": "1"}},
		{"mysql_override", "query", sqlMySQL, override, overrideCall, queryResult, map[string]string{"count": "1"}},
		{"mariadb_override", "query", sqlMariaDB, override, overrideCall, queryResult, map[string]string{"count": "1"}},
		{"configured_limit", "query", sqlPostgres, defaultInputs, `{"sql":"SELECT $1::text AS value","params":["O'Reilly"],"limit":10}`, queryResult, map[string]string{"count": "1"}},
		{"fallback_limit", "query", sqlPostgres, defaultInputs, `{"sql":"SELECT $1::text AS value","params":["O'Reilly"],"limit":100}`, queryResult, map[string]string{"count": "1"}},
		{"insert", "execute", sqlPostgres, `{"sql":"INSERT INTO items VALUES ($1)","params":["first"]}`, "", `{"rows_affected":1,"last_id":"42"}`, map[string]string{"rows_affected": "1", "last_id": "42"}},
		{"update", "execute", sqlPostgres, `{"sql":"UPDATE items SET value=$1","params":["next"]}`, "", `{"rows_affected":1}`, map[string]string{"rows_affected": "1"}},
		{"delete", "execute", sqlPostgres, `{"sql":"DELETE FROM items WHERE id=$1","params":[2]}`, "", `{"rows_affected":0}`, map[string]string{"rows_affected": "0"}},
		{"ordered_transaction", "transaction", sqlPostgres, sqlBatch, "", `{"results":[{"rows_affected":1,"last_id":"42"},{"rows_affected":2}],"committed":true}`, map[string]string{"committed": "true"}},
		{"schema", "schema", sqlPostgres, `{"table":"items"}`, "", `{"columns":[{"name":"id","type":"int","nullable":false}],"constraints":[{"name":"pk","type":"primary","columns":["id"]}],"indexes":[{"name":"idx","unique":true,"columns":["id"]}]}`, map[string]string{"columns": "id", "constraints": "pk", "indexes": "idx"}},
		{"tables", "tables", sqlPostgres, `{"pattern":"item%"}`, "", `{"tables":[{"name":"items"}]}`, map[string]string{"tables": "items"}},
		{"explain", "explain", sqlPostgres, `{"sql":"SELECT 1","analyze":false}`, "", `{"plan":"index scan"}`, map[string]string{"plan": "index scan"}},
		{"analyze_default", "explain", sqlPostgres, `{"sql":"SELECT 1"}`, `{"sql":"SELECT 1","analyze":false}`, `{"plan":"index scan"}`, map[string]string{"plan": "index scan"}},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			f := sqlFixture(t, binary, tc.name, tc.target)
			fields := make([]string, 0, len(tc.capture))
			for key := range tc.capture {
				fields = append(fields, key)
			}
			f.writeWorkflow("sql-read", sqlWorkflow(tc.verb, tc.inputs, fields...))
			result := f.executeCommand(t.Context(), f.paths.Storage, "run", "sql-read", "--input", "value=O'Reilly", "--input", "selector="+strings.TrimPrefix(string(tc.target), "sql-"))
			require.NoError(t, result.Err, result.Stderr)
			require.Equal(t, 2, sqlExecutions(result.Records))
			call := requireDelegationRecord(t, result.Records, func(r delegationFixtureRecord) bool {
				return r.Event == delegationEventExecute && r.Role == tc.target && r.Operation == tc.verb
			})
			want := tc.call
			if want == "" {
				want = tc.inputs
			}
			assert.JSONEq(t, want, sqlEncoded(t, call.Inputs))
			response := sqlState(t, f.paths.Storage)
			assert.Equal(t, "SQL operation succeeded", response["output"])
			delete(response, "output")
			assert.JSONEq(t, tc.response, sqlEncoded(t, response))
			captured := requireDelegationRecord(t, result.Records, func(r delegationFixtureRecord) bool {
				return r.Event == delegationEventCapture && r.Role == delegationFixtureRoleCaller
			})
			for key, value := range tc.capture {
				if tc.verb == "schema" || tc.verb == "tables" {
					assert.Contains(t, captured.Inputs[key], value)
				} else {
					assert.Equal(t, value, captured.Inputs[key])
				}
			}
		})
	}
}

func runSQLWithLogs(t *testing.T, f *delegationFixture) delegationCommandResult {
	t.Helper()
	stream, err := os.CreateTemp(f.paths.Root, "host-*.log")
	require.NoError(t, err)
	previousOut, previousErr, previousWriter := os.Stdout, os.Stderr, log.Writer()
	defer func() {
		os.Stdout, os.Stderr = previousOut, previousErr
		log.SetOutput(previousWriter)
		require.NoError(t, stream.Close())
	}()
	os.Stdout, os.Stderr = stream, stream
	log.SetOutput(stream)
	return f.executeCommand(t.Context(), f.paths.Storage, "run", "sql-read", "--input", "value=param-private-marker")
}

func TestWorkflowSQLRejectsInvalidDispatch(t *testing.T) {
	binary := buildTrackerFunctionalBinary(t, "sql")
	const query = `{"sql":"SELECT $1::text AS value","params":["{{inputs.value}}"]}`
	cases := []struct {
		name, verb, inputs, diagnostic string
		calls                          int
	}{
		{"missing", "query", query, string(sdk.DelegationErrorCodeTargetMissing), 0},
		{"disabled", "query", query, string(sdk.DelegationErrorCodeDisabled), 0},
		{"unavailable", "query", query, string(sdk.DelegationErrorCodeTargetUnavailable), 0},
		{"unadvertised", "query", query, string(sdk.DelegationErrorCodeOperationUnknown), 0},
		{"denied", "query", query, string(sdk.DelegationErrorCodeDenied), 0},
		{"invalid_limit", "query", `{"sql":"SELECT $1::text AS value","limit":0}`, "invalid", 0},
		{"invalid_batch", "transaction", `{"statements":[{"sql":"DELETE FROM items"},{"sql":" "}]}`, "invalid", 0},
		{"malformed_response", "query", query, "Invalid SQL adapter response", 1},
		{"failed_transaction", "transaction", sqlBatch, "", 1},
		{"unsupported_analyze", "explain", `{"sql":"SELECT 1","analyze":true}`, "", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := sqlFixture(t, binary, tc.name, sqlPostgres)
			field := map[string]string{"query": "count", "transaction": "committed", "explain": "plan"}[tc.verb]
			f.writeWorkflow("sql-read", sqlWorkflow(tc.verb, tc.inputs, field))
			result := runSQLWithLogs(t, f)
			require.Error(t, result.Err)
			if tc.diagnostic != "" {
				assert.Contains(t, strings.ToLower(result.Err.Error()), strings.ToLower(tc.diagnostic))
			}
			switch tc.name {
			case "missing":
				assert.Contains(t, result.Err.Error(), "Install the SQL adapter")
			case "disabled":
				assert.Contains(t, result.Err.Error(), "Enable the SQL adapter")
			}
			assert.Equal(t, tc.calls, sqlExecutions(result.Records))
			assert.Zero(t, countDelegationRecords(result.Records, func(r delegationFixtureRecord) bool { return r.Event == delegationEventCapture }))
			if tc.calls == 1 {
				call := requireDelegationRecord(t, result.Records, func(r delegationFixtureRecord) bool {
					return r.Role == sqlPostgres && r.Event == delegationEventExecute && r.Operation == tc.verb
				})
				switch tc.name {
				case "unsupported_analyze":
					assert.Equal(t, true, call.Inputs["analyze"])
				case "failed_transaction":
					assert.JSONEq(t, sqlBatch, sqlEncoded(t, call.Inputs))
				}
				assert.Empty(t, sqlState(t, f.paths.Storage))
			}
			audit, err := os.ReadFile(f.paths.AuditLog)
			require.NoError(t, err)
			result.Stderr += "\n" + result.Err.Error() + "\n" + string(audit)
			assertJiraFunctionalConfidentiality(t, f.paths.Root, result, sqlPrivate, "param-private-marker", "dsn-private-marker", sqlQuery, "DELETE FROM items", "INSERT INTO items", "UPDATE items SET", "SELECT 1", "sql-mysql.query", "delegation_scope_id")
		})
	}
}

func TestWorkflowSQLStopsOnDeadline(t *testing.T) {
	f := sqlFixture(t, buildTrackerFunctionalBinary(t, "sql"), "deadline", sqlPostgres)
	f.writeWorkflow("sql-read", sqlWorkflow("query", `{"sql":"SELECT 1","timeout":1}`, "count"))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	command := f.executeAsync(ctx, f.paths.Storage, "sql-read", []string{"value=unused"})
	waitEvent := func(event string, pid int) delegationFixtureRecord {
		t.Helper()
		match := func(r delegationFixtureRecord) bool {
			return r.Role == sqlPostgres && r.Event == event && (pid == 0 || r.PID == pid)
		}
		require.Eventually(t, func() bool {
			_, found := findDelegationRecord(f.coordinator.snapshot(), match)
			if found {
				return true
			}
			select {
			case <-command.done:
				return true
			default:
				return false
			}
		}, 8*time.Second, 10*time.Millisecond)
		return requireDelegationRecord(t, f.coordinator.snapshot(), match)
	}
	start := waitEvent(delegationEventExecute, 0)
	require.Positive(t, start.PID)
	assert.Equal(t, "query", start.Operation)
	assert.Equal(t, float64(1), start.Inputs["timeout"])
	stopped := waitEvent(sqlCancelled, start.PID)
	assert.Greater(t, stopped.Sequence, start.Sequence)
	select {
	case <-command.done:
	case <-ctx.Done():
		t.Fatal("host did not stop after SQL deadline")
	}
	result := command.wait()
	require.Error(t, result.Err)
	assert.Contains(t, result.Err.Error(), string(sdk.DelegationErrorCodeDeadlineExceeded))
	assert.Equal(t, 1, sqlExecutions(result.Records))
	waitEvent(delegationEventProcessExited, start.PID)
	require.Eventually(t, func() bool { return errors.Is(syscall.Kill(start.PID, 0), syscall.ESRCH) }, 3*time.Second, 10*time.Millisecond)
}

func TestWorkflowSQLPostgresPersistence(t *testing.T) {
	if os.Getenv("AWF_TEST_REAL_SQL") != "1" {
		t.Skip("requires a disposable PostgreSQL schema and installed production adapter")
	}
	dir, dsn := os.Getenv("PG_PLUGIN_DIR"), os.Getenv("PG_TEST_DSN")
	require.True(t, filepath.IsAbs(dir), "PG_PLUGIN_DIR must be absolute")
	require.NotEmpty(t, dsn, "PG_TEST_DSN is required")
	t.Setenv("PG_TEST_DSN", "")
	binary := buildTrackerFunctionalBinary(t, "sql")
	f := prepareDelegationFixture(t, []delegationManifest{
		{role: "sql", binaryPath: binary, manifestPath: "../../plugins/sql/plugin.yaml"},
		{role: sqlPostgres, binaryPath: filepath.Join(dir, "awf-plugin-sql-postgres"), manifestPath: filepath.Join(dir, "plugin.yaml")},
	})
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var schema string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema))
	require.NotEqual(t, "public", schema, "use a dedicated test schema")
	table := "awf_sql_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = db.ExecContext(ctx, "CREATE TABLE "+table+" (id integer primary key, value text not null)")
	require.NoError(t, err)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, dropErr := db.ExecContext(cleanup, "DROP TABLE "+table)
		assert.NoError(t, dropErr)
	}()
	prepare := func(name, verb string, inputs map[string]any, transitions string) string {
		storage := f.newStorage(name)
		f.writePluginState(storage, map[delegationFixtureRole]delegationPluginState{
			"sql":       {Enabled: true, Config: map[string]any{"backend": "postgres", "default_limit": 10}},
			sqlPostgres: {Enabled: true, Config: map[string]any{"connection_string": dsn}},
		})
		f.writeWorkflow(name, fmt.Sprintf(`name: %s
version: "1.0.0"
states:
  initial: read
  read:
    type: operation
    operation: sql.%s
    inputs: %s
    on_success: done
%s  done:
    type: terminal
    status: success
`, name, verb, sqlEncoded(t, inputs), transitions))
		return storage
	}
	run := func(name, verb string, inputs map[string]any) map[string]any {
		storage := prepare(name, verb, inputs, "")
		result := f.executeCommand(ctx, storage, "run", name)
		require.NoError(t, result.Err)
		return sqlState(t, storage)
	}
	checkRows := func(want string) {
		var got string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT string_agg(value, ',' ORDER BY id) FROM "+table).Scan(&got))
		require.Equal(t, want, got)
	}
	insert := func(id int, value string) map[string]any {
		return map[string]any{"sql": "INSERT INTO " + table + " VALUES ($1,$2)", "params": []any{id, value}}
	}
	assert.EqualValues(t, 1, run("add", "execute", insert(1, "first"))["rows_affected"])
	checkRows("first")
	assert.EqualValues(t, 1, run("change", "execute", map[string]any{"sql": "UPDATE " + table + " SET value=$1 WHERE id=$2", "params": []any{"updated", 1}})["rows_affected"])
	checkRows("updated")
	batch := func(a, b int) map[string]any {
		return map[string]any{"statements": []any{insert(a, "second"), insert(b, "third")}}
	}
	committed := run("commit", "transaction", batch(2, 3))
	require.Equal(t, true, committed["committed"])
	require.Len(t, committed["results"], 2)
	checkRows("updated,second,third")
	storage := prepare("duplicate", "transaction", batch(4, 1), "")
	require.Error(t, f.executeCommand(ctx, storage, "run", "duplicate").Err)
	checkRows("updated,second,third")
	read := "SELECT value FROM " + table + " ORDER BY id"
	limited := run("limited", "query", map[string]any{"sql": read, "limit": 2})
	assert.EqualValues(t, 2, limited["count"])
	assert.JSONEq(t, `[{"value":"updated"},{"value":"second"}]`, sqlEncoded(t, limited["rows"]))
	assert.EqualValues(t, 1, run("remove", "execute", map[string]any{"sql": "DELETE FROM " + table + " WHERE id=$1", "params": []any{3}})["rows_affected"])
	checkRows("updated,second")
	meta := run("describe", "schema", map[string]any{"table": table, "schema": schema})
	assert.Contains(t, sqlEncoded(t, meta["columns"]), "value")
	assert.NotEmpty(t, meta["constraints"])
	assert.NotEmpty(t, meta["indexes"])
	listing := run("list", "tables", map[string]any{"schema": schema, "pattern": table})
	assert.Contains(t, sqlEncoded(t, listing["tables"]), table)
	assert.NotEmpty(t, run("plan", "explain", map[string]any{"sql": read})["plan"])
	checkPostgresCancellation(t, f, db, ctx, table, prepare("slow", "query", map[string]any{
		"sql": "SELECT pg_sleep(30) AS wait FROM " + table + " LIMIT 1", "timeout": 3,
	}, `    on_failure: reuse
  reuse:
    type: operation
    operation: sql.query
    inputs:
      sql: SELECT pg_backend_pid() AS pid
    on_success: done
`))
}

func checkPostgresCancellation(t *testing.T, f *delegationFixture, db *sql.DB, ctx context.Context, table, storage string) {
	t.Helper()
	command := f.executeAsync(ctx, storage, "slow", nil)
	var pid int
	require.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND state='active' AND query LIKE $1`, "%pg_sleep(30)%"+table+"%").Scan(&pid) == nil
	}, 6*time.Second, 30*time.Millisecond)
	require.Eventually(t, func() bool {
		var running bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE pid=$1 AND state='active' AND query LIKE '%pg_sleep(30)%')`, pid).Scan(&running)
		return err == nil && !running
	}, 6*time.Second, 30*time.Millisecond)
	select {
	case <-command.done:
		require.NoError(t, command.wait().Err)
	case <-time.After(8 * time.Second):
		t.Fatal("SQL timeout did not release the workflow")
	}
	states := store.NewJSONStore(filepath.Join(storage, "states"))
	ids, err := states.List(ctx)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	execution, err := states.Load(ctx, ids[0])
	require.NoError(t, err)
	require.Contains(t, execution.States, "read")
	require.Contains(t, execution.States["read"].Error, string(sdk.DelegationErrorCodeDeadlineExceeded))
	require.Contains(t, execution.States, "reuse")
	assert.JSONEq(t, fmt.Sprintf(`[{"pid":%d}]`, pid), sqlEncoded(t, execution.States["reuse"].Response["rows"]))
}
