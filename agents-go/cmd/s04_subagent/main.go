// s04_subagent.go - Subagents
//
// Break big tasks down; each subtask gets a clean context.
//
//     Parent agent                     Subagent
//     +------------------+             +------------------+
//     | messages=[...]   |             | messages=[]      |  <-- fresh
//     |                  |  dispatch   |                  |
//     | tool: task       | ----------> | for tool_calls:  |
//     |   prompt="..."   |            |   call tools     |
//     |                  |  summary    |   append results |
//     |   result = "..." | <--------- | return last text |
//     +------------------+             +------------------+
//
// Key insight: "Process isolation gives context isolation for free."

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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir, "Use the task tool to delegate exploration or subtasks.")

	// Base tools shared by parent and child
	baseHandlers := map[string]*harness.Tool{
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
	}

	// Child gets base tools only (no recursive task spawning)
	childToolDefs := make([]harness.Tool, 0, len(baseHandlers))
	for _, t := range baseHandlers {
		childToolDefs = append(childToolDefs, *t)
	}

	// Parent gets base tools + task dispatcher
	parentHandlers := make(map[string]*harness.Tool, len(baseHandlers)+1)
	for k, v := range baseHandlers {
		parentHandlers[k] = v
	}
	parentHandlers["task"] = &harness.Tool{
		Name:        "task",
		Description: "Spawn a subagent with fresh context. It shares the filesystem but not conversation history.",
		Params: map[string]any{
			"prompt":      map[string]any{"type": "string", "description": "Detailed instructions for the subagent"},
			"description": map[string]any{"type": "string", "description": "Short description of the task"},
		},
		Required: []string{"prompt"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			prompt, _ := args["prompt"].(string)
			return runSubagent(ctx, client, workDir, childToolDefs, baseHandlers, prompt), nil
		},
	}

	parentToolDefs := make([]harness.Tool, 0, len(parentHandlers))
	for _, t := range parentHandlers {
		parentToolDefs = append(parentToolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s04 subagent — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms04 >> \033[0m")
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

// runSubagent creates fresh messages[], runs its own loop, returns only summary text.
func runSubagent(ctx context.Context, client *harness.Client, workDir string, toolDefs []harness.Tool, handlers map[string]*harness.Tool, prompt string) string {
	subSystem := harness.BuildSystemPrompt(workDir, "Complete the given task, then summarize your findings.")
	subMessages := []*schema.Message{{Role: schema.User, Content: prompt}}

	for i := 0; i < 30; i++ { // safety limit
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
