# gopi

A Go port of the core of [pi](https://github.com/earendil-works/pi) (the agent loop and the coding tools), built on [goai](https://github.com/zendev-sh/goai) for the LLM layer.

| pi (TypeScript)                                | gopi                                  |
|------------------------------------------------|---------------------------------------|
| `packages/ai`                                  | goai (dependency)                     |
| `packages/agent/src/agent-loop.ts`             | `agent/loop.go`                       |
| `packages/agent/src/agent.ts`                  | `agent/agent.go`                      |
| `packages/agent/src/types.ts`                  | `agent/types.go`                      |
| `validateToolArguments`                        | `agent/schema.go`                     |
| `coding-agent/src/core/tools/*`                | `tools/*`                             |
| `coding-agent/src/core/system-prompt.ts`       | `prompt/prompt.go`                    |
| `resource-loader.ts` (AGENTS.md discovery)     | `prompt.LoadContextFiles`             |
| `core/extensions/*` (ExtensionAPI, runner)     | `extension/*`                         |
| `core/agent-session.ts`                        | `runtime/session.go`                  |
| `main.ts` / interactive mode                   | `cli/*`                               |

## Patterns carried over

- **The loop owns tool execution.** goai is called single-step (`WithMaxSteps(1)`), and tools are sent as definitions only. `agent/loop.go` mirrors `runLoop`: an inner loop over tool calls and steering, and an outer loop over follow-ups.
- **Event protocol.** It emits the same events as pi: `agent_start/end`, `turn_start/end`, `message_start/update/end`, `tool_execution_start/update/end`. `message_update` carries `text_delta`, `thinking_delta` and `toolcall_start/delta/end`. `--mode json` prints them as JSONL.
- **StreamFn contract.** The stream function never fails out of band. Errors and aborts come back as an assistant message with `stopReason` set to `error` or `aborted`.
- **Tool execution.** Parallel is the default. Calls are prepared sequentially, then run concurrently. `tool_execution_end` is emitted in the order the calls finish, and result messages are emitted in source order. Setting a per-tool `ExecutionMode: Sequential` forces the whole batch to run sequentially.
- **Hooks.** `BeforeToolCall` can block a call, optionally with terminate. `AfterToolCall` can override fields of the result. `FinishTurn` can return continue or end. The loop also has `PrepareNextTurn`, `TransformContext` and `ConvertToLLM`.
- **Safety rules.** If a turn stopped on `length`, every tool call in it fails without running, because its arguments may be truncated. A batch terminates early only when every result in it sets `Terminate`. Arguments are validated against the schema, and validation errors are returned to the model.
- **Steering and follow-up queues.** Both default to `one-at-a-time` mode. `Continue()` on a transcript that ends with an assistant message drains the queues, the same as pi.
- **Tools.** The tools keep pi's schemas, its 2000-line/50KB truncation, its continuation notices and its error strings. `edit` does multi-edit, fuzzy matching, uniqueness and overlap checks, and preserves BOM and CRLF. `bash` saves full output to a temp file when truncated and kills the process group on timeout or abort. `grep` and `find` use ripgrep when installed and fall back to a Go file walker.

## Extensions

pi's extension model is ported to Go. Extensions can be written in Go and compiled in, or run as separate processes in any language (there's a Python SDK in `sdk/python`). They can:

- register tools, slash commands, flags, providers and message renderers
- block or patch tool calls, and rewrite tool results
- transform user input, the system prompt and the context sent to the model
- add messages at the end of a turn and request another turn
- ask the user questions through the UI

See [EXTENSIONS.md](EXTENSIONS.md) and [PROTOCOL.md](PROTOCOL.md).

```sh
gopi -e examples/process/guard.py                 # load a process extension
go run ./examples/custom-binary                   # gopi with Go extensions compiled in
```

## Configuration (no default provider)

The settings are merged in this order, with later sources winning:

1. `~/.gopi/config.json`
2. `<project>/.gopi/config.json`
3. `GOPI_PROVIDER`, `GOPI_MODEL`, `GOPI_BASE_URL` and `GOPI_THINKING`
4. Flags

If no provider and model are set, gopi exits with an error.

```json
{
  "provider": "anthropic",
  "model": "<model-id>",
  "apiKeyEnv": "ANTHROPIC_API_KEY",
  "maxOutputTokens": 16000,
  "thinkingLevel": "medium",
  "thinking": {
    "low":    {"thinking": {"type": "enabled", "budgetTokens": 2048}},
    "medium": {"thinking": {"type": "enabled", "budgetTokens": 8192}},
    "high":   {"thinking": {"type": "enabled", "budgetTokens": 24000}}
  },
  "tools": ["read", "bash", "edit", "write", "grep", "find", "ls"]
}
```

Supported providers are anthropic, openai, google, bedrock, ollama, openrouter, groq, xai, deepseek, mistral and compat. `compat` works with any OpenAI-compatible endpoint and needs `baseUrl`.

- **API keys.** gopi reads the key from `apiKey` or `apiKeyEnv`. If neither is set, the provider's own environment variable applies, such as `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`.
- **Bedrock.** Set `region`. Credentials come from AWS environment variables, or set `apiKeyEnv` to use a bearer token.
- **Thinking.** Thinking options are provider-specific, so `thinking` maps each level to the `providerOptions` to send for it. For OpenAI, for example, use `{"reasoning_effort": "high"}`.

## Usage

```sh
go install github.com/tzookb/pi-go/cmd/gopi@latest
gopi                                  # interactive
gopi -p "explain this repo"           # print the final answer
gopi --mode json "run the tests"      # JSONL events
echo "fix lint" | gopi -p             # prompt from stdin
```

In the interactive mode:

- `/help` lists commands, including the ones extensions add. `/tools` lists or sets the active tools, and `/extensions` lists the loaded extensions.

- While the agent is running, pressing Enter queues a steering message. A message starting with `>> text` is queued as a follow-up.
- Ctrl+C aborts the current run.
- `/reset` clears the conversation and `/quit` exits.

## Library use

```go
a := agent.New(agent.Options{
    Model:        anthropic.Chat("<model-id>"),
    SystemPrompt: prompt.Build(prompt.Options{Tools: tools.Coding(cwd), Cwd: cwd}),
    Tools:        tools.Coding(cwd),
    Loop: agent.LoopConfig{
        BeforeToolCall: func(ctx context.Context, c agent.ToolCallContext) *agent.BeforeToolCallResult {
            if c.ToolCall.Name == "bash" && strings.Contains(string(c.Args), "rm -rf") {
                return &agent.BeforeToolCallResult{Block: true, Reason: "blocked by policy"}
            }
            return nil
        },
    },
})
a.Subscribe(func(e agent.Event) { /* render */ })
go a.Prompt(ctx, agent.UserText("add tests for config"))
a.Steer(agent.UserText("use table-driven tests"))
a.WaitForIdle()
```

## Not ported

- **Image attachments.** goai tool results are text-only.
- **Sessions.** There's no JSONL session save or resume, and no session tree or compaction.
- **Other pi features.** Skills, prompt templates, themes, packages, MCP, the TUI, RPC mode and OAuth logins are not included. EXTENSIONS.md lists the pi extension events that aren't ported yet.
- **Model catalog.** There's no model catalog, cost tracking or tool-declaration diffing inside the transcript. Tools are sent with every request.
- **Edit fuzzy matching.** It skips NFKC normalization, to avoid pulling in `golang.org/x/text`.
