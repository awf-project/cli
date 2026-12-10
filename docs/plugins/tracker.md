# Tracker operations

The standalone `tracker` plugin exposes six issue-tracking operations to AWF
workflows. It requires AWF 0.13.0 or later and delegates each request through
the AWF host to an installed, enabled adapter.

## Build and install locally

From the AWF CLI checkout, build the plugin and copy its manifest into the
project's plugin directory.

```sh
mkdir -p .awf/plugins/tracker
go build -o .awf/plugins/tracker/awf-plugin-tracker ./examples/plugins/awf-plugin-tracker
cp examples/plugins/awf-plugin-tracker/plugin.yaml .awf/plugins/tracker/plugin.yaml
```

Install the adapter separately. Use the short backend name in the workflow.
For example, `backend: jira` selects `tracker-jira`. The request input
takes precedence over the `backend` setting supplied to the Tracker plugin.

The supplied manifest authorizes the six operations on the `tracker-jira`
and `tracker-linear` adapters. AWF checks the exact qualified target, such
as `tracker-jira.create_issue`. Changing the backend setting only selects
a target. The manifest determines which targets the plugin can call.

## Configure a default backend

To omit `backend` from workflow steps, set `config.backend` for the
`tracker` plugin in `<storage>/plugins/plugins.json`. If you run
AWF with `--storage /path/to/awf-state`, the file is
`/path/to/awf-state/plugins/plugins.json`.

For `awf serve`, use `$XDG_DATA_HOME/awf/plugins/plugins.json` (normally `~/.local/share/awf/plugins/plugins.json` when `XDG_DATA_HOME` is unset).

Example for an isolated storage directory:

```json
{
  "tracker": {
    "enabled": true,
    "config": {
      "backend": "jira"
    }
  }
}
```

If the file already exists, merge the `backend` setting into the existing
Tracker entry and preserve the other plugins and settings. The adapter must
still be installed and enabled. A step's `inputs.backend` takes precedence
over this default.

## Operations

Each operation accepts a `backend` override. It can be omitted when a default
backend is configured for the plugin. Operations that target an existing issue require at least one
non-empty identifier. `id` is the provider's identifier and `key` is the
human-readable issue key. You can supply both.

| Operation | Required inputs | Other optional inputs | Outputs |
| --- | --- | --- | --- |
| `tracker.create_issue` | `title` | `project`, `team`, `type`, `description`, `priority`, `assignee`, `labels` | `id`, `key`, `url` |
| `tracker.update_issue` | `id` or `key` | `title`, `description`, `priority`, `assignee`, `state`, `labels` | `id`, `key` |
| `tracker.transition` | `id` or `key`, and `transition` | — | `id`, `key`, `status` |
| `tracker.add_comment` | `id` or `key`, and `body` | — | `comment_id` |
| `tracker.get_issue` | `id` or `key` | — | `id`, `key`, `title`, `status`, `description`, `assignee`, `url` |
| `tracker.search` | `query` | `project`, `team`, `state`, `max_results` | `issues`, `total` |

For `tracker.get_issue` and each element of `tracker.search`'s `issues` array, adapters must return `id`, `key`, `title`, `status`, `description`, `assignee`, and `url` as strings. Use an empty string for a missing description or assignee. Omitted fields and `null` values are rejected.

`labels` is an array and `max_results` is an integer. The remaining inputs
listed above are strings. Search returns an array of issues and a total count.
Use query and transition values supported by the selected adapter.

## Validate a workflow

Run `awf validate <workflow>` with the Tracker plugin installed and enabled
so AWF can read its operation schemas. With `--skip-plugins`, AWF does not load
the external Tracker schemas and reports `tracker.*` operations as unknown.
Validation checks the workflow without executing the adapter operation.

## Example workflow

This example selects Jira explicitly. It requires the enabled `tracker-jira`
adapter to expose `create_issue`.

```yaml
name: create-tracker-issue
version: "1.0.0"
states:
  initial: create
  create:
    type: operation
    operation: tracker.create_issue
    inputs:
      backend: jira
      project: PLATFORM
      title: "Investigate missing export"
      description: "The export completed without creating a file."
    on_success: done
  done:
    type: terminal
    status: success
```
