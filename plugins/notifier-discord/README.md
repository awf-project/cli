# Discord notifications

Use `notifier.send` to keep workflows portable. Use `notifier-discord.webhook` for Discord-specific behavior.

## Install from source

Build the CLI and [install the Notifier router](../notifier/README.md#install-the-notifier-from-source) from the same checkout for portable operations. For direct operations, only the adapter is required. From the repository root, set `project` to the directory containing your workflows.

```bash
project=/absolute/path/to/project
dir="${AWF_PLUGINS_PATH:-$project/.awf/plugins}/notifier-discord"
mkdir -p "$dir"
go build -o "$dir/awf-plugin-notifier-discord" ./plugins/notifier-discord/cmd
cp plugins/notifier-discord/plugin.yaml "$dir/plugin.yaml"
```

Merge the following entry into `${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json` or `<storage>/plugins/plugins.json` when using `--storage`. Replace placeholders locally and keep secrets out of workflows and source control.

```json
{
  "notifier-discord": {
    "enabled": true,
    "config": {
      "bot_token": "REPLACE_WITH_BOT_TOKEN"
    }
  }
}
```

Use `bot_token` for bot operations. For webhook-only delivery, replace `bot_token` with `webhook_url` and set its value to your full Discord webhook URL. You can also configure both. A webhook alone cannot authorize bot operations. Treat the URL as a secret.

## Portable workflow

[Authorize the adapter](../notifier/README.md#authorize-adapter-operations) in the installed router. For the [Notifier send example](../notifier/README.md#use-a-notifier-operation), allow `notifier-discord.send` and use these inputs with your own channel ID.

```yaml
inputs:
  backend: notifier-discord
  channel: "123456789012345678"
  text: "Build completed"
```

See the [portable operation reference](../notifier/operations.md) for update, react and upload.

The adapter uses Discord REST v10. Quote snowflake IDs to preserve them as strings. Use `rich.embeds` for an array of embed objects. Sending with `thread_id` targets that thread. Attachment URLs may expire, so retain `file_id` if you need to identify the file later.

## Direct workflow

```yaml
name: direct-discord
version: "1.0.0"
states:
  initial: invoke
  invoke:
    type: operation
    operation: notifier-discord.webhook
    inputs:
      text: "Build completed"
    on_success: done
  done:
    type: terminal
    status: success
```

The example requires `webhook_url`. It posts with `wait=true` and returns `message_id`. No bot credential is sent. Optional `rich.embeds` must be an array of objects.

To create a thread with the bot, call `notifier-discord.thread_create` with `channel`, `message_id` and `name`. It returns `thread_id`.

## Rate limits and failures

On HTTP 429 the adapter checks `retry_after` in the response body, then `Retry-After` and `X-RateLimit-Reset-After` in the headers. See [retry limits and failure handling](../notifier/README.md#slack-and-discord-retries).
