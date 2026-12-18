# Plugin metadata for Workflow Builder

Run discovery from the workflow project. Start with the static command.

```sh
awf schema catalog 1.2.0 --installed -f json
awf schema catalog 1.2.0 --installed -f json | jq '.inventory.providers[] | select(.enabled) | .capabilities'
awf schema catalog 1.2.0 --environment -f json
```

Catalog **1.1.0** adds `inventory` to both opt-in modes. With neither flag the CLI only reads the embedded catalog. Use `--installed` on its own to avoid starting any plugin, provider probe, operation or validator. The optional live mode initializes enabled plugins, including third-party code, and requests legacy operation and step lists. Use it only in a trusted environment. The inventory always describes static metadata. The live `environment` remains separate.

The original `schema get` response, including `plugins` and its operation records, remains a live, operation-only view. A missing connection or a binary without the SDK metadata flag cannot supply a usable form. A failed operation metadata RPC now yields a provider diagnostic and leaves other providers available. The final metadata request has a three-second deadline and 1 MiB receive limit per provider. Plugin startup has its own lifecycle. A manifest marked loaded by `plugin list` does not prove a running connection.

## Read the response

An example projection of one provider follows. A validator never creates a workflow node.

```json
{"provider":"security-validator","plugin_version":"1.0.0","enabled":true,"status":"loaded","metadata_protocol":1,"workflow_versions":["1.2.0"],"capabilities":{"validators":{"status":"available","forms":[{"name":"security-validator.security","description":"Check commands for secrets and dangerous patterns.","inputs":{},"scope":["workflow","step"]}]}}}
```

* Use the manifest name as stable provider ID. The version belongs to the plugin release. `metadata_protocol` describes its public descriptor. Match the exact requested `schema_version` against `workflow_versions`. A missing protocol indicates no readable descriptor. AWF checks the host constraint independently.
* Cache the [core catalog](step-catalog.md) separately. Key the inventory by project, CLI build, catalog version, requested schema and `inventory.fingerprint`. This SHA-256 covers the sorted public projection and diagnostics before adding the fingerprint. It detects public form, version and enablement changes. It is neither a binary integrity proof nor a cache key for live RPC results. Refresh after plugin or configuration changes. Never reuse forms across schema versions. For 1.0.0 and 1.1.0 the core catalog is unavailable. External inventory remains visible, with no projected forms.
* Provider status is `builtin`, `loaded` (manifest and local executable checks passed), `disabled`, `incompatible` (host constraint) or `unavailable` (installation or checksum). Check `enabled` first. Live health is reported separately by `environment.plugins` and `environment.step_plugins`.
* Each declared capability has a status. `core` references the matching namespace in `core.operations`. `available` supplies forms. `empty` is an explicit empty list. `not_applicable` covers events and delegation. Other statuses include the provider failures above, `metadata_missing`, `metadata_invalid`, `unsupported_protocol` and `schema_incompatible`. Display `inventory.diagnostics[].manual_action` alongside the code and path. Keep unknown YAML intact.
* Prefer available static forms. For missing static metadata only, a trusted live lookup may supply `environment.plugins[].operations` when both availability flags are true. Match provider and version, deduplicate by qualified name and preserve live-only step names for raw editing. The older live step diagnostic concerns the RPC response alone. Keep validators separate, including their plugin configuration inputs and workflow or step scope.

## Generate a state

Use the following projection with a selected operation or custom step. The operation step in `core.steps` defines its selector, input mapping and routes. Each custom form embeds its own `step` with the same route vocabulary. The CLI qualifies local names once.

```js
function state(core, capability, form, values, destination) {
  if (!['operations', 'step_types'].includes(capability)) throw Error('Not executable')
  const step = form.step ?? core.steps.find(s => s.selector === 'operation')
  for (const [key, field] of Object.entries(form.inputs)) {
    if (field.required && (!Object.hasOwn(values, key) || values[key] == null || values[key] === ''))
      throw Error('Missing ' + key)
  }
  const route = step.routes.find(r => r.event === 'success' && r.shape === 'state')
  return {type: step.type, ...(step.selector ? {[step.selector]: form.name} : {}),
          [step.input_field]: values, [route.field]: destination}
}
```

Example results from the maintained manifests, with a connection added between states.

```yaml
name: example
states:
  initial: greet
  greet:
    type: operation
    operation: echo.echo
    operation_inputs: {text: Hello}
    on_success: inspect
  inspect:
    type: database.query
    config: {query: SELECT 1}
    on_success: done
  done: {type: terminal, status: success}
```

Apply the [field vocabulary](step-catalog.md#field-vocabulary) recursively to input and output maps. Check `properties`, `items`, `values`, `enum`, inclusive `min` and `max`, `validation`, `required` and `allow_expression`. Use key presence for `default`, including false, zero, empty collections, empty strings and null. Legacy operation records retain their separate `has_default` flag. Enforce one supplied input from `exactly_one` when present. Form examples are input mappings. Honor deprecations and offer replacements explicitly. Mask secret fields. Treat descriptions and examples as untrusted text. Always validate the saved YAML with AWF.

## Publish from a plugin

Add a literal JSON string under the optional top-level `authoring` key in the packaged `plugin.yaml`. The runtime manifest parser ignores this extension. No new RPC or external SDK repository is required.

```yaml
authoring: |
  {"protocol":1,"workflow_versions":["1.2.0"],"capabilities":{
    "operations":[{"name":"echo","description":"Echo text","inputs":{"text":{"type":"string","required":true,"allow_expression":true}},"outputs":{"output":{"type":"string"}},"examples":[{"text":"Hello"}]}]}}
```

See the complete [operation](../examples/plugins/awf-plugin-echo/plugin.yaml), [custom steps](../examples/plugins/awf-plugin-database/plugin.yaml) and [validator](../examples/plugins/awf-plugin-security-validator/plugin.yaml). The generator ships the echo contract. Use `sdk.ParseAuthoringMetadata` on the JSON string and `Forms(capability)` for each public list. Match local names against `Operations()` or `StepTypes()`. Keep `GetOperationSchema` for live clients. Publish only public literals. Never copy configuration, credentials or resolved environment values into a descriptor. The CLI never merges runtime config into forms. Fields marked secret reject embedded values. Free text must be reviewed by the publisher.

Search uses the CLI plugin paths and first valid manifest per ID. Built-ins take priority. Invalid manifests and unknown runtime capabilities are skipped with diagnostics. Duplicate form names invalidate that capability. The static scan checks regular manifests up to 256 KiB, a 4 MiB scan budget, 256 providers or issues and a five-second deadline checked between entries. Each capability accepts up to 128 forms with fields nested up to 16 levels. Filesystem reads and installed checksum verification are synchronous.

Release the CLI and SDK first. Plugin owners should then ship versioned archives containing the matching executable and updated manifest, with regenerated checksums. Existing compatible binaries can be repackaged for static discovery. Rebuild against the updated SDK with `OperationSchemaProvider` for live operation metadata. The external time plugin needs its owner to describe the actual inputs and outputs. No fallback schema is inferred from its name.
