// s05_skill_loading.go - Skills
//
// Load knowledge when you need it, not upfront.
//
//     Layer 1: skill names + descriptions in system prompt
//     Layer 2: full body via tool_result on load_skill call
//
// Key insight: "Skill body arrives through tool_result, not system prompt."

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/cloudwego/eino/schema"
	"github.com/shareai-lab/learn-claude-code/agents-go/pkg/harness"
	"gopkg.in/yaml.v3"
)

// SkillLoader scans skills/<name>/SKILL.md with YAML frontmatter.
type SkillLoader struct {
	descriptions map[string]string // name -> description (Layer 1)
	contents     map[string]string // name -> full body (Layer 2)
}

// SkillFrontmatter is the YAML frontmatter in each SKILL.md.
type SkillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

func NewSkillLoader(skillsDir string) (*SkillLoader, error) {
	sl := &SkillLoader{
		descriptions: make(map[string]string),
		contents:     make(map[string]string),
	}

	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return sl, nil // skills dir may not exist yet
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
		// Parse YAML frontmatter between --- markers
		var fm SkillFrontmatter
		if strings.HasPrefix(content, "---") {
			end := strings.Index(content[3:], "---")
			if end != -1 {
				yamlPart := content[3 : end+3]
				bodyPart := content[end+6:]
				yaml.Unmarshal([]byte(yamlPart), &fm)
				content = bodyPart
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

func main() {
	client := harness.NewClient()
	workDir, _ := os.Getwd()

	skillsDir := filepath.Join(workDir, "..", "..", "skills")
	skillLoader, _ := NewSkillLoader(skillsDir)

	// Layer 1: skill names + descriptions in system prompt
	system := harness.BuildSystemPrompt(workDir,
		skillLoader.GetDescriptions(),
		"Use the load_skill tool to load full skill content when needed.",
	)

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
		"load_skill": {
			Name:        "load_skill",
			Description: "Load the full content of a skill by name. Content is returned via tool_result.",
			Params:      map[string]any{"name": map[string]any{"type": "string", "description": "Skill name"}},
			Required:    []string{"name"},
			Run: func(ctx context.Context, args map[string]any) (string, error) {
				name, _ := args["name"].(string)
				content, ok := skillLoader.GetContent(name)
				if !ok {
					return fmt.Sprintf("Error: Skill '%s' not found", name), nil
				}
				return fmt.Sprintf("<skill name=\"%s\">\n%s\n</skill>", name, content), nil
			},
		},
	}

	toolDefs := make([]harness.Tool, 0, len(handlers))
	for _, t := range handlers {
		toolDefs = append(toolDefs, *t)
	}

	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("s05 skill loading — type 'exit' or 'q' to quit")
	for {
		fmt.Print("\033[36ms05 >> \033[0m")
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
