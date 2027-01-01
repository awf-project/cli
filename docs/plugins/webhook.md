# Webhook plugin

The external `webhook` plugin supplies operations for signed deliveries and GitHub repository hook registration. A permanent, private `awf serve` process receives workflow runs. The plugin does not listen for HTTP requests or convert a native GitHub delivery into an AWF request. This project does not ship a secure ingress adapter. Native GitHub delivery requires you to deploy that adapter and enforce the [deployment controls](#public-callback-and-private-origin), including independent verification of event provenance and replay protection.

The [handler workflow](../../tests/fixtures/workflows/github-webhook-handler.yaml) and [operator registration workflow](../../tests/fixtures/workflows/register-github-webhook.yaml) are the maintained examples. Install only the handler on the inbound service. The operator workflow would create a GitHub hook with the production plugin. Its integration test substitutes a recording transport.

## Install and enable

Use an AWF CLI built from this checkout. From the repository root, set `project_dir` to a new, dedicated absolute path on the private host. Run the following as the service account with its own HOME and XDG directories, no AWF path overrides and no provider credentials. Keep that same account and storage configuration for startup so AWF finds the enabled plugin.

```sh
(
  set -eu
  umask 077
  project_dir=/absolute/path/to/new-webhook-project
  mkdir "$project_dir"
  plugin_dir="$project_dir/.awf/plugins/webhook"
  mkdir -p "$plugin_dir" "$project_dir/.awf/workflows"
  printf '{}\n' > "$project_dir/.awf/config.yaml"
  go build -o "$plugin_dir/awf-plugin-webhook" ./plugins/webhook/cmd
  cp plugins/webhook/plugin.yaml "$plugin_dir/plugin.yaml"
  cp tests/fixtures/workflows/github-webhook-handler.yaml "$project_dir/.awf/workflows/"
  cd "$project_dir"
  awf plugin enable webhook
)
```

The [manifest](../../plugins/webhook/plugin.yaml) declares only the `operations` capability. Its optional settings have no built-in values.

- `secret` is a nonempty string used only when `verify.inputs.secret` is omitted. Registration uses only its own optional signing secret.
- `awf_base_url` is a valid HTTP or HTTPS base URL used only when `build_url.inputs.base_url` is omitted. Use HTTPS for registration.

Each operation requires its corresponding setting if you omit that input. Explicit values take precedence. An empty string does not select a default.

## Run the permanent private service

Configure a service supervisor to use the project directory above as its working directory. Supply a nonempty synthetic `GITHUB_WEBHOOK_SECRET` through the supervisor's protected environment for isolated testing. Exclude `AWF_WEBHOOK_GITHUB_TOKEN` and other provider credentials from the environment inherited by AWF and its children. Keep secrets out of command arguments, workflow files and request inputs.

Use this foreground command as the service entry point. Start it at boot and configure restart on failure.

```sh
awf serve --host 127.0.0.1 --port 2511
```

Check readiness locally at `http://127.0.0.1:2511/docs`. Keep the listener private and running between deliveries. Restrict access to trusted processes on the host. Only the authenticated ingress adapter should forward deliveries to the private run route. Keep public ingress disabled until the deployment checks below pass.

## Operation reference

The plugin advertises five bare operation names. Use the `webhook.` prefix in workflows. AWF maps SDK `Data` to operation `Outputs` and saves them in the step’s `Response`. The table shows runtime results.

| Operation | Inputs | Successful `Response` |
| --- | --- | --- |
| `webhook.verify` | `payload` and `signature` strings; `secret` required unless configured; optional `algorithm` (`sha256` by default, or legacy `sha1`) and literal `prefix` (empty by default) | `valid` boolean, `algorithm` |
| `webhook.parse` | `payload` string; optional `content_type` (`application/json` by default) | `body`, normalized `content_type` |
| `webhook.event_type` | `provider: github`, `headers` object with string values; optional `body` object is ignored for routing | `event_type`, optional `delivery_id` |
| `webhook.build_awf_url` | `scope` and `workflow` strings; `base_url` required unless configured | `url` |
| `webhook.register` | `provider: github`, HTTPS `target_url`, nonempty string array `events`, `repository` in `owner/repo` form; optional explicit `secret` | decimal string `webhook_id`, callback `url` |

`verify` compares an HMAC against the exact payload bytes. For GitHub SHA-256 signatures, set `algorithm: sha256` and `prefix: "sha256="`; the prefix is not inferred. A correctly formatted signature that does not match returns `valid: false`. Missing secrets, malformed signatures and unsupported algorithms fail the operation. SHA-1 exists for legacy deliveries only.

`parse` accepts JSON and `application/x-www-form-urlencoded`, including UTF-8 MIME parameters. Its JSON `body` can be any JSON value. Form fields become ordered lists of strings, including repeated or blank values. Unsupported media types, invalid UTF-8 and malformed data fail.

The `parse` operation description documents `body` as a runtime output. The unchanged host has no polymorphic output type for all JSON values and form objects, so the typed output list contains only `content_type`. Workflows can still read `states.parse.Response.body`.

`event_type` reads `X-GitHub-Event` case-insensitively and can return `X-GitHub-Delivery` as `delivery_id` when present. It rejects missing or ambiguous event headers. Only GitHub is implemented for event extraction and registration.

`build_awf_url` preserves a valid base path prefix and appends `/api/workflows/{scope}/{workflow}/run`. It rejects unsafe path segments, credentials, query strings and fragments. HTTP or HTTPS bases are accepted for URL construction; `register` requires an HTTPS callback. Registration needs `AWF_WEBHOOK_GITHUB_TOKEN` with repository webhook write permission in the **separate operator process**. It sends one GitHub request and returns only the hook ID and unchanged callback URL on a complete, matching `201` response. A recorded registration does not show that the callback can receive a delivery.

## Map a GitHub delivery into AWF

GitHub sends a raw body and headers, while AWF's run endpoint accepts an `application/json` object containing an `inputs` map. The trusted ingress adapter must construct that map with exactly three required strings:

| Delivery source | AWF input | Handler use |
| --- | --- | --- |
| Original UTF-8 body, including trailing whitespace and newline | `payload` | Verify, then parse |
| `X-Hub-Signature-256` | `signature` | Verify with SHA-256 and literal `sha256=` prefix |
| `X-GitHub-Event` | `event` | Pass as `X-GitHub-Event` to `event_type` |

This synthetic request illustrates the private route. Replace the placeholder only inside the test adapter.

```http
POST /api/workflows/local/github-webhook-handler/run HTTP/1.1
Content-Type: application/json

{"inputs":{"payload":"{\"action\":\"opened\"}\n","signature":"sha256=<hex over exact payload bytes>","event":"pull_request"}}
```

The `\n` in `payload` represents a real trailing newline in the signed body. The signature placeholder is illustrative; the [integration test](../../tests/integration/cli/webhook_serve_test.go) computes synthetic signatures independently. JSON-encode the envelope once so decoding its payload reproduces the signed bytes. Never parse and reserialize the inner body, trim whitespace, or evaluate delivery data as a template or shell command. The handler never accepts a `delivery_id` input. A direct `event_type` caller may supply `X-GitHub-Delivery` in its `headers` object.

The fixture first checks `states.verify.Response.valid == true`, then parses and extracts the event. It routes `pull_request` and `issues` to distinct success terminals. Every other valid event finishes as ignored, without running a branch, shell command or agent. A signature mismatch or operation error ends in failure.

### Operator registration

The [operator fixture](../../tests/fixtures/workflows/register-github-webhook.yaml) uses `{{.states.build_url.Response.url}}` as the callback and fails if either URL construction or registration fails. Its only required workflow input is the string `repository` (for example, `example/widget`). It builds the local handler URL from `AWF_BASE_URL` and requests `pull_request` and `issues` with an explicit signing secret from `GITHUB_WEBHOOK_SECRET`. Keep this workflow in a separate operator project. Registration starts no inbound execution.

### Public callback and private origin

A deployment may publish `https://awf.example.com/relay/api/workflows/local/github-webhook-handler/run` while the private `awf serve` route remains `/api/workflows/local/github-webhook-handler/run`. The trusted proxy removes the configured `/relay` prefix **once**, at a path segment boundary, before forwarding. With no prefix it keeps the path unchanged. Registration must retain the original public HTTPS callback, including `/relay`; it must not register the private upstream path.

Before enabling ingress, the deployment owner must demonstrate all of these controls with isolated synthetic requests:

1. Allowlist the callback route, deny direct access to the private AWF origin, authenticate the private hop, and show that the exact public path maps to the intended workflow. Require HTTPS and rate limiting.
2. Verify the MAC on the exact raw body **before** forwarding. Reject invalid UTF-8, ambiguous headers and media types other than JSON. Authenticate the provenance of the event header independently and bind it to the verified body: the GitHub HMAC covers body bytes only. Before starting AWF runs, demonstrate rejection of forged events and repeated signed bodies with the original, changed or absent delivery ID. Delivery-ID deduplication alone is insufficient.
3. Enforce separate 1 MiB limits on the raw body and the *complete JSON encoded envelope*, including escaping and mapped fields. Reject either overflow before forwarding, even if the raw body fits. Preserve the signed bytes in `inputs.payload`.
4. Document operator approval of the credential source, repository scope and webhook write permission. Keep `AWF_WEBHOOK_GITHUB_TOKEN` out of the inbound `awf serve` environment and its plugin children. Supply the signing secret separately from trusted configuration such as `GITHUB_WEBHOOK_SECRET`.
5. Restrict access to persisted workflow state and set retention for it. It can contain inputs, signatures and parsed bodies. Exclude raw bodies, headers, signatures, keys, tokens and provider responses from logs, audit events and errors. Remove isolated test state after verification.

## Verify the result

For a mapped POST, require HTTP `202 Accepted`, `body.status` equal to `accepted` and a nonempty `body.execution_id`. Poll `GET /api/executions/{id}` privately with that ID until `completed` or `failed`. Match the saved execution to `github-webhook-handler` and inspect the recorded steps. For the signed example expect `verify.Response.valid` to be true, `parse.Response.body.action` to be `opened` and `event_type.Response.event_type` to be `pull_request`, followed by the matching success terminal. Acceptance alone proves only that AWF accepted the run.

Both [integration scenarios](../../tests/integration/cli/webhook_serve_test.go) passed on this checkout with synthetic data.

- `TestServeRoutesSignedGitHubDeliveries` exercised the permanent server on loopback through terminal status. Tampering stopped execution before parsing. Correctly signed malformed JSON failed at parse. Temporary variants also exercised the stored secret and legacy SHA-1 form deliveries.
- `TestWorkflowRegistersGitHubWebhook` used plugin RPC with a recording HTTP transport. For both stored and explicit bases, the built URL, recorded GitHub `config.url` and saved registration URL matched exactly. No live hook was created.

These checks establish neither native GitHub delivery nor the deployment controls above.

### Host compatibility

The required manifest floor is `awf_version: ">=0.7.0"`. The tested AWF tag `v0.7.0` is incompatible as shipped. The CLI discovered and enabled the plugin, but its RPC host reported `0.5.0` and refused initialization before dispatch. No verification result was saved.
