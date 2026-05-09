// s06_context_compact.go - Context Compact
//
// Context will fill up; you need a way to make room.
//
//     Layer 1 (micro): Replace old tool_results with placeholders every turn
//     Layer 2 (auto):  At token threshold, summarize and reset
//     Layer 3 (manual): compact tool triggers same logic
//
// Key insight: "Full transcripts persist to disk; active context is volatile."

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
)

const tokenThreshold = 50000 // trigger auto-compaction

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()
	system := harness.BuildSystemPrompt(workDir)

	transcriptsDir := filepath.Join(workDir, ".transcripts")
	os.MkdirAll(transcriptsDir, 0755)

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
		"compact": {
			Name:        "compact",
			Description: "Manually trigger context compaction. Summarizes conversation history and resets.",
			Params:      map[string]any{},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				return "Compaction triggered. Next turn will summarize.", nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s06 context compact — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms06 >> \033[0m")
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
			// Layer 1: Micro-compact — replace old tool results with placeholders
			microCompact(messages)

			// Check token count and auto-compact if needed
			if estimateTokens(messages) > tokenThreshold {
				messages = autoCompact(ctx, client, workDir, system, messages, transcriptsDir)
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

			// Check if compact was called
			for _, tc := range resp.ToolCalls {
				if tc.Function.Name == "compact" {
					messages = autoCompact(ctx, client, workDir, system, messages, transcriptsDir)
					break
				}
			}

			results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
			messages = append(messages, results...)
		}
		fmt.Println()
	}
}

// microCompact replaces old tool_result messages with placeholders, keeping last 3.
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

// estimateTokens uses a simple heuristic: ~4 chars per token.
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

// autoCompact saves transcript, asks LLM to summarize, replaces all messages.
func autoCompact(ctx context.Context, client *harness.Client, workDir, system string, messages []*schema.Message, transcriptsDir string) []*schema.Message {
	// Save full transcript
	transcriptPath := filepath.Join(transcriptsDir, fmt.Sprintf("transcript_%d.json", time.Now().Unix()))
	transcriptData := harness.MustMarshalJSON(messages)
	os.WriteFile(transcriptPath, []byte(transcriptData), 0644)

	// Ask LLM to summarize
	summaryMessages := []*schema.Message{
		{Role: schema.User, Content: "Please summarize the following conversation concisely, preserving key decisions and current state:\n\n" + transcriptData},
	}
	resp, err := client.Call(ctx, summaryMessages, system, nil)
	if err != nil {
		return messages
	}

	summary := resp.Content
	if summary == "" {
		summary = "[conversation summarized]"
	}

	// Reset messages to just the summary
	return []*schema.Message{
		{Role: schema.User, Content: fmt.Sprintf("<summary>Previous conversation (saved to %s): %s</summary>", transcriptPath, summary)},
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
