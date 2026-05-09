package harness

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cloudwego/eino/schema"
)

// Tool is a callable tool with schema definition.
type Tool struct {
	Name        string
	Description string
	Params      map[string]any // JSON schema properties for input
	Required    []string       // Required parameter names
	Run         func(ctx context.Context, args map[string]any) (string, error)
}

// ExecuteTools runs each ToolCall against the matching handler in the map.
// It returns a slice of schema.Message with Role Tool, ready to append to conversation history.
func ExecuteTools(ctx context.Context, calls []schema.ToolCall, handlers map[string]*Tool) []*schema.Message {
	results := make([]*schema.Message, 0, len(calls))
	for _, tc := range calls {
		t, ok := handlers[tc.Function.Name]
		var output string
		if !ok {
			output = fmt.Sprintf("Unknown tool: %s", tc.Function.Name)
		} else {
			var args map[string]any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				output = fmt.Sprintf("Error parsing args: %v", err)
			} else {
				out, err := t.Run(ctx, args)
				if err != nil {
					output = fmt.Sprintf("Error: %v", err)
				} else {
					output = out
				}
			}
		}
		results = append(results, &schema.Message{
			Role:       schema.Tool,
			ToolCallID: tc.ID,
			Content:    Truncate(output, 50000),
		})
	}
	return results
}

// BuildSystemPrompt creates the system prompt with optional extra content.
func BuildSystemPrompt(workDir string, extras ...string) string {
	prompt := fmt.Sprintf("You are a coding agent at %s. Use the available tools to solve tasks. Act, don't explain.", workDir)
	for _, e := range extras {
		prompt += "\n" + e
	}
	return prompt
}

// MustMarshalJSON marshals v to JSON, panicking on error (safe for internal structs).
func MustMarshalJSON(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("{\"error\": \"%s\"}", err)
	}
	return string(b)
}

// UnmarshalJSON unmarshals JSON data into v.
func UnmarshalJSON(data []byte, v any) error {
	return json.Unmarshal(data, v)
}
