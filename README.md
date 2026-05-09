# Learn Claude Code — Go Harness Edition

Go port of the [learn-claude-code](https://github.com/shareAI-lab/learn-claude-code) harness engineering curriculum, built with [CloudWeGo Eino](https://www.cloudwego.io/docs/eino/) and the [eino-ext OpenAI ChatModel](https://github.com/cloudwego/eino-ext/tree/main/components/model/openai). Defaults target DeepSeek; any OpenAI-compatible endpoint works via env vars.

## Philosophy

This repo teaches **harness engineering** — building the environment (tools, knowledge, context, permissions) that surrounds an LLM agent. The Go edition uses Eino's `schema.Message` and `schema.ToolCall` types for message/tool interchange, while the agent loop, task system, team coordination, and worktree isolation are implemented from scratch in idiomatic Go.

> **Agency comes from the model. The harness makes agency real.**

## Quick Start

```bash
cd agents-go
go mod tidy

# Default: DeepSeek
export DEEPSEEK_API_KEY=sk-...

# Override any OpenAI-compatible endpoint:
#   export OPENAI_API_KEY=...        # falls back when DEEPSEEK_API_KEY unset
#   export OPENAI_BASE_URL=https://api.openai.com/v1
#   export MODEL_ID=gpt-4o-mini       # or OPENAI_MODEL

# Run individual sessions
go run ./cmd/s01_agent_loop
go run ./cmd/s02_tool_use
go run ./cmd/s03_todo_write
# ... etc

# Or the capstone
go run ./cmd/s_full
```

**Env precedence**

| Field    | Order                                                          | Default                          |
|----------|----------------------------------------------------------------|----------------------------------|
| API key  | `DEEPSEEK_API_KEY` → `OPENAI_API_KEY`                           | (required)                       |
| Base URL | `OPENAI_BASE_URL`                                              | `https://api.deepseek.com/v1`    |
| Model    | `MODEL_ID` → `OPENAI_MODEL`                                    | `deepseek-chat`                  |

## Architecture

```
agents-go/
├── cmd/
│   ├── s01_agent_loop/          # Bare loop: bash only
│   ├── s02_tool_use/            # Tool dispatch map
│   ├── s03_todo_write/          # TodoManager + nag
│   ├── s04_subagent/            # Fresh-context subagent
│   ├── s05_skill_loading/       # Two-layer skill injection
│   ├── s06_context_compact/     # 3-layer compression
│   ├── s07_task_system/         # File-based task graph
│   ├── s08_background_tasks/    # Goroutine fire-and-forget
│   ├── s09_agent_teams/         # Per-goroutine teammates + JSONL inboxes
│   ├── s10_team_protocols/      # Shutdown + plan approval FSM
│   ├── s11_autonomous_agents/   # Idle cycle + auto-claim
│   ├── s12_worktree_isolation/  # Git worktree execution lanes
│   └── s_full/                  # Capstone: all mechanisms combined
└── pkg/harness/
    ├── model.go                 # eino-ext OpenAI ChatModel (DeepSeek default)
    ├── tool.go                  # Tool execution helpers
    └── util.go                  # SafePath, IsDangerous, Truncate
```

## Eino vs. Custom Code

| Mechanism | Eino Provides | Custom Build |
|-----------|--------------|--------------|
| Message schema (`schema.Message`, `ToolCall`) | Yes | — |
| Chat model (OpenAI-compatible, incl. DeepSeek) | Yes (`eino-ext/components/model/openai`) | — |
| Tool dispatch map | No | `map[string]*Tool` |
| Todo system | No | `TodoManager` |
| Subagent isolation | No | Fresh `[]*schema.Message` |
| Skill loading | No | `SkillLoader` (YAML frontmatter) |
| Context compaction | No | 3-layer custom |
| File-based tasks | No | `TaskManager` (JSON CRUD) |
| Background execution | No | Goroutine + channel |
| Agent teams | No | `MessageBus` (JSONL) + `TeammateManager` |
| Team protocols | No | FSM with `request_id` |
| Autonomous idle/claim | No | WORK/IDLE state machine |
| Worktree isolation | No | `WorktreeManager` (git wrapper) |

## Learning Path

```
Phase 1: THE LOOP                    Phase 2: PLANNING & KNOWLEDGE
==================                   ==============================
s01  The Agent Loop          [1]     s03  TodoWrite               [5]
     for + ToolCalls                   TodoManager + nag reminder
     |                                 |
     +-> s02  Tool Use        [4]     s04  Subagents            [5]
              map[string]*Tool            fresh messages[] per child
                                          |
                                     s05  Skills               [5]
                                          SKILL.md via tool_result
                                          |
                                     s06  Context Compact      [5]
                                          3-layer compression

Phase 3: PERSISTENCE                 Phase 4: TEAMS
==================                   =====================
s07  Tasks                   [8]     s09  Agent Teams             [9]
     file-based CRUD + deps             teammates + JSONL mailboxes
     |                                  |
s08  Background Tasks        [6]     s10  Team Protocols          [12]
     goroutine + channel                shutdown + plan approval FSM
                                          |
                                     s11  Autonomous Agents       [14]
                                          idle cycle + auto-claim

                                     [N] = number of tools
```

## Session Table

| Session | Topic | Motto |
|---------|-------|-------|
| s01 | The Agent Loop | *One loop & Bash is all you need* |
| s02 | Tool Use | *Adding a tool means adding one handler* |
| s03 | TodoWrite | *An agent without a plan drifts* |
| s04 | Subagents | *Break big tasks down; each subtask gets a clean context* |
| s05 | Skills | *Load knowledge when you need it, not upfront* |
| s06 | Context Compact | *Context will fill up; you need a way to make room* |
| s07 | Task System | *Break big goals into small tasks, order them, persist to disk* |
| s08 | Background Tasks | *Run slow operations in the background; the agent keeps thinking* |
| s09 | Agent Teams | *When the task is too big for one, delegate to teammates* |
| s10 | Team Protocols | *Teammates need shared communication rules* |
| s11 | Autonomous Agents | *Teammates scan the board and claim tasks themselves* |
| s12 | Worktree Isolation | *Each works in its own directory, no interference* |

## The Core Pattern

```go
for {
    resp, err := client.Call(ctx, messages, system, tools)
    messages = append(messages, resp)

    if len(resp.ToolCalls) == 0 {  // stop_reason != "tool_use"
        return resp.Content         // done
    }

    results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
    messages = append(messages, results...)
}
```

Every session layers one harness mechanism on top of this loop — without changing the loop itself.

## Verification

```bash
cd agents-go
go build ./cmd/...
go vet ./cmd/...
```

## License

MIT
