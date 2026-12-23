# Linear adapter for AWF Tracker

Build from the CLI repository root and install alongside [Tracker](../../plugins/tracker/README.md) with AWF 0.13.0 or later.

```sh
mkdir -p .awf/plugins/tracker-linear
go build -o .awf/plugins/tracker-linear/awf-plugin-tracker-linear ./plugins/tracker-linear
cp plugins/tracker-linear/plugin.yaml .awf/plugins/tracker-linear/
```

Enable `tracker-linear` and `tracker` in the same AWF storage. Put the following fields in the adapter's `config` object in `<storage>/plugins/plugins.json`. Keep credentials out of workflows and source control.

- `api_key` is a Linear personal API key. Requests go to `https://api.linear.app/graphql`.
- `default_team` is an optional team key, for example `ENG`. An explicit team takes precedence. Creation requires a team.

Descriptions stay in Markdown. Search follows Linear cursors until the limit or the last page.

## Common operations

Set `backend: linear` on `tracker.create_issue`, `tracker.get_issue`, `tracker.update_issue`, `tracker.transition`, `tracker.add_comment` or `tracker.search`. Use an issue ID or a key such as `ENG-123` to identify an existing issue. Search takes a text `query` and an optional positive `max_results` (default 50). The returned `total` counts the issues returned.

The priorities `low`, `medium`, `high` and `urgent` map to 4, 3, 2 and 1, respectively. Omit priority to leave it unchanged.

Use the team key for `team`, a user UUID for `assignee`, label UUIDs for `labels` and a project UUID for `project` on creation. Linear does not accept an issue `type`. A `state` update resolves the state name within the issue’s team. Search accepts a team key, project name or ID, and state name. Each page contains at most 250 results.

## Direct operations

Use `tracker-linear.create_project` to create a project and read its `id` and `name`. Pass a project ID to `tracker-linear.move_to_project` to assign an issue. The result contains the issue's `id` and `key`. These are individual workflow states.

```yaml
create:
  type: operation
  operation: tracker-linear.create_project
  inputs:
    name: Export reliability
    team: ENG
  on_success: done

move:
  type: operation
  operation: tracker-linear.move_to_project
  inputs:
    key: ENG-123
    project_id: "replace-with-project-id"
  on_success: done
```
