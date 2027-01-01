# Filesystem plugin

The standalone `filesystem` plugin gives workflows six portable operations for local files and cloud objects. It requires an AWF CLI build with plugin delegation support (AWF 0.13.0 or later). The plugin validates and routes requests; separately installed adapters perform storage access.

## Install and configure

From the AWF CLI checkout, build the plugin and install its manifest in your project's plugin directory:

```sh
mkdir -p .awf/plugins/filesystem
go build -o .awf/plugins/filesystem/awf-plugin-filesystem ./plugins/filesystem
cp plugins/filesystem/plugin.yaml .awf/plugins/filesystem/plugin.yaml
```

Install and enable the adapter for each backend you use: `filesystem-local`, `filesystem-s3`, `filesystem-gcs`, or `filesystem-azure`. The source manifest authorizes exactly the six operations on each of these adapter names. It does not install adapters or grant access to undeclared targets. The selected adapter must advertise the requested operation and be enabled in the same AWF storage.

Set the plugin's required default `backend` in `<storage>/plugins/plugins.json`. If you run AWF with `--storage /path/to/awf-state`, use `/path/to/awf-state/plugins/plugins.json`. With default storage, use `${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json`. Merge this entry into an existing file without replacing other plugin settings:

```json
{
  "filesystem": {
    "enabled": true,
    "config": {
      "backend": "s3"
    }
  }
}
```

Valid default backends are `local`, `s3`, `gcs`, and `azure`. An optional `root` in the same `config` object must be an absolute local path. For example, `"root": "/srv/reports"` confines local references lexically to that directory, including upload sources and download destinations. Relative local paths resolve beneath it. The plugin does not open files or check symlinks. Each adapter that opens a local path must enforce its own trusted root at open time; do not treat the plugin's lexical check as symlink confinement.

## Choose a location

For `write`, `read`, `delete`, `list`, and `presign`, provide exactly one nonblank `uri` or `path`. An explicit `backend` input overrides the configured default for a path. A URI selects its backend by scheme; a conflicting explicit backend is rejected.

| Location | Backend | Example |
| --- | --- | --- |
| Local file URI | `local` | `file:///srv/reports/report.md` |
| S3 URI | `s3` | `s3://reports/monthly/report.md` |
| GCS URI | `gcs` | `gs://reports/monthly/report.md` |
| Azure Blob URI | `azure` | `azblob://reports/monthly/report.md` |
| Plain path | Explicit backend or configured default | `monthly/report.md` |

For a cloud `path`, include the bucket or container and object key, such as `reports/monthly/report.md`. `list` may address only the bucket or container. A local `path` may be absolute or relative. Cloud URIs keep their original key spelling; local file URIs are normalized. The `backend` selector is consumed by the filesystem plugin and is not forwarded to the adapter.

## Operation reference

All optional fields in this table are omitted when not supplied. Integer limits and `expires` must be positive. `size` in results is a nonnegative integer.

| Workflow operation | Inputs in addition to the location | Successful result data |
| --- | --- | --- |
| `filesystem.write` | Exactly one of `content` or local file `source`; optional `content_type`, `metadata` object | `uri`, `size`, optional `etag` |
| `filesystem.read` | Optional local file `destination`, positive `max_bytes` | `size` and either `content` or `path` |
| `filesystem.delete` | None | `ok` boolean |
| `filesystem.list` | Optional `prefix`, positive `max_keys` | `entries` array |
| `filesystem.presign` | Optional positive `expires` in seconds | `url`, `expires_at` string |
| `filesystem.copy` | `source_uri`, `destination_uri`, optional `metadata` object; no ordinary location field | `ok` boolean, `destination_uri` |

The plugin rejects cloud URIs with a port. A presign result must contain an absolute HTTP or HTTPS URL with a host and no user credentials, and an RFC 3339 timestamp in `expires_at`. These checks do not verify the signature or remaining lifetime.

Adapters must enforce `max_bytes` during transfer and `max_keys` while listing. The plugin also rejects results whose reported size or inline byte length exceeds `max_bytes`, or whose entry count exceeds `max_keys`. Rejecting a response cannot undo a download already written by an adapter.

Without `destination`, `read` returns inline string `content`, which may be empty. With `destination`, it returns a nonblank local `path` instead. A `list` entry contains a nonblank `uri` and may include nonnegative `size` and string `etag`; other adapter fields are excluded from the portable result.

`copy` sends both URIs to the destination adapter in one request. The adapter decides whether it supports that source and destination pair. The filesystem plugin does not transfer data itself or retry an unsupported pair. `presign` is optional for adapters: an installed adapter without that operation reports `filesystem presign unsupported`. A missing or disabled adapter reports `filesystem adapter unavailable for filesystem-<backend>`.

## Write and presign an object

This example needs an enabled `filesystem-s3` adapter that implements `write` and `presign`. Save it as `.awf/workflows/share-report.yaml` in your AWF project:

```yaml
name: share-report
version: "1.0.0"
states:
  initial: write
  write:
    type: operation
    operation: filesystem.write
    inputs:
      uri: "s3://reports/monthly/report.md"
      content: "Monthly report"
      content_type: "text/markdown"
    on_success: presign
  presign:
    type: operation
    operation: filesystem.presign
    inputs:
      uri: "{{states.write.Response.uri}}"
      expires: 3600
    on_success: done
  done:
    type: terminal
    status: success
```

Run `awf validate share-report` and `awf run share-report` from the project directory after configuring both plugins. Validation needs the installed filesystem plugin to read its operation schemas; execution additionally needs the matching adapter and manifest permission. The presigned URL is available as `{{states.presign.Response.url}}` to a later workflow state. Treat that URL as a credential.
