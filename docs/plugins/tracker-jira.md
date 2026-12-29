# Jira adapter for AWF Tracker

Build from the CLI repository root and install alongside [Tracker](../../plugins/tracker/README.md) with AWF 0.13.0 or later.

```sh
mkdir -p .awf/plugins/tracker-jira
go build -o .awf/plugins/tracker-jira/awf-plugin-tracker-jira ./plugins/tracker-jira
cp plugins/tracker-jira/plugin.yaml .awf/plugins/tracker-jira/
```

Enable `tracker-jira` and `tracker` in the same AWF storage. Put the following fields in the adapter's `config` object in `<storage>/plugins/plugins.json`. Keep credentials out of workflows and source control.

- `base_url` is the trusted Jira instance URL, for example `https://example.atlassian.net`. HTTPS is required except for numeric loopback addresses such as `127.0.0.1` and `[::1]`. Use only dummy credentials over local HTTP.
- `auth_mode` defaults to `basic`. For Jira Cloud, supply your Atlassian `email` and `api_token`. Existing Basic configurations keep working over HTTPS.
- For a native personal access token on Jira Server/Data Center, set `auth_mode` to `bearer`, put the raw PAT in `api_token` and omit `email`. The plugin supplies the Bearer prefix. The selected mode applies to the initial server information request and all subsequent requests. There is no automatic fallback.
- `default_project` is optional. Creation requires either an explicit project key or this default.

The adapter checks server information before selecting Cloud REST v3 or Server/Data Center REST v2. It converts plain descriptions to Atlassian Document Format on Cloud and sends plain text on Server.

## Common operations

Set `backend: jira` on `tracker.create_issue`, `tracker.get_issue`, `tracker.update_issue`, `tracker.transition`, `tracker.add_comment` or `tracker.search`. Use an issue ID or a key such as `ENG-123` to identify an existing issue. Search takes a text `query` and an optional positive `max_results` (default 50). The returned `total` counts the issues returned.

The priorities `low`, `medium`, `high` and `urgent` map to Low, Medium, High and Highest, respectively. Omit priority to leave it unchanged.

Use the Jira account ID for `assignee` on Cloud or the Jira username on Server. The default issue type is `Task`. A `state` update matches the target status first, then the transition name. For `tracker.transition`, the transition name takes precedence over the target status. Common search treats the query as text and supports project and status filters. Jira does not accept a team filter.

### Updating an issue

When `tracker.update_issue` combines `state` with other changes, the adapter requests `expand=transitions.fields`. It sends one transition request with the edits only when Jira lists every requested field on that transition. For example, changing `title` requires `summary`. A missing field list, an absent field or an explicit `hasScreen: false` stops the operation before any write. Jira may still reject a request because of permissions, required fields or workflow rules.

If the workflow allows partial completion, use separate edit and transition steps and handle failure of the second step explicitly. The first change can persist. The adapter never splits or retries a combined write as two edits.

Omit `description` to leave it unchanged. The adapter rejects blank descriptions on input and does not support clearing them. A missing description is returned as an empty string on reads.

## Direct operations

Use `tracker-jira.jql_search` to run a native JQL expression. It returns `issues` and `total`. Use `tracker-jira.link_issues` to create a relationship and read `linked` from the result. These are individual workflow states.

```yaml
find:
  type: operation
  operation: tracker-jira.jql_search
  inputs:
    jql: 'project = ENG AND status = "Open"'
    max_results: 10
  on_success: done

link:
  type: operation
  operation: tracker-jira.link_issues
  inputs:
    inward_key: ENG-123
    outward_key: ENG-124
    link_type: Blocks
  on_success: done
```
