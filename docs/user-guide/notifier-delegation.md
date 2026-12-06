# Notifier delegation

The Notifier provides a stable workflow interface for delivering notification content through an installed adapter plugin. The autonomous Notifier plugin delegates each operation to an explicitly authorized `<backend>.<operation>` target.

## Supported operations

| Operation | Required inputs | Outputs |
|-----------|-----------------|---------|
| `notifier.send` | `text` | `message_id`, `channel` |
| `notifier.update` | `message_id`, `text` | `message_id` |
| `notifier.react` | `message_id`, `emoji` | `ok` |
| `notifier.upload` | `filename`, `content` | `file_id`, `permalink` |

All operations accept `backend` and `channel`. `send` accepts `rich` and `thread_id`; `update` accepts `rich`; and `upload` accepts `title`. See the [operation reference](../reference/notifier-operations.md) for all inputs.

## Install the Notifier from source

Use AWF v0.13.0 or later. From the AWF CLI source checkout containing the
Notifier example, set the path to the AWF project where you run your workflows:

```bash
project_dir=/absolute/path/to/your/awf-project
plugin_dir="$project_dir/.awf/plugins/notifier"
mkdir -p "$plugin_dir"
go build -o "$plugin_dir/awf-plugin-notifier" ./examples/plugins/awf-plugin-notifier
cp examples/plugins/awf-plugin-notifier/plugin.yaml "$plugin_dir/plugin.yaml"
(cd "$project_dir" && awf plugin enable notifier)
```

If you set `AWF_PLUGINS_PATH`, use its `notifier` subdirectory as
`plugin_dir`. Then edit the installed `plugin.yaml` to authorize your adapter
operations. Existing workflows and project defaults can keep their YAML.

## Authorize adapter operations

Install and enable both the autonomous Notifier and an adapter that advertises the operation you need. The [example Notifier manifest](../../examples/plugins/awf-plugin-notifier/plugin.yaml) has an empty `delegation.allow` list. Add exact permissions to the installed Notifier's `plugin.yaml`, for example:

```yaml
name: notifier
version: 1.0.0
awf_version: ">=0.13.0"
capabilities:
  - operations
  - delegation
delegation:
  allow:
    - recording.send
    - recording.update
    - recording.react
    - recording.upload
```

The adapter must advertise each operation you allow. The Notifier does not include Slack or Discord adapters; supply a compatible adapter plugin separately.

## Configure project defaults

Set defaults in `.awf/config.yaml`:

```yaml
notifier:
  backend: recording
  default_channel: alerts
```

Defaults are applied only when a workflow operation does not provide the corresponding input. Explicit workflow values, including interpolated values, take precedence.

## Use a Notifier operation

Save this example as `.awf/workflows/notify-team.yaml` after installing an adapter that provides `recording.send`:

```yaml
name: notify-team
version: "1.0"
states:
  initial: notify_team
  notify_team:
    type: operation
    operation: notifier.send
    inputs:
      text: "Build completed"
    on_success: done
  done:
    type: terminal
    status: success
```

The operation resolves to `recording.send` with the configuration above. Run `awf validate notify-team` and `awf run notify-team` after configuring the plugins. To choose another installed backend for one operation, provide `backend` explicitly in a state's `inputs`:

```yaml
backend: webhook
channel: releases
text: "Release published"
```

The Notifier manifest must also allow `webhook.send` for that override to work.

Backend names must be nonblank, must not contain dots, and must not be `notifier`. The adapter must advertise the exact operation and the installed Notifier manifest must explicitly authorize that backend-operation pair. A missing, unavailable, or unauthorized target fails deterministically; AWF does not silently select a fallback adapter.

## Validate without starting plugins

Use `--skip-plugins` when you need process-free structural validation:

```bash
awf validate notify-team --skip-plugins
```

This mode still validates Notifier operation names, input types, required fields, and backend-name structure. It does not check whether the configured adapter is installed or currently available. Normal validation can additionally check concrete configured targets and their advertised operations.

The legacy `notify.*` provider remains available for compatibility. F113 adds the delegated `notifier.*` path; it does not remove existing `notify.*` workflows.
