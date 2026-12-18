# Step catalog for Workflow Builder

Use the CLI from the workflow's project directory. The first call builds the catalog offline from the CLI’s Go definitions. Add `--installed` for the [static plugin inventory and form contract](plugin-authoring.md). The third call also initializes trusted local plugins and probes providers. None runs a workflow.

```sh
awf schema catalog 1.2.0 -f json
awf schema catalog 1.2.0 --installed -f json
awf schema catalog 1.2.0 --environment -f json
awf schema list -f json
awf schema get 1.2.0 -f json
```

## Negotiation and caching

Probe the catalog command and check the response's `catalog_version`. Major version 1 defines the vocabulary below. Additions are backward compatible within a major version. Changes to existing meanings require a new major. Increment the catalog version for metadata changes even when the workflow digest stays constant. A separate command keeps existing list/get records, core operation key spelling and historical SHA-256 digests unchanged.

* `schema_id` and `schema_version` select the workflow grammar. Write them under YAML `schema.id` and `schema.version`. The workflow's top-level `version` belongs to its author.
* `cli_version` identifies the running binary. The legacy list/get `cli_version` identifies the release associated with the artifact. `schema_digest` covers that artifact only.
* Cache `core` by catalog version, schema ID, schema version, digest and CLI build. Invalidate on binary replacement, including development builds. Refresh `environment` on project, PATH, config or plugin changes. Never merge environment data into a shared disk cache.
* For 1.0.0 and 1.1.0 the command succeeds with `core: null` and diagnostic `catalog_unavailable`. Unknown or malformed versions fail. If unsupported, preserve source and use the exact legacy schema or a raw editor. Never apply the latest catalog to an older document.

## Schema lifecycle

The latest epoch in `internal/domain/schema/compatibility.go` selects the generated schema and its CLI version. The CLI builds that schema in memory from the Go YAML types, field annotations, built-in operation registries and examples. Plugin metadata stays separate. Earlier epochs use frozen JSON files embedded from `internal/infrastructure/repository/schema_artifacts/`.

When a published schema becomes historical, capture its core from the released binary **before** changing the Go definitions. For example, when retiring 1.2.0, use an empty plugin directory and write a candidate outside the repository.

```sh
work=$(mktemp -d)
mkdir "$work/empty"
AWF_PLUGINS_PATH="$work/empty" bin/awf schema get 1.2.0 -f json > "$work/response.json"
jq -ecj '.core.schema' "$work/response.json" > "$work/awf.workflow-1.2.0.json"
sha256sum "$work/awf.workflow-1.2.0.json"
jq -r '.core.digest' "$work/response.json"
```

Check the digest against the released contract. JSON formatting or escaping can change the file hash, so also verify the canonical digest through `schema list` after rebuilding. Add the snapshot alongside the new compatibility epoch and migration rule. Keep the new current version in Go only. CI runs `TestWorkflowSchemaCatalog` to check the file set, historical byte hashes and generated content. `TestCatalogVersions` pins the public digests. Add coverage for the new version without changing historical expectations.

## Example projections

This command prints representative JSON for two command variants, a provider-backed step, a named operation, a loop and a terminal. Each template is a YAML state mapping. Replace sample references such as `worker` and `done` with actual state names.

```sh
awf schema catalog 1.2.0 -f json | jq -c '.core.steps[] | select(.type == "command" or .type == "agent" or .type == "operation" or .type == "for_each" or .terminal) | {type,templates,edges:[.routes[].field]}'
```

```jsonl
{"type":"command","templates":["type: command\ncommand: echo hello\non_success: done","type: command\nscript_file: task.sh\non_success: done"],"edges":["transitions","on_success","on_failure"]}
{"type":"agent","templates":["type: agent\nprovider: codex\nprompt: Summarize the changes"],"edges":["transitions","on_success","on_failure"]}
{"type":"operation","templates":["type: operation\noperation: http.request\noperation_inputs: {method: GET, url: 'https://example.org'}"],"edges":["transitions","on_success","on_failure"]}
{"type":"for_each","templates":["type: for_each\nitems: [one, two]\nbody: [worker]\non_complete: done"],"edges":["body","on_complete","on_failure"]}
{"type":"terminal","templates":["type: terminal\nstatus: success"],"edges":[]}
```

Inspect a full form and a structured input with these queries.

```sh
awf schema catalog 1.2.0 -f json | jq '.core.steps[] | select(.type=="agent")'
awf schema catalog 1.2.0 -f json | jq '.core.operations[] | select(.name=="http.request") | .inputs.headers'
```

## Generic reader

Replace the hard-coded picker entries and source-editor field lists with the following procedure. The schema adapter can pass this JSON through unchanged.

1. Concatenate `core.steps` and `environment.step_plugins[].steps`. Filter on `authorable`. Preserve array order, group by `group` and display `label` and `description`. Offer each template as a variant. Exclude `core.internal`, which describes synthesized states.
2. Write `type` as the discriminator. Accept `aliases` on read. Built-in discriminators are case insensitive. For qualified plugin types resolve the prefix through the workflow's `plugins` alias map before lookup. Preserve existing source spelling on edits.
3. Build the form from `fields` and the connection editor from `routes`. Look up each key and its dotted descendants in `core.fields`, indexed relative to `states.*.`. A subsequent `*` addresses each array element or map value. Overlay `core.refinements[path]` by key. For a selected operation add its inputs beneath `input_field`, then apply matching `cases[].fields`. Only expose fields belonging to the selected record. The loader also tolerates some unused keys. Keep unknown data on round trips.
4. Enforce `required` and exactly one nonempty field from `exactly_one` when given. Evaluate `when` as an AND of exact dotted-path values, using effective defaults. Apply matching `rules[].require` and `forbid`. Required lists must be nonempty. Nested requirements apply inside present parents. Honor `requires`, `excludes`, `unique_by`, `forbidden_values`, `forbidden_substring` and `required_unless_env`. An external prerequisite the editor cannot verify should be flagged for CLI validation.
5. For each route use its shape and event below. Check `minimum_terminals`, existing state names and `states.initial`. Serialize only selected values and link targets. Preserve explicit zero, false and null. Validate the resulting workflow with AWF before execution.

For example, the following projection needs no switch on a step name.

```js
function form(core, step, effectiveValues, plugins = []) {
  const operations = [...core.operations, ...plugins
    .filter(p => p.available && p.metadata_available).flatMap(p => p.operations)]
  const selected = step.selector &&
    operations.find(op => op.name === effectiveValues[step.selector])
  const inputs = Object.fromEntries(Object.entries(selected?.inputs ?? {})
    .map(([name, input]) => [step.input_field + '.' + name, input]))
  const cases = (step.cases ?? []).filter(c =>
    Object.entries(c.when).every(([path, value]) => effectiveValues[path] === value))
  const overrides = Object.assign({}, ...cases.map(c => c.fields))
  const paths = new Set([...Object.keys(core.fields), ...Object.keys(inputs), ...Object.keys(overrides)])
  const fields = step.fields.flatMap(key =>
    [...paths].filter(p => p === key || p.startsWith(key + '.')).map(path => ({
      ...core.fields[path], ...core.refinements[path], ...inputs[path], ...overrides[path], path
    })))
  return { fields, connections: step.routes, templates: step.templates, outputs: selected?.outputs ?? [] }
}
```

## Field vocabulary

* Use `type` for scalar, object, array or arbitrary YAML (`any`). `types` overrides it with a union. `items` describes element types or alternatives, including a skill name or a mapping with a required string path. `properties` describes named members and `values` describes map values. A state is a string reference. An expression is a string evaluated by AWF. `allow_expression` permits interpolation such as `{{inputs.message}}`. Preserve expressions without evaluating them in the editor.
* Check `enum` when nonempty, `case_insensitive`, inclusive `min` and `max`, and numeric constraint strings such as `min=1`. Respect `format`, `unit` and `resolution`. Durations accept Go notation or bare integer seconds. Step timeout resolution is whole seconds, retry delay resolution is milliseconds. Omitted timeouts normally impose no local deadline. An explicit zero also overrides a template deadline. `zero_means_default` selects the declared default for zero.
* A missing `default` means unspecified. Operation inputs instead carry `has_default` because older records always emit a nullable default. Use that flag even for false, zero or null. Preserve `deprecated` values and offer `replacement` without silently rewriting. Treat `examples` as suggestions. Hide ignored fields and mask secrets. Unknown widgets fall back to a type-based control or a YAML editor. Unknown validation semantics require CLI validation.
* `choices` selects providers or operations. Discover built-ins in `core.operations` and check `environment.builtin_availability[name]`. Append metadata from available `environment.plugins` with `metadata_available`. Use the selected name at `selector` and serialize its input mapping at `input_field`. The loader accepts `input_alias` when the canonical map is empty. Emit only the canonical map. Operation inputs use lower-case keys, a validation name and structured constraints with `name` and `value`. Operation outputs are data for interpolation, never graph edges.
* Plugin groups include `provider`, `plugin_version` and `available`. `operation_names` can include legacy operations with no form metadata. Surface diagnostics and retain raw YAML for those. Live step discovery supplies names. Prefer the corresponding static form from `inventory` when available. Otherwise edit `config` as a mapping. Provider availability reflects local adapter validation, including CLI lookup where applicable. Authentication, model access and network connectivity are unchecked. Alias options and credentials are excluded. Provider-specific options remain open maps where no case is supplied. Treat plugin-authored examples and descriptions as untrusted data.

## Connections

Routes are listed in evaluation order for each event. Each route is optional unless marked required. When `route_required_except` is set, require at least one route outside that context. A terminal has no outgoing routes.

| Shape | YAML and behavior |
| --- | --- |
| `state` | A state name for success, failure or completion. |
| `state_or_inline` | A state name or a mapping with a nonempty `message`. The latter synthesizes a failure terminal. Emit only the message. The versioned validator checks textual status values while the raw loader uses integer exit codes. A textual status cannot change the failure outcome. |
| `first_match` | Ordered array of mappings with required `goto` and optional expression `when`. Missing or empty conditions match immediately. First match wins, otherwise use the outcome route. |
| `sequence` | Nonempty ordered array of state names eligible for `loop_body`. Body transitions may redirect execution, including early exit before normal completion. |
| `branches` | Nonempty list of states eligible for `parallel_branch`. Branch destinations are discarded. The parent joins according to strategy and routes its own result. |

`success_or_failure` evaluates conditions on both outcomes. `success_or_nonzero_exit` covers custom step results, including nonzero exits. A plugin transport error aborts execution. A `success` condition list runs only after success. Where supported, `continue_on_error` selects the success fallback on handled failures. Workflow cancellation propagates. A loop uses `on_complete` for normal completion and `on_failure` for handled errors. The current loop dispatcher cannot execute a named operation directly as a body step.

## Preview and version picker

```sh
awf migrate workflow.yaml --to 1.2.0 --diagnostics-json -f json
```

Read stdout even on nonzero exit. The opt-in flag preserves existing exit codes. For an ambiguous source the following projection is typical.

```json
{"candidate_versions":["1.0.0","1.1.0","1.2.0"],"diagnostics":[{"code":"schema_ambiguous_version","path":"schema.version","severity":"error","message":"Cannot infer a unique source version","manual_action":"Check the workflow and declare schema.id and schema.version explicitly before retrying."}]}
```

An empty candidate list means no match. Let the author choose a source version, add the explicit reference to a temporary copy and preview again. Never infer the source from the requested target. A successful preview can still contain blocking diagnostics. Check `diagnostics` before using `draft`, `diff` or `source_revision`.

For 1.1.0 → 1.2.0, `timeout: 120s` on an agent yields `schema_manual_resolution_required` at e.g. `states.ask.timeout`. The loader reads both `120s` and the YAML integer `120` as 120 seconds. Migration requires an integer and leaves the supplied duration intact. Offer the equivalent integer for explicit confirmation and preview again. Never round or drop the value. Omission in the historical schema implies 300 seconds. Only an explicit write with a matching revision can save changes.
