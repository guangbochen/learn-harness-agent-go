package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

const (
	defaultBaseURL = "https://api.deepseek.com/v1"
	defaultModel   = "deepseek-v4-flash"
)

// Client wraps an OpenAI-compatible ChatModel from cloudwego/eino-ext.
// Defaults target DeepSeek; override BaseURL / model / API key via env.
type Client struct {
	model     *openai.ChatModel
	modelName string
}

// NewClient builds a Client from environment variables, defaulting to DeepSeek.
//
// Precedence:
//   - API key:  DEEPSEEK_API_KEY → OPENAI_API_KEY
//   - Base URL: OPENAI_BASE_URL → https://api.deepseek.com/v1
//   - Model:    MODEL_ID → OPENAI_MODEL → deepseek-chat
func NewClient() *Client {
	ctx := context.Background()
	apiKey := firstNonEmpty(os.Getenv("DEEPSEEK_API_KEY"), os.Getenv("OPENAI_API_KEY"))
	baseURL := firstNonEmpty(os.Getenv("OPENAI_BASE_URL"), defaultBaseURL)
	modelID := firstNonEmpty(os.Getenv("MODEL_ID"), os.Getenv("OPENAI_MODEL"), defaultModel)

	cm, err := openai.NewChatModel(ctx, &openai.ChatModelConfig{
		APIKey:  apiKey,
		Model:   modelID,
		BaseURL: baseURL,
	})
	if err != nil {
		panic(fmt.Errorf("create chat model: %w", err))
	}
	return &Client{model: cm, modelName: modelID}
}

// Model returns the configured model ID.
func (c *Client) Model() string { return c.modelName }

// Call sends messages to the underlying ChatModel and returns the response.
// If system is non-empty it is prepended as a System-role message.
// If toolDefs is non-empty the tools are bound for this call only via WithTools.
func (c *Client) Call(ctx context.Context, messages []*schema.Message, system string, toolDefs []Tool) (*schema.Message, error) {
	msgs := buildMessages(messages, system)

	var cm model.BaseChatModel = c.model
	if len(toolDefs) > 0 {
		toolInfos, err := convertTools(toolDefs)
		if err != nil {
			return nil, err
		}
		bound, err := c.model.WithTools(toolInfos)
		if err != nil {
			return nil, fmt.Errorf("bind tools: %w", err)
		}
		cm = bound
	}

	resp, err := cm.Generate(ctx, msgs)
	if err != nil {
		return nil, fmt.Errorf("chat model generate: %w", err)
	}
	return resp, nil
}

func buildMessages(messages []*schema.Message, system string) []*schema.Message {
	if strings.TrimSpace(system) == "" {
		return messages
	}
	out := make([]*schema.Message, 0, len(messages)+1)
	out = append(out, &schema.Message{Role: schema.System, Content: system})
	out = append(out, messages...)
	return out
}

func convertTools(tools []Tool) ([]*schema.ToolInfo, error) {
	out := make([]*schema.ToolInfo, 0, len(tools))
	for _, t := range tools {
		info, err := toolToToolInfo(t)
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

func toolToToolInfo(t Tool) (*schema.ToolInfo, error) {
	props := t.Params
	if props == nil {
		props = map[string]any{}
	}
	schemaMap := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(t.Required) > 0 {
		schemaMap["required"] = t.Required
	}
	raw, err := json.Marshal(schemaMap)
	if err != nil {
		return nil, fmt.Errorf("marshal tool params for %q: %w", t.Name, err)
	}
	js := &jsonschema.Schema{}
	if err := json.Unmarshal(raw, js); err != nil {
		return nil, fmt.Errorf("unmarshal tool schema for %q: %w", t.Name, err)
	}
	return &schema.ToolInfo{
		Name:        t.Name,
		Desc:        t.Description,
		ParamsOneOf: schema.NewParamsOneOfByJSONSchema(js),
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
