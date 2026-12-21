# Docker plugin

The Docker plugin builds, pushes, runs, stops, and inspects Docker resources from
AWF workflows. It also controls Docker Compose projects. It requires AWF 0.13.0 or later, a reachable Docker daemon,
and (for Compose operations) the Docker CLI
with the Compose v2 plugin on `PATH`.

## Build and install from source

From the AWF CLI checkout, install the binary and manifest in the project where
you run workflows:

```sh
project_dir=/absolute/path/to/your/awf-project
plugin_dir="$project_dir/.awf/plugins/docker"
mkdir -p "$plugin_dir"
go build -o "$plugin_dir/awf-plugin-docker" ./plugins/docker
cp plugins/docker/plugin.yaml "$plugin_dir/plugin.yaml"
(cd "$project_dir" && awf plugin enable docker)
```

If `AWF_PLUGINS_PATH` is set, use its `docker` subdirectory instead. A packaged
release can instead be installed with `awf plugin install OWNER/REPOSITORY`.

## Configuration

Plugin configuration is stored in `<storage>/plugins/plugins.json`. With the
default storage this is
`${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json`. Merge the Docker
entry with existing state rather than replacing the file:

```json
{
  "docker": {
    "enabled": true,
    "config": {
      "docker_host": "unix:///var/run/docker.sock",
      "default_registry": "ghcr.io",
      "timeout": 300,
      "allowed_bind_roots": "[\"/absolute/path/to/shared-data\"]"
    }
  }
}
```

- `docker_host` accepts `unix` (Unix), `tcp`, or `npipe` (Windows) Docker endpoints. Set it
  to use the same explicit endpoint for Engine operations and Compose. When
  omitted, Engine operations use `unix:///var/run/docker.sock` and Compose
  uses the Docker CLI's endpoint configuration.
- `default_registry` qualifies unqualified tags passed to `docker.push`. It
  defaults to Docker Hub (`docker.io`).
- `timeout` is the run timeout in seconds and defaults to 300. The
  `default_timeout` alias is accepted when `timeout` is absent.
  A `docker.run` operation or custom step can override it with an explicit
  `timeout`.
  Zero disables the plugin timeout, although an enclosing AWF context may still
  cancel execution.
- `allowed_bind_roots` is a string containing a JSON array, not a JSON array
  directly. Every entry must be an existing absolute path.

The plugin records its startup directory as its root. An operation's optional
`working_dir` must be an existing absolute directory within that root (symlinks
are resolved). The build context, Compose file and relative bind sources are
confined to `working_dir`. The Dockerfile is resolved within the build context.
For operations, `working_dir: "{{context.WorkingDir}}"` uses the workflow's
working directory at runtime. The custom step receives its `config` as-is, so
give it a concrete absolute path. If `working_dir` is omitted, the plugin uses
its startup directory.

Relative bind sources must begin with `./` or `../`. Absolute bind sources
must be inside the workflow root or one of `allowed_bind_roots`. Container bind
destinations must be absolute, using `SOURCE:DESTINATION[:ro|rw]`.

Privileged containers, host networking, and other `network` settings are not
supported.

## Operations

| Operation | Inputs | Outputs |
| --- | --- | --- |
| `docker.build` | required `context`, `tag`; optional `dockerfile`, `target`, `build_args`, `working_dir` | `image_id`, `tag`, `size` |
| `docker.push` | required tagged `tag`; optional `registry` | `digest`, canonical `tag` |
| `docker.run` | required `image`; optional `command` or `argv`, `env`, `volumes`, `ports`, `timeout`, `working_dir` | `exit_code`, `stdout`, `stderr` |
| `docker.stop` | required `container_id`; optional stop grace-period `timeout` | `ok` |
| `docker.compose_up` | optional `file` (default `compose.yaml`), `services`, `detach`, `working_dir` | `services` |
| `docker.compose_down` | optional `file` (default `compose.yaml`), `volumes`, `working_dir` | `ok` |
| `docker.inspect` | required `target` | `info` |

`command` is a whitespace-delimited string without shell expansion. Use the
`argv` array to preserve spaces or exact argument boundaries. Supply only one. `services`,
`volumes`, and `ports` are YAML arrays. `env` and
`build_args` are mappings. Port entries use `HOST:CONTAINER[/tcp|udp]`.

Run and Compose stdout and stderr are bounded independently to 1 MiB. Longer
streams end with `[output truncated]`; workflows must not depend on output after
that marker. A run operation removes the container after capturing its output,
including on cancellation or timeout.

## Live CLI output

Docker build and container output can be displayed while the operation is still
running by opting into AWF's streaming output mode:

```sh
awf run <workflow> --output streaming
```

Streaming mode applies to `docker.build`, `docker.run`, and the
`docker.run` custom step. Final workflow results are unchanged: captured
output and exit status are still stored in the step result, and cancellation
still stops and removes a running container before the command returns.

AWF displays complete output lines as they arrive. Live output requires a CLI
and Docker plugin that both support streaming. Older plugins still run and
return their captured output in the final result.

## Build and run a local image

Choose a dedicated build context containing only the files needed by Docker.
The plugin applies `.dockerignore` before sending the build context to Docker.
A Dockerfile-specific ignore file takes precedence when present.

Given a `Dockerfile` in the workflow directory, this workflow follows the same
build-then-run contract exercised against a real daemon by the integration test:

```yaml
name: local-docker-image
version: "1.0"
states:
  initial: build
  build:
    type: operation
    operation: docker.build
    inputs:
      context: .
      working_dir: "{{context.WorkingDir}}"
      tag: awf-local-example:latest
    on_success: run
  run:
    type: operation
    operation: docker.run
    inputs:
      image: awf-local-example:latest
      working_dir: "{{context.WorkingDir}}"
      timeout: 60
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
```

This example creates only a local image and container; it does not publish an
image. The run container is removed by the plugin.

## Custom `docker.run` step

Use the generic plugin namespace, `type: docker.run`. The earlier
`docker.docker_run` alias remains available.

The custom step is the concise equivalent of `docker.run`. Put operation inputs
under `config`. Workflow inputs supply defaults for fields absent from
`config`. An explicit `command` or `argv` replaces either inherited form.

```yaml
name: custom-docker-run
version: "1.0"
states:
  initial: run
  run:
    type: docker.run
    config:
      image: awf-local-example:latest
      argv: ["/bin/sh", "-c", "printf 'hello from Docker\\n'"]
      working_dir: /absolute/path/to/project
    on_success: done
    on_failure: failed
  done:
    type: terminal
    status: success
  failed:
    type: terminal
    status: failure
```

The step exposes the same `exit_code`, `stdout`, and `stderr` data as
`docker.run`; a non-zero container exit follows `on_failure`.

## Docker Compose

Before starting Compose, the plugin checks the resolved service configuration for
privileged mode, host networking, and bind mounts outside the allowed roots.
Compose volume driver options are rejected. Use trusted Compose projects and
keep the project files and environment stable during execution.


For a `compose.yaml` beneath the selected working directory:

```yaml
name: compose-example
version: "1.0"
states:
  initial: up
  up:
    type: operation
    operation: docker.compose_up
    inputs:
      working_dir: "{{context.WorkingDir}}"
      file: compose.yaml
      services: [web, worker]
      detach: true
    on_success: down
  down:
    type: operation
    operation: docker.compose_down
    inputs:
      working_dir: "{{context.WorkingDir}}"
      file: compose.yaml
      volumes: false
    on_success: done
  done:
    type: terminal
    status: success
```

`compose_up` runs `docker compose up` and then `docker compose ps --format json`.
Service names may contain letters, digits, underscores, dots, and hyphens.

## Registry credentials

The plugin uses the Docker CLI's standard `${DOCKER_CONFIG:-$HOME/.docker}/config.json`
credentials and credential helpers. Authenticate outside the workflow so secrets
do not appear in workflow YAML. These templates intentionally use placeholders:

```sh
# Docker Hub
printf '%s' '<DOCKER_HUB_ACCESS_TOKEN>' |
  docker login docker.io --username '<DOCKER_HUB_USERNAME>' --password-stdin

# GitHub Container Registry
printf '%s' '<GHCR_PERSONAL_ACCESS_TOKEN>' |
  docker login ghcr.io --username '<GITHUB_USERNAME>' --password-stdin

# Amazon ECR (replace all angle-bracket placeholders)
aws ecr get-login-password --region '<AWS_REGION>' |
  docker login --username AWS --password-stdin \
  '<AWS_ACCOUNT_ID>.dkr.ecr.<AWS_REGION>.amazonaws.com'
```

Docker credential helpers, including `docker-credential-ecr-login`, are also
supported through `credHelpers`/`credsStore`. After authentication, push with a
tag whose registry is explicit, or provide `registry` for an unqualified local
tag. For example, `registry: ghcr.io/OWNER` with `tag: IMAGE:TAG` targets
`ghcr.io/OWNER/IMAGE:TAG`. Credentials are looked up for `ghcr.io`. An explicit
registry must identify its host with a qualified domain, a port, or `localhost`.
Running these login or push commands can modify local
credentials or publish images; substitute real values only when intended.

## Daemon and integration test

The daemon must be running, reachable from the plugin process, and authorized
for every requested build, image, container, and registry action. The plugin
does not start Docker. Compose operations additionally require `docker compose
version` to succeed. Remote daemon users must ensure that bind source paths are
meaningful on the daemon host.

The real-daemon integration test builds and runs a uniquely tagged local image,
checks stdout/stderr, and removes test-owned containers and images. Opt in only
on a disposable or appropriately isolated daemon:

```sh
AWF_TEST_REAL_DOCKER=1 go test -tags=integration \
  ./tests/integration/plugins -run '^TestDockerWorkflowBuildsAndRunsImageWithRealDaemon$'
```

Without `AWF_TEST_REAL_DOCKER=1`, the test is skipped.
