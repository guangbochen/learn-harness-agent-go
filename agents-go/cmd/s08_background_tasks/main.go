// s08_background_tasks.go - Background Tasks
//
// Run slow operations in the background; the agent keeps thinking.
//
//     Goroutine runs command -> sends result to channel
//     Main loop drains channel before each LLM call
//     Results injected as <background-results>
//
// Key insight: "The loop stays single-threaded; only subprocess I/O is parallel."

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

// BackgroundTask tracks an async command execution.
type BackgroundTask struct {
	ID     string
	Status string
	Output string
}

// BackgroundManager runs commands in goroutines and collects results.
type BackgroundManager struct {
	tasks      map[string]*BackgroundTask
	mu         sync.Mutex
	resultsCh  chan *BackgroundTask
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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir)

	bg := NewBackgroundManager()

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
		"background_run": {
			Name:        "background_run",
			Description: "Run a shell command in the background. Returns a task ID.",
			Params:      map[string]any{"command": map[string]any{"type": "string"}},
			Required:    []string{"command"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				cmd, _ := args["command"].(string)
				return bg.Run(cmd), nil
			},
		},
		"check_background": {
			Name:        "check_background",
			Description: "Check the status of a background task by ID.",
			Params:      map[string]any{"task_id": map[string]any{"type": "string"}},
			Required:    []string{"task_id"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				id, _ := args["task_id"].(string)
				return bg.Check(id), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s08 background tasks — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms08 >> \033[0m")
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
			// Drain background notifications before LLM call
			if notifications := bg.DrainNotifications(); notifications != "" {
				messages = append(messages, &schema.Message{Role: schema.User, Content: notifications})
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
