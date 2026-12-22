# Slack notifications

Use `notifier.send` to keep workflows portable. Use `notifier-slack.thread_replies` for Slack-specific behavior.

## Install from source

Build the CLI and [install the Notifier router](../notifier/README.md#install-the-notifier-from-source) from the same checkout for portable operations. For direct operations, only the adapter is required. From the repository root, set `project` to the directory containing your workflows.

```bash
project=/absolute/path/to/project
dir="${AWF_PLUGINS_PATH:-$project/.awf/plugins}/notifier-slack"
mkdir -p "$dir"
go build -o "$dir/awf-plugin-notifier-slack" ./plugins/notifier-slack/cmd
cp plugins/notifier-slack/plugin.yaml "$dir/plugin.yaml"
```

Merge the following entry into `${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json` or `<storage>/plugins/plugins.json` when using `--storage`. Replace placeholders locally and keep secrets out of workflows and source control.

```json
{
  "notifier-slack": {
    "enabled": true,
    "config": {
      "token": "REPLACE_WITH_BOT_OAUTH_TOKEN",
      "default_channel": "C01234567"
    }
  }
}
```

Supply a Slack bot OAuth token in `token`. The app needs permission to post in the target channel. `default_channel` is optional and applies at the adapter. For portable calls, supply `channel` or configure the router’s own default.

For uploads, grant the bot both [`files:write`](https://docs.slack.dev/reference/methods/files.completeUploadExternal/) to publish the file and [`files:read`](https://docs.slack.dev/reference/methods/files.info/) to retrieve its permalink when Slack omits it from the completion response.

## Portable workflow

[Authorize the adapter](../notifier/README.md#authorize-adapter-operations) in the installed router. For the [Notifier send example](../notifier/README.md#use-a-notifier-operation), allow `notifier-slack.send` and use these inputs with your own channel ID.

```yaml
inputs:
  backend: notifier-slack
  channel: "C01234567"
  text: "Build completed"
```

See the [portable operation reference](../notifier/operations.md) for update, react and upload.

Slack timestamps map to `message_id`. Use `thread_id` for a reply and `rich.blocks` for Block Kit. The adapter truncates message text to 4,000 Unicode code points. Uploads obtain an upload URL, transfer the bytes without the bot token and complete the upload. A missing permalink triggers a file lookup.

## Direct workflow

```yaml
name: direct-slack
version: "1.0.0"
states:
  initial: invoke
  invoke:
    type: operation
    operation: notifier-slack.thread_replies
    inputs:
      channel: "C01234567"
      thread_id: "1712345678.000100"
    on_success: done
  done:
    type: terminal
    status: success
```

Grant the bot the [history scope for the conversation type](https://docs.slack.dev/reference/methods/conversations.replies/). Use `channels:history` for public channels, `groups:history` for private channels, `im:history` for direct messages, or `mpim:history` for group direct messages.

Use the parent message timestamp as `thread_id`. The adapter limits each HTTP response to 1 MiB, including the JSON envelope. Across the thread it accepts up to 100 pages and 4 MiB of combined message and pagination JSON. It fails without returning partial results if any limit is exceeded or Slack reports more replies without a usable cursor. It requests up to 200 messages per page, follows Slack’s cursor and returns `replies` without the parent. Each reply includes `message_id`, `thread_id`, `text` and `user`.

For native uploads call `notifier-slack.upload` with `channel`, `filename` and `content`. The direct operation returns Slack-specific metadata such as `name` and `title` when available. Use `initial_comment` to add a comment or `thread_id` to post in a thread. Slack-provided names and titles take precedence over the submitted values.

## Rate limits and failures

Before retrying a failed upload, check the target channel or thread. Slack may have published the file even if the subsequent `files.info` lookup failed with `missing_scope`. Repeating the upload can create a duplicate.

HTTP 429 and Slack’s `ratelimited` response trigger retries. The adapter reads `Retry-After`. See [retry limits and failure handling](../notifier/README.md#slack-and-discord-retries).
