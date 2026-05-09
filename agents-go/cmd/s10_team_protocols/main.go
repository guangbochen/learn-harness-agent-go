// s10_team_protocols.go - Team Protocols
//
// Teammates need shared communication rules.
//
//     Shutdown FSM:    pending -> approved | rejected
//     Plan approval:   pending -> approved | rejected
//
// Key insight: "One request-response pattern drives all negotiation."

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

var validMsgTypes = map[string]bool{
	"message": true, "broadcast": true, "shutdown_request": true,
	"shutdown_response": true, "plan_approval_response": true,
}

type MessageBus struct {
	dir string
	mu  sync.Mutex
}

func NewMessageBus(dir string) *MessageBus {
	os.MkdirAll(dir, 0755)
	return &MessageBus{dir: dir}
}

func (mb *MessageBus) Send(sender, to, content, msgType string, extra map[string]any) string {
	if !validMsgTypes[msgType] {
		return fmt.Sprintf("Error: Invalid type '%s'", msgType)
	}
	msg := map[string]any{"type": msgType, "from": sender, "content": content, "timestamp": time.Now().Unix()}
	for k, v := range extra {
		msg[k] = v
	}
	data, _ := json.Marshal(msg)
	mb.mu.Lock()
	defer mb.mu.Unlock()
	f, _ := os.OpenFile(filepath.Join(mb.dir, fmt.Sprintf("%s.jsonl", to)), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	f.WriteString(string(data) + "\n")
	f.Close()
	return fmt.Sprintf("Sent %s to %s", msgType, to)
}

func (mb *MessageBus) ReadInbox(name string) []map[string]any {
	path := filepath.Join(mb.dir, fmt.Sprintf("%s.jsonl", name))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	os.WriteFile(path, []byte{}, 0644)
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) == nil {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func (mb *MessageBus) Broadcast(sender, content string, teammates []string) string {
	count := 0
	for _, name := range teammates {
		if name != sender {
			mb.Send(sender, name, content, "broadcast", nil)
			count++
		}
	}
	return fmt.Sprintf("Broadcast to %d teammates", count)
}

type TeammateManager struct {
	dir              string
	configPath       string
	config           map[string]any
	threads          map[string]context.CancelFunc
	mu               sync.Mutex
	bus              *MessageBus
	client           *harness.Client
	workDir          string
	shutdownRequests map[string]map[string]any // request_id -> state
	planRequests     map[string]map[string]any
	reqMu            sync.Mutex
}

func NewTeammateManager(dir string, bus *MessageBus, client *harness.Client, workDir string) *TeammateManager {
	os.MkdirAll(dir, 0755)
	tm := &TeammateManager{
		dir: dir, configPath: filepath.Join(dir, "config.json"),
		config: map[string]any{"team_name": "default", "members": []any{}},
		threads: make(map[string]context.CancelFunc), bus: bus, client: client, workDir: workDir,
		shutdownRequests: make(map[string]map[string]any),
		planRequests:     make(map[string]map[string]any),
	}
	if data, err := os.ReadFile(tm.configPath); err == nil {
		json.Unmarshal(data, &tm.config)
	}
	return tm
}

func (tm *TeammateManager) saveConfig() {
	data, _ := json.MarshalIndent(tm.config, "", "  ")
	os.WriteFile(tm.configPath, data, 0644)
}

func (tm *TeammateManager) findMember(name string) map[string]any {
	members, _ := tm.config["members"].([]any)
	for _, m := range members {
		member, _ := m.(map[string]any)
		if member["name"] == name {
			return member
		}
	}
	return nil
}

func (tm *TeammateManager) Spawn(name, role, prompt string) string {
	member := tm.findMember(name)
	if member != nil {
		if status, _ := member["status"].(string); status != "idle" && status != "shutdown" {
			return fmt.Sprintf("Error: '%s' is currently %s", name, status)
		}
		member["status"] = "working"
		member["role"] = role
	} else {
		members, _ := tm.config["members"].([]any)
		tm.config["members"] = append(members, map[string]any{"name": name, "role": role, "status": "working"})
	}
	tm.saveConfig()
	ctx, cancel := context.WithCancel(context.Background())
	tm.mu.Lock()
	tm.threads[name] = cancel
	tm.mu.Unlock()
	go tm.teammateLoop(ctx, name, role, prompt)
	return fmt.Sprintf("Spawned '%s' (role: %s)", name, role)
}

func (tm *TeammateManager) teammateLoop(ctx context.Context, name, role, prompt string) {
	sysPrompt := fmt.Sprintf("You are '%s', role: %s. Use send_message to communicate. You can respond to shutdown_requests and submit plans for approval.", name, role)
	messages := []*schema.Message{{Role: schema.User, Content: prompt}}

	handlers := map[string]*harness.Tool{
		"bash": {Name: "bash", Description: "Run a shell command.", Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"}, Run: runBash(tm.workDir)},
		"read_file": {Name: "read_file", Description: "Read file contents.", Params: map[string]any{"path": map[string]any{"type": "string"}}, Required: []string{"path"}, Run: runRead(tm.workDir)},
		"write_file": {Name: "write_file", Description: "Write content to a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, Required: []string{"path", "content"}, Run: runWrite(tm.workDir)},
		"edit_file": {Name: "edit_file", Description: "Replace exact text in a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}}, Required: []string{"path", "old_text", "new_text"}, Run: runEdit(tm.workDir)},
		"send_message": {
			Name: "send_message", Description: "Send a message to a teammate.",
			Params: map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "msg_type": map[string]any{"type": "string"}},
			Required: []string{"to", "content"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				to, _ := args["to"].(string); content, _ := args["content"].(string); msgType, _ := args["msg_type"].(string)
				if msgType == "" { msgType = "message" }
				return tm.bus.Send(name, to, content, msgType, nil), nil
			},
		},
		"read_inbox": {
			Name: "read_inbox", Description: "Read and drain your inbox.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				msgs := tm.bus.ReadInbox(name)
				return harness.MustMarshalJSON(msgs), nil
			},
		},
		"shutdown_response": {
			Name: "shutdown_response", Description: "Respond to a shutdown request (approve or reject).",
			Params: map[string]any{"request_id": map[string]any{"type": "string"}, "decision": map[string]any{"type": "string", "enum": []string{"approve", "reject"}}},
			Required: []string{"request_id", "decision"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				reqID, _ := args["request_id"].(string); decision, _ := args["decision"].(string)
				tm.reqMu.Lock()
				if req, ok := tm.shutdownRequests[reqID]; ok {
					req["status"] = decision
				}
				tm.reqMu.Unlock()
				return fmt.Sprintf("Shutdown %s: %s", reqID, decision), nil
			},
		},
		"plan_approval": {
			Name: "plan_approval", Description: "Submit a plan for lead approval.",
			Params: map[string]any{"request_id": map[string]any{"type": "string"}, "plan": map[string]any{"type": "string"}},
			Required: []string{"request_id", "plan"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				reqID, _ := args["request_id"].(string); plan, _ := args["plan"].(string)
				tm.reqMu.Lock()
				tm.planRequests[reqID] = map[string]any{"from": name, "plan": plan, "status": "pending"}
				tm.reqMu.Unlock()
				// Send to lead inbox
				tm.bus.Send(name, "lead", plan, "plan_approval_response", map[string]any{"request_id": reqID})
				return fmt.Sprintf("Plan submitted: %s", reqID), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	for i := 0; i < 50; i++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		inbox := tm.bus.ReadInbox(name)
		for _, msg := range inbox {
			// Check for shutdown requests from lead
			if msgType, _ := msg["type"].(string); msgType == "shutdown_request" {
				if reqID, ok := msg["request_id"].(string); ok {
					tm.reqMu.Lock()
					tm.shutdownRequests[reqID] = map[string]any{"from": msg["from"], "status": "pending"}
					tm.reqMu.Unlock()
				}
			}
			data, _ := json.Marshal(msg)
			messages = append(messages, &schema.Message{Role: schema.User, Content: string(data)})
		}

		resp, err := tm.client.Call(ctx, messages, sysPrompt, toolDefs)
		if err != nil {
			break
		}
		messages = append(messages, resp)

		if len(resp.ToolCalls) == 0 {
			break
		}

		results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
		messages = append(messages, results...)

		// Check if shutdown was approved
		tm.reqMu.Lock()
		for reqID, req := range tm.shutdownRequests {
			if from, _ := req["from"].(string); from == "lead" {
				if status, _ := req["status"].(string); status == "approve" {
					delete(tm.shutdownRequests, reqID)
					tm.reqMu.Unlock()
					member := tm.findMember(name)
					if member != nil {
						member["status"] = "shutdown"
						tm.saveConfig()
					}
					return
				}
			}
		}
		tm.reqMu.Unlock()
	}

	member := tm.findMember(name)
	if member != nil {
		member["status"] = "idle"
		tm.saveConfig()
	}
}

func (tm *TeammateManager) ListAll() string {
	members, _ := tm.config["members"].([]any)
	if len(members) == 0 {
		return "No teammates."
	}
	lines := []string{fmt.Sprintf("Team: %s", tm.config["team_name"])}
	for _, m := range members {
		member, _ := m.(map[string]any)
		lines = append(lines, fmt.Sprintf("  %s (%s): %s", member["name"], member["role"], member["status"]))
	}
	return strings.Join(lines, "\n")
}

func (tm *TeammateManager) MemberNames() []string {
	var names []string
	members, _ := tm.config["members"].([]any)
	for _, m := range members {
		member, _ := m.(map[string]any)
		if name, ok := member["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func (tm *TeammateManager) ShutdownRequest(name string) string {
	reqID := fmt.Sprintf("shutdown_%d", time.Now().UnixNano())
	tm.reqMu.Lock()
	tm.shutdownRequests[reqID] = map[string]any{"to": name, "status": "pending"}
	tm.reqMu.Unlock()
	tm.bus.Send("lead", name, "Please shutdown when ready.", "shutdown_request", map[string]any{"request_id": reqID})
	return fmt.Sprintf("Shutdown request %s sent to %s", reqID, name)
}

func (tm *TeammateManager) PlanApprovalResponse(reqID, decision string) string {
	tm.reqMu.Lock()
	if req, ok := tm.planRequests[reqID]; ok {
		req["status"] = decision
		if to, ok := req["from"].(string); ok {
			tm.reqMu.Unlock()
			tm.bus.Send("lead", to, fmt.Sprintf("Plan %s: %s", decision, reqID), "plan_approval_response", map[string]any{"request_id": reqID, "decision": decision})
			return fmt.Sprintf("Plan %s %s", reqID, decision)
		}
	}
	tm.reqMu.Unlock()
	return fmt.Sprintf("Error: Plan request %s not found", reqID)
}

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir, "You are a team lead. Manage shutdown and plan approval protocols.")

	teamDir := filepath.Join(workDir, ".team")
	inboxDir := filepath.Join(teamDir, "inbox")
	bus := NewMessageBus(inboxDir)
	team := NewTeammateManager(teamDir, bus, client, workDir)

	handlers := map[string]*harness.Tool{
		"bash":       {Name: "bash", Description: "Run a shell command.", Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"}, Run: runBash(workDir)},
		"read_file":  {Name: "read_file", Description: "Read file contents.", Params: map[string]any{"path": map[string]any{"type": "string"}}, Required: []string{"path"}, Run: runRead(workDir)},
		"write_file": {Name: "write_file", Description: "Write content to a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, Required: []string{"path", "content"}, Run: runWrite(workDir)},
		"edit_file":  {Name: "edit_file", Description: "Replace exact text in a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}}, Required: []string{"path", "old_text", "new_text"}, Run: runEdit(workDir)},
		"spawn_teammate": {
			Name: "spawn_teammate", Description: "Spawn a persistent teammate.",
			Params: map[string]any{"name": map[string]any{"type": "string"}, "role": map[string]any{"type": "string"}, "prompt": map[string]any{"type": "string"}},
			Required: []string{"name", "role", "prompt"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return team.Spawn(args["name"].(string), args["role"].(string), args["prompt"].(string)), nil
			},
		},
		"list_teammates": {
			Name: "list_teammates", Description: "List all teammates.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return team.ListAll(), nil
			},
		},
		"send_message": {
			Name: "send_message", Description: "Send a message to a teammate.",
			Params: map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "msg_type": map[string]any{"type": "string"}},
			Required: []string{"to", "content"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				to, _ := args["to"].(string); content, _ := args["content"].(string); msgType, _ := args["msg_type"].(string)
				if msgType == "" { msgType = "message" }
				return bus.Send("lead", to, content, msgType, nil), nil
			},
		},
		"read_inbox": {
			Name: "read_inbox", Description: "Read and drain the lead's inbox.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				msgs := bus.ReadInbox("lead")
				return harness.MustMarshalJSON(msgs), nil
			},
		},
		"broadcast": {
			Name: "broadcast", Description: "Send a message to all teammates.",
			Params: map[string]any{"content": map[string]any{"type": "string"}},
			Required: []string{"content"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return bus.Broadcast("lead", args["content"].(string), team.MemberNames()), nil
			},
		},
		"shutdown_request": {
			Name: "shutdown_request", Description: "Request a teammate to shutdown gracefully.",
			Params: map[string]any{"name": map[string]any{"type": "string"}},
			Required: []string{"name"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return team.ShutdownRequest(args["name"].(string)), nil
			},
		},
		"shutdown_response": {
			Name: "shutdown_response", Description: "Respond to a teammate's shutdown request.",
			Params: map[string]any{"request_id": map[string]any{"type": "string"}, "decision": map[string]any{"type": "string", "enum": []string{"approve", "reject"}}},
			Required: []string{"request_id", "decision"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return "Lead does not process shutdown_response directly", nil
			},
		},
		"plan_approval": {
			Name: "plan_approval", Description: "Approve or reject a plan from a teammate.",
			Params: map[string]any{"request_id": map[string]any{"type": "string"}, "decision": map[string]any{"type": "string", "enum": []string{"approve", "reject"}}},
			Required: []string{"request_id", "decision"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return team.PlanApprovalResponse(args["request_id"].(string), args["decision"].(string)), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s10 team protocols — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms10 >> \033[0m")
		if !scanner.Scan() {
			break
		}
		query := strings.TrimSpace(scanner.Text())
		if query == "" || query == "q" || query == "exit" {
			break
		}

		messages := []*schema.Message{{Role: schema.User, Content: query}}
		ctx := context.Background()

		for {
			inbox := bus.ReadInbox("lead")
			if len(inbox) > 0 {
				data, _ := json.Marshal(inbox)
				messages = append(messages, &schema.Message{Role: schema.User, Content: fmt.Sprintf("<inbox>%s</inbox>", string(data))})
			}

			resp, err := client.Call(ctx, messages, system, toolDefs)
			if err != nil {
				fmt.Println("Error:", err)
				break
			}
			messages = append(messages, resp)

			if len(resp.ToolCalls) == 0 {
				fmt.Println(resp.Content)
				break
			}

			results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
			messages = append(messages, results...)
		}
		fmt.Println()
	}
}

func runBash(workDir string) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		cmdStr, _ := args["command"].(string)
		if harness.IsDangerous(cmdStr) {
			return "Error: Dangerous command blocked", nil
		}
		ctx, cancel := context.WithTimeout(ctx, 120)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
		cmd.Dir = workDir
		out, _ := cmd.CombinedOutput()
		result := strings.TrimSpace(string(out))
		if result == "" {
			return "(no output)", nil
		}
		return harness.Truncate(result, 50000), nil
	}
}

func runRead(workDir string) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		path, _ := args["path"].(string)
		safePath, err := harness.SafePath(workDir, path)
		if err != nil {
			return err.Error(), nil
		}
		data, err := os.ReadFile(safePath)
		if err != nil {
			return fmt.Sprintf("Error: %v", err), nil
		}
		return harness.Truncate(string(data), 50000), nil
	}
}

func runWrite(workDir string) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		path, _ := args["path"].(string)
		content, _ := args["content"].(string)
		safePath, err := harness.SafePath(workDir, path)
		if err != nil {
			return err.Error(), nil
		}
		parent := safePath[:strings.LastIndex(safePath, "/")]
		os.MkdirAll(parent, 0755)
		if err := os.WriteFile(safePath, []byte(content), 0644); err != nil {
			return fmt.Sprintf("Error: %v", err), nil
		}
		return fmt.Sprintf("Wrote %d bytes", len(content)), nil
	}
}

func runEdit(workDir string) func(context.Context, map[string]any) (string, error) {
	return func(ctx context.Context, args map[string]any) (string, error) {
		path, _ := args["path"].(string)
		oldText, _ := args["old_text"].(string)
		newText, _ := args["new_text"].(string)
		safePath, err := harness.SafePath(workDir, path)
		if err != nil {
			return err.Error(), nil
		}
		data, err := os.ReadFile(safePath)
		if err != nil {
			return fmt.Sprintf("Error: %v", err), nil
		}
		content := string(data)
		if !strings.Contains(content, oldText) {
			return fmt.Sprintf("Error: Text not found in %s", path), nil
		}
		content = strings.Replace(content, oldText, newText, 1)
		if err := os.WriteFile(safePath, []byte(content), 0644); err != nil {
			return fmt.Sprintf("Error: %v", err), nil
		}
		return fmt.Sprintf("Edited %s", path), nil
	}
}
