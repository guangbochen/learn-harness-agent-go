// s07_task_system.go - Tasks
//
// Break big goals into small tasks, order them, persist to disk.
//
//     .tasks/
//       task_1.json  {"id":1, "subject":"...", "status":"completed", ...}
//       task_2.json  {"id":2, "blockedBy":[1], "status":"pending", ...}
//
// Key insight: "State that survives compression — because it's outside the conversation."

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

// Task represents a persistable unit of work.
type Task struct {
	ID          int    `json:"id"`
	Subject     string `json:"subject"`
	Description string `json:"description"`
	Status      string `json:"status"` // pending, in_progress, completed
	BlockedBy   []int  `json:"blockedBy"`
	Owner       string `json:"owner"`
}

// TaskManager provides CRUD + dependency graph, persisted as JSON files.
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
	task := &Task{
		ID:          tm.nextID,
		Subject:     subject,
		Description: description,
		Status:      "pending",
		BlockedBy:   []int{},
		Owner:       "",
	}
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

	// Sort by ID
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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir, "Use task tools to plan and track work.")

	tasksDir := filepath.Join(workDir, ".tasks")
	tm := NewTaskManager(tasksDir)

	handlers := map[string]*harness.Tool{
		"bash": {
			Name:        "bash",
			Description: "Run a shell command.",
			Params:      map[string]any{"command": map[string]any{"type": "string"}},
			Required:    []string{"command"},
			Run:         runBash(workDir),
		},
		"read_file": {
			Name:        "read_file",
			Description: "Read file contents.",
			Params:      map[string]any{"path": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}},
			Required:    []string{"path"},
			Run:         runRead(workDir),
		},
		"write_file": {
			Name:        "write_file",
			Description: "Write content to a file.",
			Params:      map[string]any{"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}},
			Required:    []string{"path", "content"},
			Run:         runWrite(workDir),
		},
		"edit_file": {
			Name:        "edit_file",
			Description: "Replace exact text in a file.",
			Params:      map[string]any{"path": map[string]any{"type": "string"}, "old_text": map[string]any{"type": "string"}, "new_text": map[string]any{"type": "string"}},
			Required:    []string{"path", "old_text", "new_text"},
			Run:         runEdit(workDir),
		},
		"task_create": {
			Name:        "task_create",
			Description: "Create a new task.",
			Params: map[string]any{
				"subject":     map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
			},
			Required: []string{"subject"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				subject, _ := args["subject"].(string)
				desc, _ := args["description"].(string)
				return tm.Create(subject, desc), nil
			},
		},
		"task_update": {
			Name:        "task_update",
			Description: "Update a task's status or dependencies.",
			Params: map[string]any{
				"task_id":           map[string]any{"type": "integer"},
				"status":            map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
				"addBlockedBy":      map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
				"removeBlockedBy":   map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
			},
			Required: []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				taskID, _ := args["task_id"].(float64)
				status, _ := args["status"].(string)
				var addBlocked, removeBlocked []float64
				if v, ok := args["addBlockedBy"].([]any); ok {
					for _, id := range v {
						if f, ok := id.(float64); ok {
							addBlocked = append(addBlocked, f)
						}
					}
				}
				if v, ok := args["removeBlockedBy"].([]any); ok {
					for _, id := range v {
						if f, ok := id.(float64); ok {
							removeBlocked = append(removeBlocked, f)
						}
					}
				}
				return tm.Update(int(taskID), status, addBlocked, removeBlocked), nil
			},
		},
		"task_list": {
			Name:        "task_list",
			Description: "List all tasks with status summary.",
			Params:      map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return tm.ListAll(), nil
			},
		},
		"task_get": {
			Name:        "task_get",
			Description: "Get full details of a task by ID.",
			Params:      map[string]any{"task_id": map[string]any{"type": "integer"}},
			Required:    []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				taskID, _ := args["task_id"].(float64)
				return tm.Get(int(taskID)), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s07 task system — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms07 >> \033[0m")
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
