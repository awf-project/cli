# Notifier delegation

The Notifier provides a stable workflow interface for delivering notification content through an installed adapter plugin. The autonomous Notifier plugin delegates each operation to an explicitly authorized `<backend>.<operation>` target.

## Supported operations

| Operation | Required inputs | Outputs |
|-----------|-----------------|---------|
| `notifier.send` | `text` | `message_id`, `channel` |
| `notifier.update` | `message_id`, `text` | `message_id` |
| `notifier.react` | `message_id`, `emoji` | `ok` |
| `notifier.upload` | `filename`, `content` | `file_id`, `permalink` |

All operations accept `backend` and `channel`. `send` accepts `rich` and `thread_id`; `update` accepts `rich`; and `upload` accepts `title`. See the [operation reference](operations.md) for all inputs.

## Install the Notifier from source

Use an AWF CLI build that includes the standalone Notifier change in PR #474.
The released v0.13.0 CLI still has a built-in Notifier and does not support
this migration. Keep your project-level defaults until you have upgraded the
CLI. Build the CLI and the plugin from the same source revision, then set the
path to the AWF project where you run your workflows. From that source checkout:

```bash
project_dir=/absolute/path/to/your/awf-project
plugin_dir="$project_dir/.awf/plugins/notifier"
make build
awf_bin="$PWD/bin/awf"
mkdir -p "$plugin_dir"
go build -o "$plugin_dir/awf-plugin-notifier" ./plugins/notifier
cp plugins/notifier/plugin.yaml "$plugin_dir/plugin.yaml"
(cd "$project_dir" && "$awf_bin" plugin enable notifier)
```

If you set `AWF_PLUGINS_PATH`, use its `notifier` subdirectory as
`plugin_dir`. Then edit the installed `plugin.yaml` to authorize your adapter
operations. Existing workflows can keep their YAML. Configure project defaults
in the Notifier plugin configuration as described below.

## Authorize adapter operations

Install and enable both the autonomous Notifier and an adapter that advertises the operation you need. The [Notifier source manifest](plugin.yaml) has an empty `delegation.allow` list. Add exact permissions to the installed Notifier's `plugin.yaml`, for example:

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

For Slack and Discord, replace `recording` in the allow-list with the backend name below. Keep existing permissions and add only the operations your workflow uses. For example, sending to both services requires `notifier-slack.send` and `notifier-discord.send`.

| Adapter setup | Backend | Example channel |
| --- | --- | --- |
| [Slack](../notifier-slack/README.md) | `notifier-slack` | `"C01234567"` |
| [Discord](../notifier-discord/README.md) | `notifier-discord` | `"123456789012345678"` |

Install each adapter you need separately. Direct adapter operations work without the router.

## Configure plugin defaults

Move `notifier.backend` and `notifier.default_channel` from `.awf/config.yaml`
to the Notifier entry in the AWF plugin state file. With the default storage,
the file is `${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json`.
For CLI commands using `--storage`, use `<storage>/plugins/plugins.json`.

Merge this entry into the file and preserve any existing plugin settings.

```json
{
  "notifier": {
    "enabled": true,
    "config": {
      "backend": "recording",
      "default_channel": "alerts"
    }
  }
}
```

The plugin applies defaults when the workflow omits the corresponding input.
Explicit inputs, including interpolated values, take precedence.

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

## Slack and Discord retries

Both adapters make up to three attempts per rate-limited request. They honor the full provider delay, even above 30 seconds. An unrepresentable delay stops retries. Missing or invalid delay hints trigger waits of one second and then two seconds. Cancellation interrupts a pending wait.

Portable operations report a generic adapter failure. Check the installed router allow-list, adapter configuration and provider permissions before retrying.

## Validation

Normal validation reads the installed Notifier's schema and configured defaults.
The plugin checks backend names for dots and reserved values before delegation
during execution.
With `--skip-plugins`, Notifier operations are unavailable. AWF checks adapter
availability and permissions during delegation.

The legacy `notify.*` provider remains available for compatibility. F113 adds the delegated `notifier.*` path; it does not remove existing `notify.*` workflows.
