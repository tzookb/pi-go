# Process extension protocol (v1)

A process extension is a program that pi-go starts as a child process. They talk JSON-RPC 2.0 over stdio, one JSON object per line:

- stdin carries host → extension messages
- stdout carries extension → host messages
- stderr is shown to the user, prefixed with the extension's name

**Never write anything else to stdout.**

Both sides can send requests (with an `id`) and notifications (without one). Handle host requests concurrently: a handler may need to call the host (for example `ui/confirm`) while the host is still waiting for that handler's answer.

The process gets these environment variables: `GOPI_EXTENSION=1` and `GOPI_PROTOCOL_VERSION=1`. Its working directory is the project directory, or the extension's own directory when it was loaded from a directory.

## Lifecycle

1. The host sends `initialize`: `{"protocolVersion": 1, "cwd": "...", "name": "..."}`. The extension must answer within 15 seconds with:

```json
{
  "name": "guard",
  "tools": [{"name": "count_words", "label": "", "description": "...", "parameters": {"type": "object", "properties": {}},
             "promptSnippet": "...", "promptGuidelines": ["..."], "executionMode": "parallel|sequential"}],
  "commands": [{"name": "guard", "description": "..."}],
  "flags": [{"name": "guard-strict", "type": "bool|string", "default": false, "description": "..."}],
  "events": ["tool_call", "input", "turn_start"]
}
```

2. The host sends events, tool executions and command executions. These are listed below.
3. At shutdown, the host sends the `shutdown` notification and closes stdin. After 2 seconds it kills the process.

## Host → extension

| Method | Kind | Params | Result |
|---|---|---|---|
| `event` | request | event object (has `type`) | event result or `null` |
| `event` | notification | event object | (none) |
| `tool/execute` | request | `{"toolCallId", "name", "args"}` | `{"content": [...]}` or `{"text": "..."}`, plus optional `"details"`, `"isError"`, `"terminate"` |
| `command/execute` | request | `{"name", "args"}` | `null` |
| `$/cancelRequest` | notification | `{"id"}` | Sent when the host stops waiting (abort). Stop the work. |
| `shutdown` | notification | | |

A JSON-RPC error answer to `tool/execute` becomes a tool error that the model sees. An error answer to `tool_call` **blocks** the call.

### Which events are requests

Hookable events are sent as **requests**, and the host waits for the result:

| Event | Result |
|---|---|
| `session_start` | (wait only, 30-second limit) |
| `session_shutdown` | (wait only, 5-second limit) |
| `input` | `{"action": "continue"}`, `{"action": "transform", "text": "..."}` or `{"action": "handled"}` |
| `before_agent_start` | `{"systemPrompt"?, "message"?: {"customType", "content", "display", "details"}}` |
| `turn_end` | `{"messages"?: [customMessage], "continue"?: bool}` |
| `context` | `{"messages"?: [...]}` (replacement transcript) |
| `before_provider_request` | `{"systemPrompt"?}`. The payload is `{type, model, systemPrompt, messageCount}`. |
| `tool_call` | `{"block"?, "reason"?, "terminate"?, "input"?}`. A non-null `input` replaces the arguments. |
| `tool_result` | `{"content"?, "details"?, "isError"?}` |

All other subscribed events are sent as **notifications**: `agent_start`, `agent_end`, `turn_start`, `message_*`, `tool_execution_*`, `model_select` and `thinking_level_select`.

The event payloads are the JSON form of the Go types in `extension/types.go`. Content parts look like `{"type": "text", "text": "..."}`. Tool calls inside messages look like `{"type": "tool-call", "toolCallId", "toolName", "toolInput"}`.

## Extension → host

| Method | Kind | Params | Result |
|---|---|---|---|
| `tool/update` | notification | `{"toolCallId", "text" or "content", "details"?}` | Streams partial tool output. |
| `log` | notification | `{"level", "message"}` | |
| `ui/notify` | request | `{"message", "level": "info\|warning\|error"}` | `null` |
| `ui/confirm` | request | `{"title", "message"}` | `{"confirmed": bool}`. Fails with code `-32001` when there's no UI. |
| `ui/input` | request | `{"title", "placeholder"}` | `{"value"}`, or `-32001` |
| `ui/select` | request | `{"title", "options": [...]}` | `{"value"}`, or `-32001` |
| `ui/setStatus` | request | `{"key", "text"}` | `null`. An empty `text` clears the status. |
| `session/sendMessage` | request | `{"customType", "content", "display", "details", "deliverAs"?: "steer\|followUp\|nextTurn", "triggerTurn"?}` | `null` |
| `session/sendUserMessage` | request | `{"text", "deliverAs"?}` | `null` |
| `session/getActiveTools` | request | | `{"tools": [names]}` |
| `session/setActiveTools` | request | `{"tools": [names]}` | `null` |
| `session/getAllTools` | request | | `{"tools": [{name, description, source, active}]}` |
| `session/getCommands` | request | | `{"commands": [...]}` |
| `session/getMessages` | request | | `{"messages": [...]}` |
| `session/getSystemPrompt` | request | | `{"systemPrompt"}` |
| `session/getModel` | request | | `{"model", "thinkingLevel"}` |
| `session/setThinkingLevel` | request | `{"level"}` | `null` |
| `session/isIdle` | request | | `{"idle"}` |
| `session/getFlag` | request | `{"name"}` | `{"value"}` |
| `session/abort` | request | | `null` |
| `session/shutdown` | request | | `null`. Asks the front-end to exit. |
