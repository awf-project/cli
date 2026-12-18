# AWF Database Step Type Plugin

An example step type plugin for AWF that provides custom database operation step types.

## Features

The Database Step Type Plugin provides the following capabilities:

### Custom Step Types
- Extend AWF with custom `type:` values for database operations
- Define step-specific configuration via `config:` field
- Access results via state interpolation

## Installation

### From Plugin Directory

```bash
cd examples/plugins/awf-plugin-database
make build install
```

The plugin will be installed to `~/.local/share/awf/plugins/awf-plugin-database/`

### Manual Installation

```bash
cd examples/plugins/awf-plugin-database
go build -o awf-plugin-database .
mkdir -p ~/.local/share/awf/plugins/awf-plugin-database
cp awf-plugin-database ~/.local/share/awf/plugins/awf-plugin-database/
cp plugin.yaml ~/.local/share/awf/plugins/awf-plugin-database/
```

## Usage

Once installed, you can use custom step types in workflow YAML:

```yaml
name: database-demo
states:
  initial: fetch
  fetch:
    type: database.query
    config:
      query: "SELECT 1"
    on_success: done
  done:
    type: terminal
    status: success
```

The manifest ID qualifies both `database.query` and `database.execute`.
Both examples require a nonempty string at `config.query` and simulate success
without connecting to a database. The optional connection value is private.
See the [public authoring contract](../../../docs/plugin-authoring.md).

## Testing

Run the test suite:

```bash
make test
```

Tests include:
- Unit tests for plugin interface compliance
- Integration tests using self-hosting pattern (plugin as subprocess)
- Manifest and configuration validation

## Extending the Plugin

The plugin implements the `sdk.StepTypeHandler` interface. To add new step types:

1. Implement `StepTypes()` to register available types
2. Implement `ExecuteStep()` to handle execution requests
3. Return results with `Output`, `Data`, and `ExitCode` fields
