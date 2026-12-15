package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Netapp/harvest-automation/test/cmds"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const (
	mcpSmokeDefaultModel = "gpt-4.1"
	mcpSmokeMaxIter      = 5
)

var mcpSmokePrompts = []string{
	"What's the overall health of my infrastructure?",
}

func TestMCPSmoke(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.MCPSmoke)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mcpURL := cmp.Or(os.Getenv("MCP_URL"), "http://localhost:8082")
	client := mcp.NewClient(&mcp.Implementation{Name: "harvest-mcp-smoke", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: mcpURL}, nil)
	if err != nil {
		t.Fatalf("connect to harvest-mcp at %s: %v", mcpURL, err)
	}
	defer func() { _ = session.Close() }()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	slog.Info("harvest-mcp tools listed", slog.Int("count", len(tools.Tools)))

	if !t.Run("protocol", func(t *testing.T) {
		testMCPProtocol(ctx, t, session, tools.Tools)
	}) {
		return
	}

	t.Run("llm", func(t *testing.T) {
		testMCPWithLLM(ctx, t, session, tools.Tools)
	})
}

// testMCPProtocol checks harvest-mcp without an LLM, so any failure here is an MCP problem.
func testMCPProtocol(ctx context.Context, t *testing.T, session *mcp.ClientSession, tools []*mcp.Tool) {
	names := make(map[string]bool, len(tools))
	for _, tool := range tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"metrics_query", "infrastructure_health"} {
		if !names[want] {
			t.Fatalf("tool %q not found; harvest-mcp lists %d tools", want, len(tools))
		}
	}

	text, isError, err := callTool(ctx, session, "metrics_query", map[string]any{"query": "count(cluster_new_status)"})
	if err != nil {
		t.Fatalf("metrics_query: %v", err)
	}
	if isError {
		t.Fatalf("metrics_query returned an error; is Prometheus reachable from harvest-mcp? result: %s", truncate(text))
	}
	var resp struct {
		Status string `json:"status"`
		Data   struct {
			Result []json.RawMessage `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("decode metrics_query result: %v; result: %s", err, truncate(text))
	}
	if resp.Status != "success" {
		t.Fatalf("metrics_query status = %q, want success", resp.Status)
	}
	if len(resp.Data.Result) == 0 {
		t.Fatal("metrics_query returned no series for cluster_new_status; Harvest data is not reaching Prometheus")
	}

	text, isError, err = callTool(ctx, session, "infrastructure_health", map[string]any{})
	if err != nil {
		t.Fatalf("infrastructure_health: %v", err)
	}
	if isError {
		t.Fatalf("infrastructure_health returned an error: %s", truncate(text))
	}
}

// testMCPWithLLM runs each smoke prompt through an LLM that uses harvest-mcp tools.
// It fails on MCP-side problems (rejected tool schemas, tools that error) and skips when the LLM side is unavailable.
func testMCPWithLLM(ctx context.Context, t *testing.T, session *mcp.ClientSession, mcpTools []*mcp.Tool) {
	cfg, err := loadLLMConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg["LLM_USER"] == "" || cfg["LLM_TOKEN"] == "" {
		if path := os.Getenv("MCP_SMOKE_ENV_FILE"); path != "" {
			t.Fatalf("LLM_USER and LLM_TOKEN must be set in MCP_SMOKE_ENV_FILE %s", path)
		}
		t.Skip("LLM_USER and LLM_TOKEN not set and MCP_SMOKE_ENV_FILE not configured; skipping LLM check")
	}
	cfg["LLM_MODEL"] = cmp.Or(cfg["LLM_MODEL"], mcpSmokeDefaultModel)
	slog.Info("harvest-mcp smoke LLM", slog.String("model", cfg["LLM_MODEL"]))

	llm := openai.NewClient(
		option.WithAPIKey(cfg["LLM_TOKEN"]),
		option.WithBaseURL(cmp.Or(cfg["LLM_PROXY"], "https://llm-proxy-api.ai.openeng.netapp.com/v1")),
		option.WithMaxRetries(3),
	)

	tools := make([]openai.ChatCompletionToolUnionParam, 0, len(mcpTools))
	for _, tool := range mcpTools {
		schema, _ := tool.InputSchema.(map[string]any)
		tools = append(tools, openai.ChatCompletionFunctionTool(openai.FunctionDefinitionParam{
			Name:        tool.Name,
			Description: openai.String(tool.Description),
			Parameters:  schema,
		}))
	}

	for i, prompt := range mcpSmokePrompts {
		t.Run(fmt.Sprintf("prompt_%d", i+1), func(t *testing.T) {
			runSmokePrompt(ctx, t, &llm, cfg, session, tools, prompt)
		})
	}
}

// runSmokePrompt sends one prompt in a fresh conversation and checks that the LLM answers using harvest-mcp tools.
func runSmokePrompt(ctx context.Context, t *testing.T, llm *openai.Client, cfg map[string]string, session *mcp.ClientSession, tools []openai.ChatCompletionToolUnionParam, prompt string) {
	messages := []openai.ChatCompletionMessageParamUnion{openai.UserMessage(prompt)}
	okCalls := 0
	for i := range mcpSmokeMaxIter {
		params := openai.ChatCompletionNewParams{
			Model:       cfg["LLM_MODEL"],
			Messages:    messages,
			Tools:       tools,
			Temperature: openai.Float(0),
			User:        openai.String(cfg["LLM_USER"]),
		}
		if i == 0 {
			params.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("required")}
		}

		completion, err := llm.Chat.Completions.New(ctx, params)
		if err != nil {
			if apiErr, ok := errors.AsType[*openai.Error](err); ok {
				switch apiErr.StatusCode {
				case http.StatusBadRequest:
					t.Fatalf("LLM rejected request (invalid tool schema or model %q): %v", cfg["LLM_MODEL"], err)
				case http.StatusUnauthorized, http.StatusForbidden:
					t.Fatalf("LLM rejected credentials (HTTP %d); check LLM_TOKEN in MCP_SMOKE_ENV_FILE: %v", apiErr.StatusCode, err)
				}
			}
			t.Skipf("LLM unavailable, skipping: %v", err)
		}
		if len(completion.Choices) == 0 {
			t.Skip("LLM returned no choices, skipping")
		}

		msg := completion.Choices[0].Message
		if len(msg.ToolCalls) == 0 {
			if okCalls == 0 {
				t.Fatal("no tool call succeeded; every call harvest-mcp received returned an error")
			}
			if strings.TrimSpace(msg.Content) == "" {
				t.Fatal("LLM returned an empty answer")
			}
			slog.Info("harvest-mcp smoke prompt answered", slog.String("prompt", prompt), slog.Int("successfulToolCalls", okCalls), slog.String("answer", msg.Content))
			return
		}

		messages = append(messages, msg.ToParam())
		for _, call := range msg.ToolCalls {
			text, ok := runLLMToolCall(ctx, session, call.Function.Name, call.Function.Arguments)
			if ok {
				okCalls++
			}
			messages = append(messages, openai.ToolMessage(text, call.ID))
		}
	}
	t.Fatalf("LLM did not finish within %d iterations", mcpSmokeMaxIter)
}

// runLLMToolCall calls the tool the LLM asked for and returns the text to send back and whether the call succeeded.
func runLLMToolCall(ctx context.Context, session *mcp.ClientSession, name, rawArgs string) (string, bool) {
	var args map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		slog.Warn("tool call failed", slog.String("tool", name), slog.String("args", rawArgs), slog.String("result", "invalid arguments: "+err.Error()))
		return "Error: invalid arguments: " + err.Error(), false
	}
	text, isError, err := callTool(ctx, session, name, args)
	switch {
	case err != nil:
		text = "Error: " + err.Error()
	case isError:
		text = "Error: " + text
	default:
		slog.Info("tool called", slog.String("tool", name), slog.Bool("ok", true))
		return text, true
	}
	slog.Warn("tool call failed", slog.String("tool", name), slog.String("args", rawArgs), slog.String("result", truncate(text)))
	return text, false
}

func callTool(ctx context.Context, session *mcp.ClientSession, name string, args map[string]any) (string, bool, error) {
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, err
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError, nil
}

// loadLLMConfig returns LLM_USER, LLM_TOKEN, LLM_PROXY and LLM_MODEL from the environment, falling back to the
// KEY=VALUE file named by MCP_SMOKE_ENV_FILE. The file is parsed here rather than sourced by the shell
// so Jenkins command tracing cannot print the token.
func loadLLMConfig() (map[string]string, error) {
	keys := []string{"LLM_USER", "LLM_TOKEN", "LLM_PROXY", "LLM_MODEL"}
	cfg := make(map[string]string, len(keys))
	for _, k := range keys {
		cfg[k] = os.Getenv(k)
	}

	path := os.Getenv("MCP_SMOKE_ENV_FILE")
	if path == "" {
		return cfg, nil
	}
	f, err := os.Open(path) //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("cannot open MCP_SMOKE_ENV_FILE: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if v, wanted := cfg[key]; wanted && v == "" {
			cfg[key] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read MCP_SMOKE_ENV_FILE: %w", err)
	}
	return cfg, nil
}

func truncate(s string) string {
	const limit = 500
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
