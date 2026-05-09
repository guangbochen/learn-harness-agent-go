// s03_todo_write.go - TodoWrite
//
// An agent without a plan drifts. Structured todo state + nag injection
// keeps the agent focused on sequential progress.
//
//     TodoManager: in-memory list, max 20 items, max 1 in_progress
//     Nag: injected into messages if 3+ rounds without todo update

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

// TodoItem represents a single todo entry.
type TodoItem struct {
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Status string `json:"status"` // pending, in_progress, completed
}

// TodoManager tracks the agent's plan.
type TodoManager struct {
	items           []TodoItem
	roundsSinceTodo int
}

func NewTodoManager() *TodoManager {
	return &TodoManager{items: make([]TodoItem, 0)}
}

func (tm *TodoManager) Update(updates []TodoItem) string {
	// Validate: max 20 items, max 1 in_progress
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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir, "Use the todo tool to plan and track your work.")

	todos := NewTodoManager()

	handlers := map[string]*harness.Tool{
		"bash": {
			Name:        "bash",
			Description: "Run a shell command.",
			Params: map[string]any{
				"command": map[string]any{"type": "string"},
			},
			Required: []string{"command"},
			Run:      runBash(workDir),
		},
		"read_file": {
			Name:        "read_file",
			Description: "Read file contents.",
			Params: map[string]any{
				"path":  map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer"},
			},
			Required: []string{"path"},
			Run:      runRead(workDir),
		},
		"write_file": {
			Name:        "write_file",
			Description: "Write content to a file.",
			Params: map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			},
			Required: []string{"path", "content"},
			Run:      runWrite(workDir),
		},
		"edit_file": {
			Name:        "edit_file",
			Description: "Replace exact text in a file.",
			Params: map[string]any{
				"path":     map[string]any{"type": "string"},
				"old_text": map[string]any{"type": "string"},
				"new_text": map[string]any{"type": "string"},
			},
			Required: []string{"path", "old_text", "new_text"},
			Run:      runEdit(workDir),
		},
		"todo": {
			Name:        "todo",
			Description: "Update the todo list. Pass the full list; each item needs id, text, status.",
			Params: map[string]any{
				"items": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":     map[string]any{"type": "integer"},
							"text":   map[string]any{"type": "string"},
							"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
						},
					},
				},
			},
			Required: []string{"items"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				rawItems, _ := args["items"].([]any)
				items := make([]TodoItem, 0, len(rawItems))
				for _, ri := range rawItems {
					m, ok := ri.(map[string]any)
					if !ok {
						continue
					}
					id, _ := m["id"].(float64)
					text, _ := m["text"].(string)
					status, _ := m["status"].(string)
					items = append(items, TodoItem{ID: int(id), Text: text, Status: status})
				}
				return todos.Update(items), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s03 todo write — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms03 >> \033[0m")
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
			// Inject nag before LLM call
			if nag := todos.Nag(); nag != "" {
				messages = append(messages, &schema.Message{Role: schema.User, Content: nag})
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
