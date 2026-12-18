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
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Netapp/harvest-automation/test/cmds"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// Time budget: the data wait plus one stuck LLM call must fit in mcpSmokeTimeout.
const (
	mcpSmokeTimeout        = 10 * time.Minute
	mcpSmokeDataWait       = 4 * time.Minute // pollers restart just before this test
	mcpSmokeLLMCallTimeout = 3 * time.Minute // one completion, including SDK retries
	mcpSmokeToolTimeout    = 2 * time.Minute // one harvest-mcp tool call
	mcpSmokeMaxRounds      = 8
)

var mcpSmokePrompts = []string{
	"What's the overall health of my infrastructure?",
}

func TestMCPSmoke(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.MCPSmoke)

	ctx, cancel := context.WithTimeout(context.Background(), mcpSmokeTimeout)
	defer cancel()

	mcpURL := cmp.Or(os.Getenv("MCP_URL"), "http://localhost:8082")
	client := mcp.NewClient(&mcp.Implementation{Name: "harvest-mcp-smoke", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: mcpURL}, nil)
	if err != nil {
		t.Fatalf("connect to harvest-mcp at %s: %v", mcpURL, err)
	}
	defer func() { _ = session.Close() }()

	// MCP_EXPECTED_VERSION is the VERSION the image was built with; a mismatch means an older image is running.
	// VERSION itself can't be used because test.sh invents one when none is given.
	if want := os.Getenv("MCP_EXPECTED_VERSION"); want != "" {
		if got := session.InitializeResult().ServerInfo.Version; !strings.HasPrefix(got, want+"-") {
			t.Fatalf("harvest-mcp reports version %q, want %s-*; an old image may be running", got, want)
		}
	}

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
	for _, want := range []string{"metrics_query", "list_label_values", "infrastructure_health"} {
		if !names[want] {
			t.Fatalf("tool %q not found; harvest-mcp lists %d tools", want, len(tools))
		}
	}

	const clusterStatusQuery = "count(cluster_new_status)"
	compareStable(ctx, t, "metrics_query "+clusterStatusQuery,
		func() []string {
			var d promVectorData
			promGet(ctx, t, "/api/v1/query", url.Values{"query": {clusterStatusQuery}}, &d)
			return d.values()
		},
		func() []string {
			var d promVectorData
			mcpGet(ctx, t, session, "metrics_query", map[string]any{"query": clusterStatusQuery}, &d)
			return d.values()
		})

	compareStable(ctx, t, "list_label_values cluster",
		func() []string {
			var clusters []string
			promGet(ctx, t, "/api/v1/label/cluster/values", nil, &clusters)
			slices.Sort(clusters)
			return clusters
		},
		func() []string {
			var d struct {
				LabelValues []string `json:"label_values"`
			}
			mcpGet(ctx, t, session, "list_label_values", map[string]any{"label": "cluster"}, &d)
			slices.Sort(d.LabelValues)
			return d.LabelValues
		})

	// infrastructure_health findings depend on live cluster state, so only check that every query in it ran.
	text := callToolOK(ctx, t, session, "infrastructure_health", map[string]any{})
	if !strings.Contains(text, "## ONTAP Infrastructure Health Report") {
		t.Fatalf("infrastructure_health did not return a health report: %s", truncate(text))
	}
	var failed []string
	for line := range strings.Lines(text) {
		if strings.Contains(line, "Error querying") {
			failed = append(failed, strings.TrimSpace(line))
		}
	}
	if len(failed) > 0 {
		t.Fatalf("infrastructure_health had failing checks:\n%s", strings.Join(failed, "\n"))
	}
}

// promVectorData is the data section of a Prometheus instant query response.
type promVectorData struct {
	Result []struct {
		Value []any `json:"value"`
	} `json:"result"`
}

// values returns the sample values of every series, sorted, without timestamps.
func (d promVectorData) values() []string {
	vals := make([]string, 0, len(d.Result))
	for _, r := range d.Result {
		if len(r.Value) == 2 {
			vals = append(vals, fmt.Sprint(r.Value[1]))
		}
	}
	slices.Sort(vals)
	return vals
}

// callToolOK calls a harvest-mcp tool and fails the test if the call or the tool returns an error.
func callToolOK(ctx context.Context, t *testing.T, session *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isError, err := callTool(ctx, session, name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if isError {
		t.Fatalf("%s returned an error; is Prometheus reachable from harvest-mcp? result: %s", name, truncate(text))
	}
	return text
}

// mcpGet calls a harvest-mcp tool that returns a Prometheus-style {status, data} JSON result and decodes data into out.
func mcpGet(ctx context.Context, t *testing.T, session *mcp.ClientSession, tool string, args map[string]any, out any) {
	t.Helper()
	text := callToolOK(ctx, t, session, tool, args)
	var resp struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("decode %s result: %v; result: %s", tool, err, truncate(text))
	}
	if resp.Status != "success" {
		t.Fatalf("%s status = %q, want success", tool, resp.Status)
	}
	if err := json.Unmarshal(resp.Data, out); err != nil {
		t.Fatalf("decode %s data: %v; result: %s", tool, err, truncate(text))
	}
}

// compareStable reads Prometheus directly before and after asking harvest-mcp, and compares only once Prometheus
// returns the same non-empty result twice. The Install Docker stage restarts every poller just before this test,
// so data can be missing or changing; that is waited out, and only a disagreement while Prometheus held still fails.
func compareStable(ctx context.Context, t *testing.T, what string, direct, viaMCP func() []string) {
	t.Helper()
	const poll = 10 * time.Second
	deadline := time.Now().Add(mcpSmokeDataWait)
	for {
		before, got, after := direct(), viaMCP(), direct()
		if len(before) > 0 && slices.Equal(before, after) {
			if !slices.Equal(got, before) {
				t.Fatalf("%s: harvest-mcp returned %v, Prometheus returned %v", what, got, before)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: no stable Prometheus data after %s (last: %v then %v); pollers may still be restarting",
				what, mcpSmokeDataWait, before, after)
		}
		slog.Info("waiting for stable Prometheus data", slog.String("check", what),
			slog.Any("before", before), slog.Any("after", after))
		sleepCtx(ctx, t, poll)
	}
}

func sleepCtx(ctx context.Context, t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("smoke test ran out of time while waiting: %v", ctx.Err())
	case <-time.After(d):
	}
}

// promGet queries Prometheus directly and decodes the data section of a successful response into out.
// Failures name the direct query so they aren't mistaken for harvest-mcp problems.
func promGet(ctx context.Context, t *testing.T, path string, params url.Values, out any) {
	t.Helper()
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	u := cmds.GetPrometheusURL() + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, http.NoBody)
	if err != nil {
		t.Fatalf("direct Prometheus query %s: %v", path, err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("direct Prometheus query %s: %v", path, err)
	}
	defer func() { _ = res.Body.Close() }()

	var body struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatalf("direct Prometheus query %s: decode: %v", path, err)
	}
	if res.StatusCode != http.StatusOK || body.Status != "success" {
		t.Fatalf("direct Prometheus query %s: HTTP %d, status %q", path, res.StatusCode, body.Status)
	}
	if err := json.Unmarshal(body.Data, out); err != nil {
		t.Fatalf("direct Prometheus query %s: decode data: %v", path, err)
	}
}

// testMCPWithLLM runs each smoke prompt through an LLM that uses harvest-mcp tools.
// It fails on MCP-side problems (rejected tool schemas, tools that error) and skips when the LLM side is unavailable.
func testMCPWithLLM(ctx context.Context, t *testing.T, session *mcp.ClientSession, mcpTools []*mcp.Tool) {
	cfg, err := loadLLMConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User == "" || cfg.Token == "" {
		if path := os.Getenv("MCP_SMOKE_ENV_FILE"); path != "" {
			t.Fatalf("LLM_USER and LLM_TOKEN must be set in MCP_SMOKE_ENV_FILE %s", path)
		}
		t.Skip("LLM_USER and LLM_TOKEN not set and MCP_SMOKE_ENV_FILE not configured; skipping LLM check")
	}
	cfg.Model = cmp.Or(cfg.Model, "gpt-4.1")
	slog.Info("harvest-mcp smoke LLM", slog.String("model", cfg.Model))

	llm := openai.NewClient(
		option.WithAPIKey(cfg.Token),
		option.WithBaseURL(cmp.Or(cfg.Proxy, "https://llm-proxy-api.ai.openeng.netapp.com/v1")),
	)

	tools := make([]openai.ChatCompletionToolUnionParam, 0, len(mcpTools))
	known := make(map[string]bool, len(mcpTools))
	for _, tool := range mcpTools {
		known[tool.Name] = true
		schema, _ := tool.InputSchema.(map[string]any)
		tools = append(tools, openai.ChatCompletionFunctionTool(openai.FunctionDefinitionParam{
			Name:        tool.Name,
			Description: openai.String(tool.Description),
			Parameters:  schema,
		}))
	}

	for i, prompt := range mcpSmokePrompts {
		t.Run(fmt.Sprintf("prompt_%d", i+1), func(t *testing.T) {
			runSmokePrompt(ctx, t, &llm, cfg, session, tools, known, prompt)
		})
	}
}

// runSmokePrompt sends one prompt in a fresh conversation and checks that the LLM answers using harvest-mcp tools.
func runSmokePrompt(ctx context.Context, t *testing.T, llm *openai.Client, cfg llmConfig, session *mcp.ClientSession,
	tools []openai.ChatCompletionToolUnionParam, known map[string]bool, prompt string) {
	messages := []openai.ChatCompletionMessageParamUnion{openai.UserMessage(prompt)}
	okCalls := 0
	for i := range mcpSmokeMaxRounds {
		params := openai.ChatCompletionNewParams{
			Model:    cfg.Model,
			Messages: messages,
			Tools:    tools,
			User:     openai.String(cfg.User),
		}
		switch i {
		case 0:
			params.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("required")}
		case mcpSmokeMaxRounds - 1:
			// Make the model answer from the tool results it has instead of running out of rounds.
			params.ToolChoice = openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("none")}
		}

		// Each call gets its own deadline, shorter than the test's, so a stuck LLM proxy skips instead of failing.
		callCtx, cancel := context.WithTimeout(ctx, mcpSmokeLLMCallTimeout)
		completion, err := llm.Chat.Completions.New(callCtx, params)
		cancel()
		if err != nil {
			handleLLMError(ctx, t, cfg.Model, err)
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
			text, ok := runLLMToolCall(ctx, t, session, known, call.Function.Name, call.Function.Arguments)
			if ok {
				okCalls++
			}
			messages = append(messages, openai.ToolMessage(text, call.ID))
		}
	}
	t.Fatalf("LLM did not finish within %d rounds", mcpSmokeMaxRounds)
}

// handleLLMError fails on errors that point at the test setup or harvest-mcp and skips on transient LLM-side errors.
func handleLLMError(ctx context.Context, t *testing.T, model string, err error) {
	t.Helper()
	if ctx.Err() != nil {
		t.Fatalf("smoke test ran out of time: %v", err)
	}
	apiErr, ok := errors.AsType[*openai.Error](err)
	if !ok {
		t.Skipf("LLM unreachable, skipping: %v", err)
	}
	switch code := apiErr.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		t.Fatalf("LLM rejected credentials (HTTP %d); check LLM_TOKEN in MCP_SMOKE_ENV_FILE: %s", code, apiErr.Message)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		t.Skipf("LLM unavailable (HTTP %d), skipping: %s", code, apiErr.Message)
	default:
		t.Fatalf("LLM rejected request (HTTP %d) for model %q: %s", code, model, apiErr.Message)
	}
}

// runLLMToolCall calls the tool the LLM asked for and returns the text to send back and whether the call succeeded.
// Unknown tool names and tool errors go back to the LLM because the model can cause them; a failed call to
// harvest-mcp fails the test.
func runLLMToolCall(ctx context.Context, t *testing.T, session *mcp.ClientSession, known map[string]bool, name, rawArgs string) (string, bool) {
	t.Helper()
	if !known[name] {
		slog.Warn("tool call failed", slog.String("tool", name), slog.String("result", "unknown tool"))
		return fmt.Sprintf("Error: unknown tool %q", name), false
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		slog.Warn("tool call failed", slog.String("tool", name), slog.String("args", rawArgs), slog.String("result", "invalid arguments: "+err.Error()))
		return "Error: invalid arguments: " + err.Error(), false
	}
	text, isError, err := callTool(ctx, session, name, args)
	if err != nil {
		t.Fatalf("harvest-mcp tool %s failed: %v", name, err)
	}
	if isError {
		slog.Warn("tool call failed", slog.String("tool", name), slog.String("args", rawArgs), slog.String("result", truncate(text)))
		return "Error: " + text, false
	}
	slog.Info("tool called", slog.String("tool", name), slog.Bool("ok", true))
	return text, true
}

// callTool calls a harvest-mcp tool with mcpSmokeToolTimeout so a hanging tool fails quickly and is named.
func callTool(ctx context.Context, session *mcp.ClientSession, name string, args map[string]any) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpSmokeToolTimeout)
	defer cancel()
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

type llmConfig struct {
	User, Token, Proxy, Model string
}

// loadLLMConfig reads LLM_USER, LLM_TOKEN, LLM_PROXY and LLM_MODEL from the environment, falling back to the
// KEY=VALUE file named by MCP_SMOKE_ENV_FILE. The file is parsed here rather than sourced by the shell
// so Jenkins command tracing cannot print the token.
func loadLLMConfig() (llmConfig, error) {
	var cfg llmConfig
	fields := map[string]*string{
		"LLM_USER":  &cfg.User,
		"LLM_TOKEN": &cfg.Token,
		"LLM_PROXY": &cfg.Proxy,
		"LLM_MODEL": &cfg.Model,
	}
	for k, p := range fields {
		*p = os.Getenv(k)
	}

	path := os.Getenv("MCP_SMOKE_ENV_FILE")
	if path == "" {
		return cfg, nil
	}
	f, err := os.Open(path) //nolint:gosec
	if err != nil {
		return cfg, fmt.Errorf("cannot open MCP_SMOKE_ENV_FILE: %w", err)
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
		if p, wanted := fields[strings.TrimSpace(key)]; wanted && *p == "" {
			*p = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	if err := scanner.Err(); err != nil {
		return cfg, fmt.Errorf("read MCP_SMOKE_ENV_FILE: %w", err)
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
