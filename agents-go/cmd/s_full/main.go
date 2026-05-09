// s_full.go - Capstone: All Harness Mechanisms Combined
//
// This combines s01-s11 into one agent:
//   - Base tools (bash, read, write, edit)
//   - TodoManager with nag
//   - Subagent spawning
//   - Skill loading (two-layer)
//   - Context compaction (3-layer)
//   - File-based task system with deps
//   - Background tasks with notification drain
//   - Agent teams with JSONL mailboxes
//   - Shutdown + plan approval protocols
//   - Idle cycle, auto-claim, identity re-injection
//
// Excludes s12 (worktree isolation) — taught separately.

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
	"gopkg.in/yaml.v3"
)

// ============================================================================
// TodoManager (s03)
// ============================================================================

type TodoItem struct {
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"`
}

type TodoManager struct {
	items           []TodoItem
	roundsSinceTodo int
}

func NewTodoManager() *TodoManager { return &TodoManager{items: make([]TodoItem, 0)} }

func (tm *TodoManager) Update(updates []TodoItem) string {
	inProgressCount := 0
	for _, item := range updates {
		if item.Status == "in_progress" {
			inProgressCount++
		}
	}
	if inProgressCount > 1 {
		return "Error: Only one task can be in_progress at a time"
	}
	if len(updates) > 20 {
		return "Error: Max 20 todo items"
	}
	tm.items = updates
	tm.roundsSinceTodo = 0
	return tm.Render()
}

func (tm *TodoManager) Render() string {
	if len(tm.items) == 0 {
		return "No todos."
	}
	lines := []string{"Todos:"}
	for _, t := range tm.items {
		marker := "[ ]"
		if t.Status == "in_progress" {
			marker = "[>]"
		} else if t.Status == "completed" {
			marker = "[x]"
		}
		lines = append(lines, fmt.Sprintf("  %s #%d: %s", marker, t.ID, t.Text))
	}
	return strings.Join(lines, "\n")
}

func (tm *TodoManager) Nag() string {
	tm.roundsSinceTodo++
	if tm.roundsSinceTodo >= 3 {
		return "<reminder>Update your todos.</reminder>"
	}
	return ""
}

// ============================================================================
// SkillLoader (s05)
// ============================================================================

type SkillLoader struct {
	descriptions map[string]string
	contents     map[string]string
}

type SkillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

func NewSkillLoader(skillsDir string) (*SkillLoader, error) {
	sl := &SkillLoader{descriptions: make(map[string]string), contents: make(map[string]string)}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return sl, nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillFile := filepath.Join(skillsDir, entry.Name(), "SKILL.md")
		data, err := os.ReadFile(skillFile)
		if err != nil {
			continue
		}
		content := string(data)
		var fm SkillFrontmatter
		if strings.HasPrefix(content, "---") {
			end := strings.Index(content[3:], "---")
			if end != -1 {
				yaml.Unmarshal([]byte(content[3:end+3]), &fm)
				content = content[end+6:]
			}
		}
		name := fm.Name
		if name == "" {
			name = entry.Name()
		}
		desc := fm.Description
		if desc == "" {
			desc = name + " skill"
		}
		sl.descriptions[name] = desc
		sl.contents[name] = content
	}
	return sl, nil
}

func (sl *SkillLoader) GetDescriptions() string {
	if len(sl.descriptions) == 0 {
		return "No skills loaded."
	}
	lines := []string{"Available skills:"}
	for name, desc := range sl.descriptions {
		lines = append(lines, fmt.Sprintf("  - %s: %s", name, desc))
	}
	return strings.Join(lines, "\n")
}

func (sl *SkillLoader) GetContent(name string) (string, bool) {
	c, ok := sl.contents[name]
	return c, ok
}

// ============================================================================
// Context Compaction (s06)
// ============================================================================

const tokenThreshold = 50000

func microCompact(messages []*schema.Message) {
	toolCount := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == schema.Tool {
			toolCount++
			if toolCount > 3 {
				messages[i].Content = "[previous tool result omitted]"
			}
		}
	}
}

func estimateTokens(messages []*schema.Message) int {
	total := 0
	for _, m := range messages {
		total += len(m.Content)
		for _, tc := range m.ToolCalls {
			total += len(tc.Function.Arguments)
		}
	}
	return total / 4
}

func autoCompact(ctx context.Context, client *harness.Client, workDir string, messages []*schema.Message, transcriptsDir string) []*schema.Message {
	transcriptPath := filepath.Join(transcriptsDir, fmt.Sprintf("transcript_%d.json", time.Now().Unix()))
	transcriptData := harness.MustMarshalJSON(messages)
	os.WriteFile(transcriptPath, []byte(transcriptData), 0644)

	summaryMessages := []*schema.Message{
		{Role: schema.User, Content: "Please summarize the following conversation concisely:\n\n" + transcriptData},
	}
	resp, err := client.Call(ctx, summaryMessages, harness.BuildSystemPrompt(workDir), nil)
	if err != nil {
		return messages
	}
	summary := resp.Content
	if summary == "" {
		summary = "[conversation summarized]"
	}
	return []*schema.Message{
		{Role: schema.User, Content: fmt.Sprintf("<summary>Previous conversation (saved to %s): %s</summary>", transcriptPath, summary)},
	}
}

// ============================================================================
// Task System (s07)
// ============================================================================

type Task struct {
	ID          int    `json:"id"`
	Subject     string `json:"subject"`
	Description string `json:"description"`
	Status      string `json:"status"`
	BlockedBy   []int  `json:"blockedBy"`
	Owner       string `json:"owner"`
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

func (tm *TaskManager) load(taskID int) (*Task, error) {
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", taskID))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("task %d not found", taskID)
	}
	var task Task
	if err := harness.UnmarshalJSON(data, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func (tm *TaskManager) save(task *Task) error {
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", task.ID))
	return os.WriteFile(path, []byte(harness.MustMarshalJSON(task)), 0644)
}

func (tm *TaskManager) Create(subject, description string) string {
	task := &Task{ID: tm.nextID, Subject: subject, Description: description, Status: "pending", BlockedBy: []int{}, Owner: ""}
	tm.save(task)
	tm.nextID++
	return harness.MustMarshalJSON(task)
}

func (tm *TaskManager) Get(taskID int) string {
	task, err := tm.load(taskID)
	if err != nil {
		return err.Error()
	}
	return harness.MustMarshalJSON(task)
}

func (tm *TaskManager) Update(taskID int, status string, addBlockedBy, removeBlockedBy []float64) string {
	task, err := tm.load(taskID)
	if err != nil {
		return err.Error()
	}
	if status != "" {
		if status != "pending" && status != "in_progress" && status != "completed" {
			return fmt.Sprintf("Invalid status: %s", status)
		}
		task.Status = status
		if status == "completed" {
			tm.clearDependency(taskID)
		}
	}
	for _, id := range addBlockedBy {
		task.BlockedBy = append(task.BlockedBy, int(id))
	}
	if len(removeBlockedBy) > 0 {
		removeSet := make(map[int]bool)
		for _, id := range removeBlockedBy {
			removeSet[int(id)] = true
		}
		filtered := make([]int, 0, len(task.BlockedBy))
		for _, id := range task.BlockedBy {
			if !removeSet[id] {
				filtered = append(filtered, id)
			}
		}
		task.BlockedBy = filtered
	}
	tm.save(task)
	return harness.MustMarshalJSON(task)
}

func (tm *TaskManager) clearDependency(completedID int) {
	entries, _ := os.ReadDir(tm.dir)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "task_") {
			continue
		}
		path := filepath.Join(tm.dir, entry.Name())
		data, _ := os.ReadFile(path)
		var task Task
		if err := harness.UnmarshalJSON(data, &task); err != nil {
			continue
		}
		for i, id := range task.BlockedBy {
			if id == completedID {
				task.BlockedBy = append(task.BlockedBy[:i], task.BlockedBy[i+1:]...)
				tm.save(&task)
				break
			}
		}
	}
}

func (tm *TaskManager) ListAll() string {
	entries, _ := os.ReadDir(tm.dir)
	if len(entries) == 0 {
		return "No tasks."
	}
	var tasks []*Task
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "task_") {
			continue
		}
		path := filepath.Join(tm.dir, entry.Name())
		data, _ := os.ReadFile(path)
		var task Task
		if err := harness.UnmarshalJSON(data, &task); err != nil {
			continue
		}
		tasks = append(tasks, &task)
	}
	for i := 0; i < len(tasks); i++ {
		for j := i + 1; j < len(tasks); j++ {
			if tasks[i].ID > tasks[j].ID {
				tasks[i], tasks[j] = tasks[j], tasks[i]
			}
		}
	}
	lines := []string{}
	for _, t := range tasks {
		marker := "[ ]"
		if t.Status == "in_progress" {
			marker = "[>]"
		} else if t.Status == "completed" {
			marker = "[x]"
		}
		blocked := ""
		if len(t.BlockedBy) > 0 {
			blocked = fmt.Sprintf(" (blocked by: %v)", t.BlockedBy)
		}
		lines = append(lines, fmt.Sprintf("%s #%d: %s%s", marker, t.ID, t.Subject, blocked))
	}
	return strings.Join(lines, "\n")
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

// ============================================================================
// Background Tasks (s08)
// ============================================================================

type BackgroundTask struct {
	ID     string
	Status string
	Output string
}

type BackgroundManager struct {
	tasks     map[string]*BackgroundTask
	mu        sync.Mutex
	resultsCh chan *BackgroundTask
}

func NewBackgroundManager() *BackgroundManager {
	return &BackgroundManager{
		tasks:     make(map[string]*BackgroundTask),
		resultsCh: make(chan *BackgroundTask, 100),
	}
}

func (bm *BackgroundManager) Run(command string) string {
	id := fmt.Sprintf("bg_%d", len(bm.tasks)+1)
	task := &BackgroundTask{ID: id, Status: "running"}
	bm.mu.Lock()
	bm.tasks[id] = task
	bm.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", command)
		out, err := cmd.CombinedOutput()
		result := strings.TrimSpace(string(out))
		if err != nil {
			if ctx.Err() != nil {
				result = "Error: Timeout (300s)"
			} else {
				result = string(out)
			}
		}
		if result == "" {
			result = "(no output)"
		}
		task.Status = "completed"
		task.Output = harness.Truncate(result, 50000)
		bm.resultsCh <- task
	}()

	return fmt.Sprintf("Background task %s started: %s", id, command)
}

func (bm *BackgroundManager) Check(taskID string) string {
	bm.mu.Lock()
	task, ok := bm.tasks[taskID]
	bm.mu.Unlock()
	if !ok {
		return fmt.Sprintf("Error: Task %s not found", taskID)
	}
	return harness.MustMarshalJSON(task)
}

func (bm *BackgroundManager) DrainNotifications() string {
	var results []string
	for {
		select {
		case task := <-bm.resultsCh:
			results = append(results, fmt.Sprintf("[%s] %s: %s", task.ID, task.Status, task.Output))
		default:
			goto done
		}
	}
done:
	if len(results) == 0 {
		return ""
	}
	return fmt.Sprintf("<background-results>\n%s\n</background-results>", strings.Join(results, "\n"))
}

// ============================================================================
// Agent Teams (s09-s11)
// ============================================================================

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
	tasks            *TaskManager
	shutdownRequests map[string]map[string]any
	planRequests     map[string]map[string]any
	reqMu            sync.Mutex
}

func NewTeammateManager(dir string, bus *MessageBus, client *harness.Client, workDir string, tasks *TaskManager) *TeammateManager {
	os.MkdirAll(dir, 0755)
	tm := &TeammateManager{
		dir: dir, configPath: filepath.Join(dir, "config.json"),
		config: map[string]any{"team_name": "default", "members": []any{}},
		threads: make(map[string]context.CancelFunc), bus: bus, client: client, workDir: workDir,
		tasks: tasks,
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
	identity := fmt.Sprintf("You are '%s', role: %s, at %s.", name, role, tm.workDir)
	sysPrompt := identity + " Use send_message to communicate. Use idle when waiting. Use claim_task to claim unblocked work."
	messages := []*schema.Message{{Role: schema.User, Content: prompt}}
	phase := "WORK"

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
			Name: "idle", Description: "Switch to IDLE phase.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				phase = "IDLE"
				return "Switched to IDLE phase", nil
			},
		},
		"claim_task": {
			Name: "claim_task", Description: "Claim an unblocked task from the board.",
			Params: map[string]any{"task_id": map[string]any{"type": "integer"}},
			Required: []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				taskID, _ := args["task_id"].(float64)
				return tm.tasks.Claim(int(taskID), name), nil
			},
		},
		"shutdown_response": {
			Name: "shutdown_response", Description: "Respond to a shutdown request.",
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
				tm.bus.Send(name, "lead", plan, "plan_approval_response", map[string]any{"request_id": reqID})
				return fmt.Sprintf("Plan submitted: %s", reqID), nil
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

		if len(messages) <= 3 {
			messages = append(messages, &schema.Message{Role: schema.User, Content: identity})
		}

		if phase == "IDLE" {
			inbox := tm.bus.ReadInbox(name)
			for _, msg := range inbox {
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
			if len(inbox) > 0 {
				phase = "WORK"
				idlePolls = 0
				continue
			}

			unclaimed := tm.tasks.ScanUnclaimed()
			if len(unclaimed) > 0 {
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
			if idlePolls >= 12 {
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

// ============================================================================
// Subagent (s04)
// ============================================================================

func runSubagent(ctx context.Context, client *harness.Client, workDir string, toolDefs []harness.Tool, handlers map[string]*harness.Tool, prompt string) string {
	subSystem := harness.BuildSystemPrompt(workDir, "Complete the given task, then summarize your findings.")
	subMessages := []*schema.Message{{Role: schema.User, Content: prompt}}
	for i := 0; i < 30; i++ {
		resp, err := client.Call(ctx, subMessages, subSystem, toolDefs)
		if err != nil {
			return fmt.Sprintf("(subagent error: %v)", err)
		}
		subMessages = append(subMessages, resp)
		if len(resp.ToolCalls) == 0 {
			return resp.Content
		}
		results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
		subMessages = append(subMessages, results...)
	}
	return "(subagent hit 30-turn safety limit)"
}

// ============================================================================
// Main
// ============================================================================

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()

	skillsDir := filepath.Join(workDir, "..", "..", "skills")
	skillLoader, _ := NewSkillLoader(skillsDir)

	transcriptsDir := filepath.Join(workDir, ".transcripts")
	os.MkdirAll(transcriptsDir, 0755)

	tasksDir := filepath.Join(workDir, ".tasks")
	tasks := NewTaskManager(tasksDir)

	bg := NewBackgroundManager()

	teamDir := filepath.Join(workDir, ".team")
	inboxDir := filepath.Join(teamDir, "inbox")
	bus := NewMessageBus(inboxDir)
	team := NewTeammateManager(teamDir, bus, client, workDir, tasks)

	// Base tools shared by parent and child
	baseHandlers := map[string]*harness.Tool{
		"bash":       {Name: "bash", Description: "Run a shell command.", Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"}, Run: runBash(workDir)},
		"read_file":  {Name: "read_file", Description: "Read file contents.", Params: map[string]any{"path": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}}, Required: []string{"path"}, Run: runRead(workDir)},
		"write_file": {Name: "write_file", Description: "Write content to a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, Required: []string{"path", "content"}, Run: runWrite(workDir)},
		"edit_file":  {Name: "edit_file", Description: "Replace exact text in a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}}, Required: []string{"path", "old_text", "new_text"}, Run: runEdit(workDir)},
	}

	childToolDefs := make([]harness.Tool, 0, len(baseHandlers))
	for _, t := range baseHandlers {
		childToolDefs = append(childToolDefs, *t)
	}

	parentHandlers := make(map[string]*harness.Tool, len(baseHandlers)+20)
	for k, v := range baseHandlers {
		parentHandlers[k] = v
	}

	todos := NewTodoManager()

	// Add all capstone tools
	parentHandlers["todo"] = &harness.Tool{
		Name: "todo", Description: "Update the todo list.",
		Params: map[string]any{
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
				"id": map[string]any{"type": "integer"}, "text": map[string]any{"type": "string"},
				"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
			}}},
		},
		Required: []string{"items"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			rawItems, _ := args["items"].([]any)
			items := make([]TodoItem, 0, len(rawItems))
			for _, ri := range rawItems {
				m, ok := ri.(map[string]any)
				if !ok { continue }
				id, _ := m["id"].(float64)
				text, _ := m["text"].(string)
				status, _ := m["status"].(string)
				items = append(items, TodoItem{ID: int(id), Text: text, Status: status})
			}
			return todos.Update(items), nil
		},
	}

	parentHandlers["task"] = &harness.Tool{
		Name: "task", Description: "Spawn a subagent with fresh context.",
		Params: map[string]any{"prompt": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}},
		Required: []string{"prompt"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return runSubagent(ctx, client, workDir, childToolDefs, baseHandlers, args["prompt"].(string)), nil
		},
	}

	parentHandlers["load_skill"] = &harness.Tool{
		Name: "load_skill", Description: "Load a skill by name.",
		Params: map[string]any{"name": map[string]any{"type": "string"}},
		Required: []string{"name"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			name, _ := args["name"].(string)
			content, ok := skillLoader.GetContent(name)
			if !ok { return fmt.Sprintf("Error: Skill '%s' not found", name), nil }
			return fmt.Sprintf("<skill name=\"%s\">\n%s\n</skill>", name, content), nil
		},
	}

	parentHandlers["compact"] = &harness.Tool{
		Name: "compact", Description: "Trigger context compaction.",
		Params: map[string]any{},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return "Compaction triggered.", nil
		},
	}

	parentHandlers["task_create"] = &harness.Tool{
		Name: "task_create", Description: "Create a new task.",
		Params: map[string]any{"subject": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}},
		Required: []string{"subject"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return tasks.Create(args["subject"].(string), args["description"].(string)), nil
		},
	}

	parentHandlers["task_update"] = &harness.Tool{
		Name: "task_update", Description: "Update a task.",
		Params: map[string]any{"task_id": map[string]any{"type": "integer"}, "status": map[string]any{"type": "string"}, "addBlockedBy": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, "removeBlockedBy": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}},
		Required: []string{"task_id"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			taskID, _ := args["task_id"].(float64)
			status, _ := args["status"].(string)
			var addBlocked, removeBlocked []float64
			if v, ok := args["addBlockedBy"].([]any); ok {
				for _, id := range v { if f, ok := id.(float64); ok { addBlocked = append(addBlocked, f) } }
			}
			if v, ok := args["removeBlockedBy"].([]any); ok {
				for _, id := range v { if f, ok := id.(float64); ok { removeBlocked = append(removeBlocked, f) } }
			}
			return tasks.Update(int(taskID), status, addBlocked, removeBlocked), nil
		},
	}

	parentHandlers["task_list"] = &harness.Tool{
		Name: "task_list", Description: "List all tasks.", Params: map[string]any{},
		Run: func(ctx context.Context, args map[string]any) (string, error) { return tasks.ListAll(), nil },
	}

	parentHandlers["task_get"] = &harness.Tool{
		Name: "task_get", Description: "Get task by ID.",
		Params: map[string]any{"task_id": map[string]any{"type": "integer"}}, Required: []string{"task_id"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			id, _ := args["task_id"].(float64)
			return tasks.Get(int(id)), nil
		},
	}

	parentHandlers["background_run"] = &harness.Tool{
		Name: "background_run", Description: "Run command in background.",
		Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return bg.Run(args["command"].(string)), nil
		},
	}

	parentHandlers["check_background"] = &harness.Tool{
		Name: "check_background", Description: "Check background task.",
		Params: map[string]any{"task_id": map[string]any{"type": "string"}}, Required: []string{"task_id"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return bg.Check(args["task_id"].(string)), nil
		},
	}

	parentHandlers["spawn_teammate"] = &harness.Tool{
		Name: "spawn_teammate", Description: "Spawn a teammate.",
		Params: map[string]any{"name": map[string]any{"type": "string"}, "role": map[string]any{"type": "string"}, "prompt": map[string]any{"type": "string"}},
		Required: []string{"name", "role", "prompt"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return team.Spawn(args["name"].(string), args["role"].(string), args["prompt"].(string)), nil
		},
	}

	parentHandlers["list_teammates"] = &harness.Tool{
		Name: "list_teammates", Description: "List teammates.", Params: map[string]any{},
		Run: func(ctx context.Context, args map[string]any) (string, error) { return team.ListAll(), nil },
	}

	parentHandlers["send_message"] = &harness.Tool{
		Name: "send_message", Description: "Send message to teammate.",
		Params: map[string]any{"to": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "msg_type": map[string]any{"type": "string"}},
		Required: []string{"to", "content"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			to, _ := args["to"].(string); content, _ := args["content"].(string); msgType, _ := args["msg_type"].(string)
			if msgType == "" { msgType = "message" }
			return bus.Send("lead", to, content, msgType, nil), nil
		},
	}

	parentHandlers["read_inbox"] = &harness.Tool{
		Name: "read_inbox", Description: "Read lead inbox.", Params: map[string]any{},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			msgs := bus.ReadInbox("lead")
			return harness.MustMarshalJSON(msgs), nil
		},
	}

	parentHandlers["broadcast"] = &harness.Tool{
		Name: "broadcast", Description: "Broadcast to all.",
		Params: map[string]any{"content": map[string]any{"type": "string"}}, Required: []string{"content"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return bus.Broadcast("lead", args["content"].(string), team.MemberNames()), nil
		},
	}

	parentHandlers["shutdown_request"] = &harness.Tool{
		Name: "shutdown_request", Description: "Request teammate shutdown.",
		Params: map[string]any{"name": map[string]any{"type": "string"}}, Required: []string{"name"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return team.ShutdownRequest(args["name"].(string)), nil
		},
	}

	parentHandlers["plan_approval"] = &harness.Tool{
		Name: "plan_approval", Description: "Approve/reject plan.",
		Params: map[string]any{"request_id": map[string]any{"type": "string"}, "decision": map[string]any{"type": "string", "enum": []string{"approve", "reject"}}},
		Required: []string{"request_id", "decision"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			return team.PlanApprovalResponse(args["request_id"].(string), args["decision"].(string)), nil
		},
	}

	parentToolDefs := make([]harness.Tool, 0, len(parentHandlers))
	for _, t := range parentHandlers {
		parentToolDefs = append(parentToolDefs, *t)
	}

	system := harness.BuildSystemPrompt(workDir,
		skillLoader.GetDescriptions(),
		"Use todo to plan, task to delegate, load_skill for knowledge, compact for memory, task_* for persistence, background_run for async, spawn_teammate for teams.",
	)

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s_full capstone — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms_full >> \033[0m")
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
			// Micro-compact
			microCompact(messages)

			// Auto-compact
			if estimateTokens(messages) > tokenThreshold {
				messages = autoCompact(ctx, client, workDir, messages, transcriptsDir)
			}

			// Nag
			if nag := todos.Nag(); nag != "" {
				messages = append(messages, &schema.Message{Role: schema.User, Content: nag})
			}

			// Background notifications
			if notifications := bg.DrainNotifications(); notifications != "" {
				messages = append(messages, &schema.Message{Role: schema.User, Content: notifications})
			}

			// Inbox
			inbox := bus.ReadInbox("lead")
			if len(inbox) > 0 {
				data, _ := json.Marshal(inbox)
				messages = append(messages, &schema.Message{Role: schema.User, Content: fmt.Sprintf("<inbox>%s</inbox>", string(data))})
			}

			resp, err := client.Call(ctx, messages, system, parentToolDefs)
			if err != nil {
				fmt.Println("Error:", err)
				break
			}
			messages = append(messages, resp)

			if len(resp.ToolCalls) == 0 {
				fmt.Println(resp.Content)
				break
			}

			results := harness.ExecuteTools(ctx, resp.ToolCalls, parentHandlers)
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
		lines := strings.Split(string(data), "\n")
		if limit, ok := args["limit"].(float64); ok && int(limit) < len(lines) {
			lines = append(lines[:int(limit)], fmt.Sprintf("... (%d more)", len(lines)-int(limit)))
		}
		return harness.Truncate(strings.Join(lines, "\n"), 50000), nil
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
