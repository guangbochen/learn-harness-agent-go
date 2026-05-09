// s12_worktree_isolation.go - Worktree Isolation
//
// Each works in its own directory, no interference.
//
//     Control plane:  .tasks/task_N.json
//     Execution plane: .worktrees/index.json
//
// Key insight: "Split control from execution, bind by task_id."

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
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

type EventBus struct {
	dir string
}

func NewEventBus(dir string) *EventBus {
	os.MkdirAll(dir, 0755)
	return &EventBus{dir: dir}
}

func (eb *EventBus) Log(eventType string, data map[string]any) {
	msg := map[string]any{
		"type":      eventType,
		"timestamp": time.Now().Unix(),
	}
	for k, v := range data {
		msg[k] = v
	}
	line, _ := json.Marshal(msg)
	f, _ := os.OpenFile(filepath.Join(eb.dir, "events.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	f.WriteString(string(line) + "\n")
	f.Close()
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

func (tm *TaskManager) load(taskID int) (map[string]any, error) {
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", taskID))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("task %d not found", taskID)
	}
	var task map[string]any
	json.Unmarshal(data, &task)
	return task, nil
}

func (tm *TaskManager) Create(subject, description string) string {
	task := map[string]any{
		"id": tm.nextID, "subject": subject, "description": description,
		"status": "pending", "blockedBy": []any{}, "owner": "", "worktree": "",
	}
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", tm.nextID))
	os.WriteFile(path, []byte(harness.MustMarshalJSON(task)), 0644)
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

func (tm *TaskManager) Update(taskID int, status string, worktree string) string {
	task, err := tm.load(taskID)
	if err != nil {
		return err.Error()
	}
	if status != "" {
		task["status"] = status
	}
	if worktree != "" {
		task["worktree"] = worktree
		if status == "" {
			task["status"] = "in_progress"
		}
	}
	path := filepath.Join(tm.dir, fmt.Sprintf("task_%d.json", taskID))
	os.WriteFile(path, []byte(harness.MustMarshalJSON(task)), 0644)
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
		wt, _ := task["worktree"].(string)
		wtStr := ""
		if wt != "" {
			wtStr = fmt.Sprintf(" (worktree: %s)", wt)
		}
		lines = append(lines, fmt.Sprintf("%s #%d: %s%s", marker, int(id), subject, wtStr))
	}
	if len(lines) == 0 {
		return "No tasks."
	}
	return strings.Join(lines, "\n")
}

type WorktreeManager struct {
	dir      string
	repoRoot string
	index    map[string]any
	events   *EventBus
}

func NewWorktreeManager(dir, repoRoot string, events *EventBus) *WorktreeManager {
	os.MkdirAll(dir, 0755)
	wm := &WorktreeManager{
		dir:      dir, repoRoot: repoRoot, events: events,
		index:    map[string]any{"worktrees": map[string]any{}},
	}
	indexPath := filepath.Join(dir, "index.json")
	if data, err := os.ReadFile(indexPath); err == nil {
		json.Unmarshal(data, &wm.index)
	}
	return wm
}

func (wm *WorktreeManager) saveIndex() {
	data, _ := json.MarshalIndent(wm.index, "", "  ")
	os.WriteFile(filepath.Join(wm.dir, "index.json"), data, 0644)
}

func (wm *WorktreeManager) Create(name string) string {
	wtPath := filepath.Join(wm.dir, name)
	cmd := exec.Command("git", "worktree", "add", wtPath, "-b", fmt.Sprintf("agent-%s", name))
	cmd.Dir = wm.repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("Error: %v\n%s", err, string(out))
	}
	worktrees, _ := wm.index["worktrees"].(map[string]any)
	worktrees[name] = map[string]any{"path": wtPath, "status": "active", "created": time.Now().Unix()}
	wm.saveIndex()
	wm.events.Log("worktree_created", map[string]any{"name": name, "path": wtPath})
	return fmt.Sprintf("Created worktree '%s' at %s", name, wtPath)
}

func (wm *WorktreeManager) List() string {
	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = wm.repoRoot
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func (wm *WorktreeManager) Status(name string) string {
	worktrees, _ := wm.index["worktrees"].(map[string]any)
	wt, ok := worktrees[name]
	if !ok {
		return fmt.Sprintf("Error: Worktree '%s' not found", name)
	}
	return harness.MustMarshalJSON(wt)
}

func (wm *WorktreeManager) Run(name, command string) string {
	worktrees, _ := wm.index["worktrees"].(map[string]any)
	wt, ok := worktrees[name]
	if !ok {
		return fmt.Sprintf("Error: Worktree '%s' not found", name)
	}
	wtMap, _ := wt.(map[string]any)
	wtPath, _ := wtMap["path"].(string)
	ctx, cancel := context.WithTimeout(context.Background(), 120)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = wtPath
	out, _ := cmd.CombinedOutput()
	result := strings.TrimSpace(string(out))
	if result == "" {
		result = "(no output)"
	}
	wm.events.Log("worktree_command", map[string]any{"name": name, "command": command})
	return result
}

func (wm *WorktreeManager) Remove(name string) string {
	wtPath := filepath.Join(wm.dir, name)
	cmd := exec.Command("git", "worktree", "remove", wtPath)
	cmd.Dir = wm.repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("Error: %v\n%s", err, string(out))
	}
	worktrees, _ := wm.index["worktrees"].(map[string]any)
	delete(worktrees, name)
	wm.saveIndex()
	wm.events.Log("worktree_removed", map[string]any{"name": name})
	return fmt.Sprintf("Removed worktree '%s'", name)
}

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()

	// Detect repo root
	repoRoot := workDir
	for {
		if _, err := os.Stat(filepath.Join(repoRoot, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(repoRoot)
		if parent == repoRoot {
			repoRoot = workDir
			break
		}
		repoRoot = parent
	}

	system := harness.BuildSystemPrompt(workDir, fmt.Sprintf("Repo root: %s. Use worktree tools for isolated execution lanes.", repoRoot))

	tasksDir := filepath.Join(workDir, ".tasks")
	tasks := NewTaskManager(tasksDir)

	worktreesDir := filepath.Join(workDir, ".worktrees")
	events := NewEventBus(worktreesDir)
	wtm := NewWorktreeManager(worktreesDir, repoRoot, events)

	handlers := map[string]*harness.Tool{
		"bash":       {Name: "bash", Description: "Run a shell command.", Params: map[string]any{"command": map[string]any{"type": "string"}}, Required: []string{"command"}, Run: runBash(workDir)},
		"read_file":  {Name: "read_file", Description: "Read file contents.", Params: map[string]any{"path": map[string]any{"type": "string"}}, Required: []string{"path"}, Run: runRead(workDir)},
		"write_file": {Name: "write_file", Description: "Write content to a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}, Required: []string{"path", "content"}, Run: runWrite(workDir)},
		"edit_file":  {Name: "edit_file", Description: "Replace exact text in a file.", Params: map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}}, Required: []string{"path", "old_text", "new_text"}, Run: runEdit(workDir)},
		"task_create": {
			Name: "task_create", Description: "Create a new task.",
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
		"task_get": {
			Name: "task_get", Description: "Get task details by ID.",
			Params: map[string]any{"task_id": map[string]any{"type": "integer"}},
			Required: []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				id, _ := args["task_id"].(float64)
				return tasks.Get(int(id)), nil
			},
		},
		"task_update": {
			Name: "task_update", Description: "Update task status or bind worktree.",
			Params: map[string]any{"task_id": map[string]any{"type": "integer"}, "status": map[string]any{"type": "string"}, "worktree": map[string]any{"type": "string"}},
			Required: []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				id, _ := args["task_id"].(float64)
				status, _ := args["status"].(string)
				worktree, _ := args["worktree"].(string)
				return tasks.Update(int(id), status, worktree), nil
			},
		},
		"worktree_create": {
			Name: "worktree_create", Description: "Create a new git worktree.",
			Params: map[string]any{"name": map[string]any{"type": "string"}},
			Required: []string{"name"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return wtm.Create(args["name"].(string)), nil
			},
		},
		"worktree_list": {
			Name: "worktree_list", Description: "List all worktrees.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return wtm.List(), nil
			},
		},
		"worktree_status": {
			Name: "worktree_status", Description: "Get worktree status.",
			Params: map[string]any{"name": map[string]any{"type": "string"}},
			Required: []string{"name"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return wtm.Status(args["name"].(string)), nil
			},
		},
		"worktree_run": {
			Name: "worktree_run", Description: "Run a command in a worktree.",
			Params: map[string]any{"name": map[string]any{"type": "string"}, "command": map[string]any{"type": "string"}},
			Required: []string{"name", "command"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return wtm.Run(args["name"].(string), args["command"].(string)), nil
			},
		},
		"worktree_remove": {
			Name: "worktree_remove", Description: "Remove a worktree.",
			Params: map[string]any{"name": map[string]any{"type": "string"}},
			Required: []string{"name"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return wtm.Remove(args["name"].(string)), nil
			},
		},
		"worktree_events": {
			Name: "worktree_events", Description: "Read lifecycle events.",
			Params: map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				data, err := os.ReadFile(filepath.Join(worktreesDir, "events.jsonl"))
				if err != nil {
					return "No events.", nil
				}
				return string(data), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s12 worktree isolation — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms12 >> \033[0m")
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
