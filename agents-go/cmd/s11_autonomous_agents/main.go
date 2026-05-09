// s11_autonomous_agents.go - Autonomous Agents
//
// Teammates scan the board and claim tasks themselves.
//
//     WORK -> idle tool -> IDLE (poll inbox + task board) -> auto-claim -> WORK
//
// Key insight: "No need for the lead to assign each one."

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

type TaskManager struct {
	dir    string
	nextID int
}

func NewTaskManager(dir string) *TaskManager {
	os.MkdirAll(dir, 0755)
	tm := &TaskManager{dir: dir}
	tm.nextID = tm.maxID() + 1
	return tm
}

func (tm *TaskManager) maxID() int {
	max := 0
	entries, _ := os.ReadDir(tm.dir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "task_") && strings.HasSuffix(entry.Name(), ".json") {
			idStr := strings.TrimPrefix(strings.TrimSuffix(entry.Name(), ".json"), "task_")
			if id, err := strconv.Atoi(idStr); err == nil && id > max {
				max = id
			}
		}
	}
	return max
}

func (tm *TaskManager) ScanUnclaimed() []map[string]any {
	var tasks []map[string]any
	entries, _ := os.ReadDir(tm.dir)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "task_") {
			continue
		}
		path := filepath.Join(tm.dir, entry.Name())
		data, _ := os.ReadFile(path)
		var task map[string]any
		if json.Unmarshal(data, &task) != nil {
			continue
		}
		status, _ := task["status"].(string)
		owner, _ := task["owner"].(string)
		blockedBy, _ := task["blockedBy"].([]any)
		if status == "pending" && owner == "" && len(blockedBy) == 0 {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

func (tm *TaskManager) Claim(taskID int, owner string) string {
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", taskID))
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("Error: task %d not found", taskID)
	}
	var task map[string]any
	json.Unmarshal(data, &task)
	task["status"] = "in_progress"
	task["owner"] = owner
	os.WriteFile(path, []byte(harness.MustMarshalJSON(task)), 0644)
	return fmt.Sprintf("Claimed task #%d", taskID)
}

type TeammateManager struct {
	dir       string
	configPath string
	config    map[string]any
	threads   map[string]context.CancelFunc
	mu        sync.Mutex
	bus       *MessageBus
	client    *harness.Client
	workDir   string
	tasks     *TaskManager
}

func NewTeammateManager(dir string, bus *MessageBus, client *harness.Client, workDir string, tasks *TaskManager) *TeammateManager {
	os.MkdirAll(dir, 0755)
	tm := &TeammateManager{
		dir: dir, configPath: filepath.Join(dir, "config.json"),
		config: map[string]any{"team_name": "default", "members": []any{}},
		threads: make(map[string]context.CancelFunc), bus: bus, client: client, workDir: workDir,
		tasks: tasks,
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
	identity := fmt.Sprintf("You are '%s', role: %s, at %s.", name, role, tm.workDir)
	sysPrompt := identity + " Use send_message to communicate. Use idle when waiting. Use claim_task to claim unblocked work."
	messages := []*schema.Message{{Role: schema.User, Content: prompt}}
	phase := "WORK" // WORK or IDLE

	baseHandlers := map[string]*harness.Tool{
		"bash":       {Name: "bash", Description: "Run a shell command.", Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"}, Run: runBash(tm.workDir)},
		"read_file":  {Name: "read_file", Description: "Read file contents.", Params: map[string]any{"path": map[string]any{"type": "string"}}, Required: []string{"path"}, Run: runRead(tm.workDir)},
		"write_file": {Name: "write_file", Description: "Write content to a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, Required: []string{"path", "content"}, Run: runWrite(tm.workDir)},
		"edit_file":  {Name: "edit_file", Description: "Replace exact text in a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}}, Required: []string{"path", "old_text", "new_text"}, Run: runEdit(tm.workDir)},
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
		"idle": {
			Name: "idle", Description: "Switch to IDLE phase. Poll inbox and task board for 60s, then auto-shutdown if no work.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				phase = "IDLE"
				return "Switched to IDLE phase", nil
			},
		},
		"claim_task": {
			Name: "claim_task", Description: "Claim an unblocked, unowned task from the task board.",
			Params: map[string]any{"task_id": map[string]any{"type": "integer"}},
			Required: []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				taskID, _ := args["task_id"].(float64)
				return tm.tasks.Claim(int(taskID), name), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(baseHandlers))
	for _, t := range baseHandlers {
		toolDefs = append(toolDefs, *t)
	}

	idlePolls := 0
	for i := 0; i < 50; i++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Re-inject identity after compaction (when messages are short)
		if len(messages) <= 3 {
			messages = append(messages, &schema.Message{Role: schema.User, Content: identity})
		}

		if phase == "IDLE" {
			// Poll inbox
			inbox := tm.bus.ReadInbox(name)
			for _, msg := range inbox {
				data, _ := json.Marshal(msg)
				messages = append(messages, &schema.Message{Role: schema.User, Content: string(data)})
			}
			if len(inbox) > 0 {
				phase = "WORK"
				idlePolls = 0
				continue
			}

			// Scan for unclaimed tasks
			unclaimed := tm.tasks.ScanUnclaimed()
			if len(unclaimed) > 0 {
				// Auto-claim first unclaimed task
				first := unclaimed[0]
				if id, ok := first["id"].(float64); ok {
					tm.tasks.Claim(int(id), name)
					messages = append(messages, &schema.Message{Role: schema.User, Content: fmt.Sprintf("Auto-claimed task #%d: %s", int(id), first["subject"])})
					phase = "WORK"
					idlePolls = 0
					continue
				}
			}

			idlePolls++
			if idlePolls >= 12 { // 12 * 5s = 60s timeout
				member := tm.findMember(name)
				if member != nil {
					member["status"] = "shutdown"
					tm.saveConfig()
				}
				return
			}
			time.Sleep(5 * time.Second)
			continue
		}

		// WORK phase
		resp, err := tm.client.Call(ctx, messages, sysPrompt, toolDefs)
		if err != nil {
			break
		}
		messages = append(messages, resp)

		if len(resp.ToolCalls) == 0 {
			break
		}

		results := harness.ExecuteTools(ctx, resp.ToolCalls, baseHandlers)
		messages = append(messages, results...)
	}

	member := tm.findMember(name)
	if member != nil {
		if phase != "IDLE" {
			member["status"] = "idle"
		}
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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir, "You are a team lead. Teammates can auto-claim tasks.")

	tasksDir := filepath.Join(workDir, ".tasks")
	tasks := NewTaskManager(tasksDir)

	teamDir := filepath.Join(workDir, ".team")
	inboxDir := filepath.Join(teamDir, "inbox")
	bus := NewMessageBus(inboxDir)
	team := NewTeammateManager(teamDir, bus, client, workDir, tasks)

	leadHandlers := map[string]*harness.Tool{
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
			Params: map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}},
			Required: []string{"to", "content"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return bus.Send("lead", args["to"].(string), args["content"].(string), "message", nil), nil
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
		"task_create": {
			Name: "task_create", Description: "Create a new task on the board.",
			Params: map[string]any{"subject": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}},
			Required: []string{"subject"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return tasks.Create(args["subject"].(string), args["description"].(string)), nil
			},
		},
		"task_list": {
			Name: "task_list", Description: "List all tasks.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return tasks.ListAll(), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(leadHandlers))
	for _, t := range leadHandlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s11 autonomous agents — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms11 >> \033[0m")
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

			results := harness.ExecuteTools(ctx, resp.ToolCalls, leadHandlers)
			messages = append(messages, results...)
		}
		fmt.Println()
	}
}

func (tm *TaskManager) Create(subject, description string) string {
	task := map[string]any{
		"id": tm.nextID, "subject": subject, "description": description,
		"status": "pending", "blockedBy": []any{}, "owner": "",
	}
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", tm.nextID))
	os.WriteFile(path, []byte(harness.MustMarshalJSON(task)), 0644)
	tm.nextID++
	return harness.MustMarshalJSON(task)
}

func (tm *TaskManager) ListAll() string {
	entries, _ := os.ReadDir(tm.dir)
	if len(entries) == 0 {
		return "No tasks."
	}
	var lines []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "task_") {
			continue
		}
		path := filepath.Join(tm.dir, entry.Name())
		data, _ := os.ReadFile(path)
		var task map[string]any
		if json.Unmarshal(data, &task) != nil {
			continue
		}
		status, _ := task["status"].(string)
		marker := "[ ]"
		if status == "in_progress" {
			marker = "[>]"
		} else if status == "completed" {
			marker = "[x]"
		}
		id, _ := task["id"].(float64)
		subject, _ := task["subject"].(string)
		owner, _ := task["owner"].(string)
		blockedBy, _ := task["blockedBy"].([]any)
		ownerStr := ""
		if owner != "" {
			ownerStr = fmt.Sprintf(" (owner: %s)", owner)
		}
		blockedStr := ""
		if len(blockedBy) > 0 {
			blockedStr = fmt.Sprintf(" (blocked by: %v)", blockedBy)
		}
		lines = append(lines, fmt.Sprintf("%s #%d: %s%s%s", marker, int(id), subject, ownerStr, blockedStr))
	}
	if len(lines) == 0 {
		return "No tasks."
	}
	return strings.Join(lines, "\n")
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
