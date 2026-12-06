# Extensions

pi-go's extension system is modeled on [pi's](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/extensions.md). An extension can:

- **Register** tools, slash commands, CLI flags, model providers and custom-message renderers.
- **Observe** the agent lifecycle (agent, turn, message and tool-execution events).
- **Gate and transform** user input, the system prompt, the context sent to the model, the provider request, and tool calls and their results.
- **Act** on the session: send messages, start turns, switch tools, model or thinking level, and ask the user questions.

> **Security:** extensions run with your full permissions. Project-local extensions load only for trusted projects (see below).

## Two kinds of extension

| | In-process (Go) | Process (any language) |
|---|---|---|
| Written in | Go | Python, Node, anything that speaks JSON-RPC on stdio |
| Loaded by | `extension.Register` in `init`, compiled into a binary | discovery, config, or `-e path` at runtime |
| API | `*extension.API` (typed) | [PROTOCOL.md](PROTOCOL.md); Python SDK in `sdk/python` |
| Can register providers or message renderers | yes | no |
| Cost | none | one process; a JSON round-trip per hooked event |

Both kinds go through the same runner. A process extension is bridged to typed handlers, so the composition rules below hold for both.

## In-process extensions

```go
package myext

import (
    "context"

    "github.com/tzookb/pi-go/extension"
)

func init() {
    extension.Register("my-ext", func(pi *extension.API) error {
        pi.OnToolCall(func(ctx context.Context, e *extension.ToolCallEvent, c *extension.Context) (*extension.ToolCallResult, error) {
            if e.ToolName == "bash" && !c.HasUI() {
                return &extension.ToolCallResult{Block: true, Reason: "bash needs a human"}, nil
            }
            return nil, nil
        })
        return nil
    })
}
```

Ship a binary with the extensions compiled in. This is the same pattern xcaddy uses; see `examples/custom-binary`:

```go
package main

import (
    "github.com/tzookb/pi-go/cli"
    _ "example.com/myext"
)

func main() { cli.Main() }
```

Embedders that don't use the CLI pass `extension.Source{Name, Factory}` values to `Runner.Load` directly.

## Process extensions

```python
from gopi_extension import Extension
ext = Extension("hello")

@ext.tool("greet", "Greet someone", {"type": "object", "properties": {"name": {"type": "string"}}, "required": ["name"]})
def greet(args, call):
    return f"Hello, {args['name']}!"

ext.run()
```

Run it with `gopi -e hello.py`. The full example is `examples/process/guard.py`. For any other language, see [PROTOCOL.md](PROTOCOL.md).

### Where they are loaded from

The order is:

1. Compiled-in extensions.
2. `~/.gopi/extensions/` (global).
3. `<project>/.gopi/extensions/`, but only if the project is trusted.
4. `extensions` entries in the config. Entries from the project config also need trust.
5. `-e path`, which can be repeated.

Discovery goes one level deep:

- `*.py`, `*.js`, `*.mjs`, `*.ts` (run with `npx tsx`), `*.rb` and `*.sh` are run with their interpreter.
- Executable files are run directly.
- For a directory, the first match wins:
  - an `extension.json` file containing `{"name", "command", "args", "env"}`
  - an `index.{py,js,mjs,ts}` file
  - an executable file named `extension`

Hidden entries, entries starting with `_`, and `*.disabled`, `*.md`, `*.json` and `*.txt` files are skipped.

Config entries can be a path or a command:

```json
{
  "extensions": ["~/code/my-ext.py", {"name": "lint", "command": "node", "args": ["lint.js"]}],
  "disabledExtensions": ["todo"],
  "trustedProjects": ["~/code/my-repo"]
}
```

A project is trusted when one of these holds:

- it's listed in `trustedProjects` in the **global** config (a project can't trust itself)
- you pass `--trust-project`
- `GOPI_TRUST_PROJECT=1` is set

`--no-extensions` skips discovered and configured extensions. Extensions passed with `-e` still load.

## Events

Handlers run in extension load order, then registration order. A handler that errors or panics is reported and skipped, and the next one runs. `tool_call` is the exception (see the table).

| Event | Kind | Notes |
|---|---|---|
| `session_start` | notify | `reason`: `startup` or `reset` |
| `session_shutdown` | notify | Release resources here. `api.OnClose` runs after it. |
| `input` | gate + chain | `transform` feeds the next handler. `handled` stops processing. Runs after slash-command dispatch. |
| `before_agent_start` | chain | Each handler sees the system prompt proposed so far. It can override the prompt for this run and inject a `CustomMessage`. |
| `agent_start` / `agent_end` | notify | |
| `turn_start` | notify | Carries `turnIndex`. |
| `turn_end` | boundary | Handlers see the `continue` decision proposed so far. They can add custom messages (injected before the next request) and set `continue`. Error and aborted turns are hard exits. |
| `message_start` / `message_update` / `message_end` | notify | Only dispatched when something listens. |
| `tool_execution_start` / `_update` / `_end` | notify | |
| `context` | chain | Receives the transcript before conversion and returns a replacement (pruning, injection). |
| `before_provider_request` | in-place | Mutate `e.Request` (system prompt, messages, tools, options). |
| `tool_call` | gate, fails closed | Mutations to `e.Input` carry to later handlers and to execution, without re-validation. The first `Block` wins. A handler error **blocks** the call. |
| `tool_result` | chain | Override content, details or isError. Later handlers see earlier edits. |
| `model_select` / `thinking_level_select` | notify | |

## API

### Registration (inside the factory)

- **Tools.** `RegisterTool(agent.Tool)` adds a tool. Extension tools are active by default. A tool with a built-in tool's name replaces the built-in.
- **Commands.** `RegisterCommand(Command{Name, Description, Handler})` adds a slash command. Commands are dispatched before the `input` event and work while a run is active.
- **Flags.** `RegisterFlag(Flag{Name, Type: "bool"|"string", Default})` adds a CLI flag (`--name`). Read it with `GetFlag(name)`.
- **Providers.** `RegisterProvider(name, ProviderFactory)` makes `"provider": name` usable in the config.
- **Renderers.** `RegisterMessageRenderer(customType, func(agent.Message) string)` controls how custom messages are drawn in the terminal.
- **Cleanup.** `OnClose(func())` registers a function to run at shutdown.

### Actions (any time after startup)

`SendMessage(CustomMessage, SendOptions)` works like pi's `sendMessage`. A custom message's `Content` reaches the model as a user message, and `Display` controls whether UIs show it. Delivery depends on whether a run is active:

| | `DeliverAs` | `TriggerTurn` | What happens |
|---|---|---|---|
| Idle | `nextTurn` | | Held for the next prompt |
| Idle | | `false` | Appended to the transcript |
| Idle | | `true` | Starts a run |
| Running | `steer` | | Injected before the next request |
| Running | `followUp` | | Processed after the run |
| Running | none | `false` | Appended after the run |

The other actions:

- `SendUserMessage(text, deliverAs)` sends text as the user. While a run is active, `deliverAs` is required.
- `ActiveTools`, `SetActiveTools`, `AllTools` and `Commands` read and change the tool set and list commands.
- `SetModel` and `SetThinkingLevel` change the model and thinking level.
- `Context()` returns a handler context for use outside handlers, for example from a goroutine.

### Context (passed to every handler)

`Cwd()`, `Mode()` (`interactive`, `print` or `json`), `HasUI()`, `UI()`, `Model()`, `ThinkingLevel()`, `IsIdle()`, `Abort()`, `HasPendingMessages()`, `SystemPrompt()`, `Messages()`, `Shutdown()`.

`UI()` offers `Notify`, `Confirm`, `Input`, `Select` and `SetStatus`. In print and json mode it's `NoUI`: questions return `ErrNoUI`, which `Confirm` turns into `false`. Gates should fail closed in that case.

## Examples

- **`examples/extensions/permissiongate`** confirms dangerous bash commands and writes outside the project, and blocks them when there's no UI. `--yolo` skips the gate.
- **`examples/extensions/todo`** shows a stateful tool, a `/todos` command, `before_agent_start` prompt injection and a message renderer.
- **`examples/process/guard.py`** is a Python process extension. It has a tool with streaming updates and cancellation, a `tool_call` gate that asks the user, an `input` transform, a command, a flag and a status line.

## Differences from pi

These pi events aren't implemented, because the features behind them don't exist here yet:

- Session tree and compaction events (`session_before_*`, `session_tree`, `session_compact`), because there are no sessions or compaction.
- `context_with_system`, `cache_warming_decision`, the provider header and stream events, `user_bash`, `resources_discover` and `project_trust`.

These parts of the API aren't implemented either:

- TUI customization: renderers for tools and entries, shortcuts and themes.
- MCP registration.
- Package installation from npm or git.
