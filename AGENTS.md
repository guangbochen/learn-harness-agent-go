# Agent Harness Design Document

## Overview

This document describes the design of the Go agent harness implemented in the `agents-go/` directory. It is a port of the Python [learn-claude-code](https://github.com/shareAI-lab/learn-claude-code) curriculum, translated to Go with CloudWeGo Eino schema types.

## Design Principles

1. **The loop never changes.** All harness mechanisms are sidecars — they extend via tool handlers and pre-LLM hooks, never by modifying the core `for { Call -> Execute -> Append }` loop.
2. **State that must survive becomes a file.** Tasks, team configs, mailboxes, transcripts — all persisted as JSON/JSONL on disk.
3. **Concurrency is explicit.** Goroutines for background tasks and teammate loops; channels for notifications; `sync.Mutex` for shared state.
4. **Tool dispatch is a map.** Adding a tool = adding one entry to `map[string]*harness.Tool`. The loop does not know tool names.
5. **Context isolation is by fresh message slice.** Subagents get `[]*schema.Message{}`, not a shared reference.

## Architecture

### Shared Package (`pkg/harness/`)

Contains only boilerplate repeated identically across sessions:

- **`model.go`**: `Client` wraps the OpenAI-compatible `*openai.ChatModel` from `cloudwego/eino-ext/components/model/openai`. Defaults to DeepSeek (`https://api.deepseek.com/v1`, `deepseek-chat`); env vars `DEEPSEEK_API_KEY` / `OPENAI_API_KEY` / `OPENAI_BASE_URL` / `MODEL_ID` override.
- **`tool.go`**: `Tool` struct (name, description, JSON schema params, Run function), `ExecuteTools` dispatcher, `BuildSystemPrompt`, JSON helpers.
- **`util.go`**: `SafePath` (path sandboxing), `IsDangerous` (command blocklist), `Truncate`.

### Session Structure

Each `cmd/sNN_*/main.go` is self-contained and readable top-to-bottom:

1. Imports
2. Domain-specific types (TodoItem, Task, MessageBus, etc.)
3. Tool definitions as `harness.Tool` literals
4. The agent loop
5. Base tool Run functions (runBash, runRead, runWrite, runEdit)

Earlier sessions (s01-s04) inline everything. Later sessions reuse the `pkg/harness` package for ChatModel setup and tool utilities.

## LLM Bridge

`Client.Call()` in `pkg/harness/model.go` builds the request and delegates to the eino-ext OpenAI ChatModel:

1. If `system != ""`, prepend a `schema.Message{Role: System, Content: system}` to the slice.
2. If `toolDefs` is non-empty, convert each `harness.Tool` into a `*schema.ToolInfo` (wrapping `Params + Required` as a JSON Schema via `schema.NewParamsOneOfByJSONSchema`) and call `model.WithTools(...)` to obtain a per-call instance.
3. Call `Generate(ctx, messages)`. The returned `*schema.Message` already carries `ToolCalls` populated by Eino — the agent loop reads them directly.

Eino's OpenAI adapter handles all wire-format translation, so the harness no longer maintains a custom Anthropic content-block bridge.

## Tool Schema

Tools declare their input schema as `map[string]any` (raw JSON Schema properties). `Client.Call` marshals `{type: object, properties, required}` and unmarshals into a `*jsonschema.Schema`, which becomes the tool's `ParamsOneOf`. This keeps tool definitions identical across sessions while letting Eino present a model-agnostic tool calling interface.

Example:
```go
&harness.Tool{
    Name:        "bash",
    Description: "Run a shell command.",
    Params: map[string]any{
        "command": map[string]any{"type": "string", "description": "Shell command"},
    },
    Required: []string{"command"},
    Run: func(ctx context.Context, args map[string]any) (string, error) {
        // execute
    },
}
```

## Concurrency Model

| Component | Concurrency Primitive |
|---|---|
| Background tasks | Goroutine + buffered channel |
| Teammate loops | Goroutine per teammate |
| Mailbox writes | `sync.Mutex` on file append |
| Mailbox reads | Single-threaded per agent (no lock needed) |
| Request trackers (shutdown/plan) | `sync.Mutex` on maps |
| Task file CRUD | No locking (single writer per task) |

## File-Based Persistence

| Mechanism | Directory | Format |
|---|---|---|
| Tasks | `.tasks/` | One JSON file per task |
| Team config | `.team/config.json` | JSON |
| Mailboxes | `.team/inbox/*.jsonl` | Append-only JSONL |
| Transcripts | `.transcripts/` | JSON snapshots |
| Worktree index | `.worktrees/index.json` | JSON |
| Events | `.worktrees/events.jsonl` | Append-only JSONL |

## Session Progression

| Session | Adds on top of previous |
|---|---|
| s01 | Bare loop |
| s02 | Tool dispatch map |
| s03 | TodoManager + nag injection |
| s04 | Fresh-context subagent |
| s05 | Two-layer skill loading |
| s06 | 3-layer context compaction |
| s07 | File-persisted task graph |
| s08 | Goroutine background tasks |
| s09 | Persistent named teammates + JSONL mailboxes |
| s10 | Request-correlation FSMs |
| s11 | Idle polling, auto-claim, identity re-injection |
| s12 | Git worktree isolation + lifecycle events |
| s_full | All of s01-s11 combined |

## Invariants

1. Loop body never mutates as features land.
2. Tool dispatch is a map, not a switch.
3. Subagent isolation is by fresh message slice.
4. One `in_progress` per todo / per teammate.
5. Mailboxes and event logs are append-only files.
6. Tasks are the durable plan; conversation memory is volatile.
7. Compression preserves transcripts on disk.
8. Request/response uses correlation IDs and explicit FSM.
9. Background results are injected before the LLM call, never mid-stream.
