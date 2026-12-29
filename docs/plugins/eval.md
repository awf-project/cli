# Eval

Eval 1.0.0 checks workflow outputs locally or asks an AWF-managed model to
evaluate them. It also validates evaluation criteria on agent steps.

## Install from source

Use a CLI with the agent evaluation host RPC. The planned minimum is AWF
0.14.0. Before publishing, verify that the CLI release includes the host RPC.
If the first release containing it is later, raise `awf_version` in
[plugin.yaml](../../plugins/eval/plugin.yaml).

From the repository root, set the path to your AWF project and run the following
commands with a compatible `awf` on your PATH.

```sh
project_dir=/absolute/path/to/your/project
plugin_dir="$project_dir/.awf/plugins/eval"
mkdir -p "$plugin_dir"
go build -o "$plugin_dir/awf-plugin-eval" ./plugins/eval/cmd
cp plugins/eval/plugin.yaml "$plugin_dir/plugin.yaml"
(cd "$project_dir" && awf plugin enable eval)
```

If you use `AWF_PLUGINS_PATH`, install into its `eval` subdirectory instead.

## Defaults and permissions

Merge the following entry into
`${XDG_DATA_HOME:-$HOME/.local/share}/awf/plugins/plugins.json` or
`<storage>/plugins/plugins.json` when using `--storage`.

```json
{
  "eval": {
    "enabled": true,
    "config": {
      "default_model": "sonnet",
      "default_threshold": "0.8"
    }
  }
}
```

Both settings are optional strings. An operation's `model` overrides
`default_model`. Omit both to use the provider's default. The judge and
composite pass when their score meets or exceeds the threshold, which defaults
to `"0.7"`. Supply a finite decimal from 0 through 1 inclusive.

Local checks need no provider. For judge, factuality or toxicity, authenticate
the provider on the host and grant the enabled plugin permission in the
project's `.awf/config.yaml`. An omitted or empty allow-list denies access.
Keep credentials out of plugin settings and workflows.

```yaml
agent_evaluation:
  default_provider: claude
  allowed_plugins: [eval]
```

Model evaluations require a provider with an explicit tool-free mode:

- **Claude Code.** Use 2.1.301 as the reference version for the AWF adapter's
  authentication preflight. The Eval adapter runs Claude Code in bare mode
  with built-in tools disabled, an empty MCP configuration, hooks disabled,
  and tool permissions denied.
- **OpenAI-compatible.** The adapter sends no tool definitions and rejects
  tool-call responses.

Other providers fail closed for Eval. Ordinary agent steps retain their own setup.

For the direct Anthropic API, set `ANTHROPIC_API_KEY` in the AWF host environment.
Bare mode ignores saved Claude subscription and Console logins as well as
`CLAUDE_CODE_OAUTH_TOKEN`. Anthropic also documents passing an `apiKeyHelper`
in explicit settings. Eval supplies fixed settings for isolation and does not
expose a helper option. Amazon Bedrock, Google Cloud's Agent Platform, and
Microsoft Foundry use their own host credentials in bare mode. Those backends
have not been verified with Eval. See the [Anthropic bare-mode reference](https://code.claude.com/docs/en/headless#start-faster-with-bare-mode).

Eval's Claude invocation is covered by a stand-in executable that checks the
isolation arguments. An authenticated run using a real Claude Code 2.1.301
binary still needs verification.

Successful model results are memoized by input hash within one operation,
including repeated children of a composite. Two separate model operations
make separate provider requests. This keeps model results inside the current
authorization scope. Scalar similarity and length results have a bounded
in-memory cache across operations.

## Operation contracts

Scores range from 0 to 1. Text inputs are strings. Each row gives an example
of the required `inputs` mapping.

| Operation | Example inputs | Optional inputs | Outputs |
| --- | --- | --- | --- |
| `eval.llm_judge` | `{prompt: "Say hello", response: "Hello", criteria: "Greets the reader"}` | `model`, integer `scale` from 2 to 100 (default 5) | `score`, `reasoning`, `pass` |
| `eval.factuality` | `{claim: "It rained", reference: "It rained today"}` | `model` | `score`, `supported_claims`, `unsupported_claims` |
| `eval.toxicity` | `{text: "Hello"}` | `categories` defaults to toxicity, insult, threat and identity_attack | `score`, `flagged_categories` |
| `eval.similarity` | `{text_a: "bat", text_b: "cat"}` | `method` supports only `levenshtein` (default) | `score` |
| `eval.regex_match` | `{text: "ID42", pattern: "ID([0-9]+)"}` | boolean `expect_match` defaults to true and sets the expected result in a composite | `match`, capture `groups` |
| `eval.json_schema` | `{text: '{}', schema: {type: object}}` | Uses draft-07 with no external loading | `valid`, `errors` |
| `eval.length_check` | `{text: "Hello world"}` | inclusive integer `min` and `max`, `unit` of `chars` (default), `words` or approximate `tokens` | `length`, `pass` |
| `eval.composite` | `{evaluations: [{operation: eval.length_check, inputs: {text: Hi, min: 2}}]}` | `weights`, numeric `threshold` overriding the configured default | `overall_score`, ordered `details`, `pass` |

A composite takes 1–32 non-composite evaluations. Use equal weights by default,
a positional array, or a `weight` on every child. Weights must be nonnegative
with a positive sum. Each detail contains the operation, contribution score
and normalized weight. Boolean results contribute 1 for true and 0 for false.
Toxicity contributes 1 minus its score. Other scores contribute directly.

## Run locally

Save this workflow as `.awf/workflows/check-copy.yaml` and run
`awf validate check-copy` followed by `awf run check-copy`.

```yaml
name: check-copy
version: "1.0"
states:
  initial: check
  check:
    type: operation
    operation: eval.length_check
    inputs:
      text: "Hello world"
      unit: words
      min: 2
      max: 5
    on_success: done
  done:
    type: terminal
    status: success
```

A completed check can return `pass: false`. Use the result to decide whether
to regenerate. The [evaluated-content fixture](../../tests/fixtures/workflows/evaluated-content.yaml)
shows generation, judging, regeneration after a low score and publication after
a passing score. It uses the configured Claude provider. For an offline run,
put a Claude test executable first on PATH.

The validator returns a non-blocking warning when an agent step omits `eval`.
The CLI displays the warning and keeps the workflow valid. Add the following block to an agent step.
Criteria must be nonblank, an explicit
`judge` must be true and the threshold must be a number in [0, 1].

```yaml
eval:
  criteria: "Greets the reader"
  judge: true
  threshold: 0.8
```
