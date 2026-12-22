# Notifier operation reference

The autonomous Notifier exposes four workflow operations. Every operation takes a `backend` adapter name and a `channel` destination. Both are required unless the Notifier plugin configuration supplies `backend` and `default_channel`. Explicit operation inputs take precedence over those defaults.

| Operation | Additional required inputs | Optional inputs | Declared outputs | Delegated operation |
|-----------|----------------------------|-----------------|------------------|---------------------|
| `notifier.send` | `text` | `rich` (object), `thread_id` (string) | `message_id`, `channel` | `<backend>.send` |
| `notifier.update` | `message_id`, `text` | `rich` (object) | `message_id` | `<backend>.update` |
| `notifier.react` | `message_id`, `emoji` | None | `ok` | `<backend>.react` |
| `notifier.upload` | `filename`, `content` | `title` (string) | `file_id`, `permalink` | `<backend>.upload` |

Required inputs are nonblank strings. `backend` must be a plugin name without dots and cannot be `notifier`. The `backend` field selects the target and is omitted from the inputs forwarded to the adapter; `channel` and operation-specific inputs are forwarded. Successful adapter results are preserved. For portable uploads through the Slack adapter, Notifier exposes only `file_id` and `permalink`. An adapter operation failure is reported without exposing provider output or switching targets.

The installed Notifier manifest must grant each delegated operation by its exact qualified name under `delegation.allow`. Normal validation uses the installed plugin's schema. `awf validate --skip-plugins` leaves Notifier operations unavailable. AWF checks target availability and permissions during delegation. Legacy `notify.send` remains a separate operation with its existing backends.

See [Notifier delegation](README.md) for a workflow and manifest example.
