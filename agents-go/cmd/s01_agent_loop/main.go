// s01_agent_loop.go - The Agent Loop
//
// The entire secret of an AI coding agent in one pattern:
//
//     for {
//         response = LLM(messages, tools)
//         if no tool calls { break }
//         execute tools
//         append results
//     }
//
// This is the core loop: feed tool results back to the model
// until the model decides to stop. Production agents layer
// policy, hooks, and lifecycle controls on top.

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
	system := harness.BuildSystemPrompt(workDir)

	bashTool := &harness.Tool{
		Name:        "bash",
		Description: "Run a shell command.",
		Params: map[string]any{
			"command": map[string]any{"type": "string", "description": "Shell command to run"},
		},
		Required: []string{"command"},
		Run: func(ctx context.Context, args map[string]any) (string, error) {
			cmdStr, _ := args["command"].(string)
			if harness.IsDangerous(cmdStr) {
				return "Error: Dangerous command blocked", nil
			}
			ctx, cancel := context.WithTimeout(ctx, 120)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
			cmd.Dir = workDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				if ctx.Err() != nil {
					return "Error: Timeout (120s)", nil
				}
				return string(out), nil
			}
			result := strings.TrimSpace(string(out))
			if result == "" {
				return "(no output)", nil
			}
			return harness.Truncate(result, 50000), nil
		},
	}

	handlers := map[string]*harness.Tool{"bash": bashTool}
	toolDefs := []harness.Tool{*bashTool}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s01 agent loop — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms01 >> \033[0m")
		if !scanner.Scan() {
			break
		}
		query := strings.TrimSpace(scanner.Text())
		if query == "" || query == "q" || query == "exit" {
			break
		}

		messages := []*schema.Message{
			{Role: schema.User, Content: query},
		}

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

			for _, tc := range resp.ToolCalls {
				fmt.Printf("\033[33m$ %s\033[0m\n", tc.Function.Arguments)
			}

			results := harness.ExecuteTools(ctx, resp.ToolCalls, handlers)
			messages = append(messages, results...)
		}
		fmt.Println()
	}
}
