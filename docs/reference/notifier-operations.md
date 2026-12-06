# Notifier operation reference

The autonomous Notifier exposes four workflow operations. Every operation takes a `backend` adapter name and a `channel` destination. Both are required unless `.awf/config.yaml` supplies `notifier.backend` and `notifier.default_channel`. Explicit operation inputs take precedence over those defaults.

| Operation | Additional required inputs | Optional inputs | Declared outputs | Delegated operation |
|-----------|----------------------------|-----------------|------------------|---------------------|
| `notifier.send` | `text` | `rich` (object), `thread_id` (string) | `message_id`, `channel` | `<backend>.send` |
| `notifier.update` | `message_id`, `text` | `rich` (object) | `message_id` | `<backend>.update` |
| `notifier.react` | `message_id`, `emoji` | None | `ok` | `<backend>.react` |
| `notifier.upload` | `filename`, `content` | `title` (string) | `file_id`, `permalink` | `<backend>.upload` |

Required inputs are nonblank strings. `backend` must be a plugin name without dots and cannot be `notifier`. The `backend` field selects the target and is omitted from the inputs forwarded to the adapter; `channel` and operation-specific inputs are forwarded. The selected adapter's result and business failure are returned without switching targets.

The installed Notifier manifest must grant each delegated operation by its exact qualified name under `delegation.allow`. Normal validation checks the schema and concrete target permissions. `awf validate --skip-plugins` checks the schema and inputs without starting plugins or checking target availability. Legacy `notify.send` remains a separate operation with its existing backends.

See [Notifier delegation](../user-guide/notifier-delegation.md) for a workflow and manifest example.
