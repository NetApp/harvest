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

const (
	mcpSmokeDefaultModel = "gpt-4.1"
	mcpSmokeMaxIter      = 5
	mcpSmokeDataWait     = 4 * time.Minute
	mcpSmokeDataPoll     = 10 * time.Second
)

var mcpSmokePrompts = []string{
	"What's the overall health of my infrastructure?",
}

func TestMCPSmoke(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.MCPSmoke)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	for _, want := range []string{"metrics_query", "list_label_values", "infrastructure_health"} {
		if !names[want] {
			t.Fatalf("tool %q not found; harvest-mcp lists %d tools", want, len(tools))
		}
	}

	waitForClusterStatus(ctx, t)

	compareCount(ctx, t, session, "count(cluster_new_status)")

	// The label values endpoint without a time range still lists clusters whose series just went stale,
	// so a poller restart can't change this comparison.
	text := callToolOK(ctx, t, session, "list_label_values", map[string]any{"label": "cluster"})
	var labels struct {
		Status string `json:"status"`
		Data   struct {
			LabelValues []string `json:"label_values"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &labels); err != nil {
		t.Fatalf("decode list_label_values result: %v; result: %s", err, truncate(text))
	}
	if labels.Status != "success" {
		t.Fatalf("list_label_values status = %q, want success", labels.Status)
	}
	var directClusters []string
	promGet(ctx, t, "/api/v1/label/cluster/values", nil, &directClusters)
	slices.Sort(labels.Data.LabelValues)
	slices.Sort(directClusters)
	if !slices.Equal(labels.Data.LabelValues, directClusters) {
		t.Fatalf("list_label_values cluster returned %v, Prometheus returned %v", labels.Data.LabelValues, directClusters)
	}

	// infrastructure_health content depends on live cluster state, so only check it produced a report.
	text = callToolOK(ctx, t, session, "infrastructure_health", map[string]any{})
	if !strings.Contains(text, "## ONTAP Infrastructure Health Report") {
		t.Fatalf("infrastructure_health did not return a health report: %s", truncate(text))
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

// compareCount fails only when Prometheus held still and harvest-mcp still disagreed,
// so pollers restarting mid-check can't look like an MCP bug.
func compareCount(ctx context.Context, t *testing.T, session *mcp.ClientSession, query string) {
	t.Helper()
	const attempts = 3
	for i := range attempts {
		var before, after promVectorData
		promGet(ctx, t, "/api/v1/query", url.Values{"query": {query}}, &before)
		got := mcpVectorValues(ctx, t, session, query)
		promGet(ctx, t, "/api/v1/query", url.Values{"query": {query}}, &after)

		if want := before.values(); slices.Equal(want, after.values()) {
			if len(want) == 0 {
				t.Fatalf("Prometheus returned no series for %s; Harvest data is not reaching Prometheus", query)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("metrics_query %s returned %v, Prometheus returned %v", query, got, want)
			}
			return
		}
		slog.Info("Prometheus changed during comparison",
			slog.Any("before", before.values()), slog.Any("after", after.values()),
			slog.Int("attempt", i+1), slog.Int("of", attempts))
		if i < attempts-1 {
			sleepCtx(ctx, t, mcpSmokeDataPoll)
		}
	}
	t.Fatalf("Prometheus kept changing during %s comparison; pollers may still be restarting", query)
}

// mcpVectorValues runs query through metrics_query and returns its sorted sample values.
func mcpVectorValues(ctx context.Context, t *testing.T, session *mcp.ClientSession, query string) []string {
	t.Helper()
	text := callToolOK(ctx, t, session, "metrics_query", map[string]any{"query": query})
	var resp struct {
		Status string         `json:"status"`
		Data   promVectorData `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("decode metrics_query result: %v; result: %s", err, truncate(text))
	}
	if resp.Status != "success" {
		t.Fatalf("metrics_query status = %q, want success", resp.Status)
	}
	return resp.Data.values()
}

// waitForClusterStatus waits until Prometheus has cluster_new_status data. The Install Docker stage
// restarts every poller just before this test runs, so the series can be stale until they poll again.
func waitForClusterStatus(ctx context.Context, t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(mcpSmokeDataWait)
	for {
		var data promVectorData
		err := promQuery(ctx, "/api/v1/query", url.Values{"query": {"count(cluster_new_status)"}}, &data)
		switch {
		case err != nil:
			slog.Info("waiting for Prometheus", slog.Any("err", err))
		case len(data.Result) == 0:
			slog.Info("waiting for cluster_new_status in Prometheus")
		default:
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no cluster_new_status in Prometheus after %s; pollers may still be restarting", mcpSmokeDataWait)
		}
		sleepCtx(ctx, t, mcpSmokeDataPoll)
	}
}

func sleepCtx(ctx context.Context, t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("waiting for Prometheus data: %v", ctx.Err())
	case <-time.After(d):
	}
}

// promGet queries Prometheus directly and decodes the data section of a successful response into out.
// Failures name the direct query so they aren't mistaken for harvest-mcp problems.
func promGet(ctx context.Context, t *testing.T, path string, params url.Values, out any) {
	t.Helper()
	if err := promQuery(ctx, path, params, out); err != nil {
		t.Fatal(err)
	}
}

func promQuery(ctx context.Context, path string, params url.Values, out any) error {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	u := cmds.GetPrometheusURL() + path
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return fmt.Errorf("direct Prometheus query %s: %w", path, err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("direct Prometheus query %s: %w", path, err)
	}
	defer func() { _ = res.Body.Close() }()

	var body struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return fmt.Errorf("direct Prometheus query %s: decode: %w", path, err)
	}
	if res.StatusCode != http.StatusOK || body.Status != "success" {
		return fmt.Errorf("direct Prometheus query %s: HTTP %d, status %q", path, res.StatusCode, body.Status)
	}
	if err := json.Unmarshal(body.Data, out); err != nil {
		return fmt.Errorf("direct Prometheus query %s: decode data: %w", path, err)
	}
	return nil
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
