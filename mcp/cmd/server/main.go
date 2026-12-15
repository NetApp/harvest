package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mcp-server/cmd/descriptions"
	"mcp-server/cmd/loader"
	"mcp-server/cmd/version"
	"mcp-server/pkg/auth"
	"mcp-server/pkg/helper"
	"mcp-server/pkg/mcptypes"
	"mcp-server/pkg/rules"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/spf13/cobra"
)

// setupLogger configures the logger based on environment variables
func setupLogger() *slog.Logger {
	level := slog.LevelInfo // default level

	if envLevel := os.Getenv("LOG_LEVEL"); envLevel != "" {
		switch strings.ToUpper(envLevel) {
		case "DEBUG":
			level = slog.LevelDebug
		case "INFO":
			level = slog.LevelInfo
		case "WARN", "WARNING":
			level = slog.LevelWarn
		case "ERROR":
			level = slog.LevelError
		}
	}

	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level:     level,
		AddSource: true,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.SourceKey {
				source := a.Value.Any().(*slog.Source)
				source.File = filepath.Base(source.File)
			}
			return a
		},
	})

	return slog.New(handler)
}

var logger = setupLogger()

var metricDescriptions map[string]string
var ruleManager *rules.RuleManager
var tsdbConfig auth.TSDBConfig
var parsedLabelFilter []metricsql.LabelFilter

const (
	AppName = "harvest-mcp"
)

const envVarHelpText = `Required Environment Variables:
  HARVEST_TSDB_URL              URL of your Prometheus or VictoriaMetrics server
                                Example: http://localhost:9090
                                For NABox4: Enable Victoria Metrics guest access and use https://nabox_url/vm

Optional Environment Variables (Authentication):
  HARVEST_TSDB_AUTH_TYPE        Authentication type: none, basic, cert (default: none)
  HARVEST_TSDB_USERNAME         Username for basic authentication
  HARVEST_TSDB_PASSWORD         Password for basic authentication
  HARVEST_TSDB_CERT_FILE        Path to client certificate file (for cert auth)
  HARVEST_TSDB_KEY_FILE         Path to client private key file (for cert auth)  
  HARVEST_TSDB_CA_FILE          Path to CA certificate file (optional, for cert auth)

Optional Environment Variables (Rules):
HARVEST_RULES_PATH              Path to directory containing alert_rules.yml and ems_alert_rules.yml


Optional Environment Variables (TLS):
  HARVEST_TSDB_TLS_INSECURE     Skip TLS certificate verification (true/false, default: false)
                                WARNING: Only use for development/testing

Optional Environment Variables (Timeout):
  HARVEST_TSDB_TIMEOUT          Request timeout duration (e.g., '30s', '1m', '90s', default: 30s)

Optional Environment Variables (Metric Scoping):
  HARVEST_TSDB_LABEL_FILTER     PromQL label selector injected into every query to scope results
                                (e.g., 'job="harvest"' or 'job=~"harvest|storagegrid"')
                                Useful when TSDB contains metrics from multiple sources

Optional Environment Variables (Logging):
  LOG_LEVEL                 Log level: DEBUG, INFO, WARN, ERROR (default: INFO)

Transport Options:
  --http                        Enable HTTP transport (default: stdio)
  --port                        Port for HTTP transport (default: 8080)
  --host                        Host for HTTP transport (default: localhost)
  --stateless                   Keep no MCP sessions (recommended behind proxies and gateways).
                                GET (SSE stream) and DELETE requests return 405 in this mode
  HARVEST_MCP_SESSION_TIMEOUT   Close HTTP sessions idle for this duration (default: 24h, 0 disables).
                                Clients get 404 for an expired session and must re-initialize.
                                Has no effect with --stateless, but invalid or negative values
                                stop the server in both modes

Prometheus Reload Control:
  HARVEST_TSDB_AUTO_RELOAD      Enable automatic reload after rule changes: true/false (default: true)
  HARVEST_TSDB_AUTO_RELOAD_URL  URL called to reload rules (default: <HARVEST_TSDB_URL>/-/reload)

Examples:
  # Start with stdio transport (default)
  HARVEST_TSDB_URL=http://localhost:9090 ./bin/harvest-mcp start
  
  # Start with HTTP transport
  HARVEST_TSDB_URL=http://localhost:9090 ./bin/harvest-mcp start --http --port 8080
  
  # Start with basic authentication
  HARVEST_TSDB_URL=http://localhost:9090 \
  HARVEST_TSDB_AUTH_TYPE=basic \
  HARVEST_TSDB_USERNAME=admin \
  HARVEST_TSDB_PASSWORD=secret \
  ./bin/harvest-mcp start
  
  # Start with certificate authentication
  HARVEST_TSDB_URL=https://localhost:9090 \
  HARVEST_TSDB_AUTH_TYPE=cert \
  HARVEST_TSDB_CERT_FILE=/path/to/client.crt \
  HARVEST_TSDB_KEY_FILE=/path/to/client.key \
  HARVEST_TSDB_CA_FILE=/path/to/ca.crt \
  ./bin/harvest-mcp start
  
  # Start with basic auth and insecure TLS (for self-signed certs)
  HARVEST_TSDB_URL=https://localhost:9090 \
  HARVEST_TSDB_AUTH_TYPE=basic \
  HARVEST_TSDB_USERNAME=admin \
  HARVEST_TSDB_PASSWORD=secret \
  HARVEST_TSDB_TLS_INSECURE=true \
  ./bin/harvest-mcp start --http
  
  # Start with no auth but insecure TLS (for development)
  HARVEST_TSDB_URL=https://localhost:9090 \
  HARVEST_TSDB_TLS_INSECURE=true \
  ./bin/harvest-mcp start
  
  # Start with debug logging
  HARVEST_TSDB_URL=http://localhost:9090 \
  LOG_LEVEL=DEBUG \
  ./bin/harvest-mcp start`

func handlePrometheusError(err error, operation string) *mcp.CallToolResult {
	logger.Error(operation+" failed", slogx.Err(err))
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("%s failed: %v", operation, err)},
		},
		IsError: true,
	}
}

func handleValidationError(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: message},
		},
		IsError: true,
	}
}

func makePrometheusAPICall(config auth.TSDBConfig, endpoint string) ([]byte, error) {
	fullURL := config.URL + endpoint

	logger.Debug("Making Prometheus API call", slog.String("url", fullURL))

	resp, err := auth.MakeRequest(config, fullURL)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	//goland:noinspection GoUnhandledErrorResult
	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}

func formatDataResponse(data any) (*mcp.CallToolResult, any, error) {
	content, err := formatJSONResponse(data)
	if err != nil {
		logger.Error("failed to format data response", slogx.Err(err), slog.String("data_type", fmt.Sprintf("%T", data)))
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error formatting response: %v", err)},
			},
			IsError: true,
		}, nil, nil
	}

	return &mcp.CallToolResult{Content: content}, nil, nil
}

// resolveTSDBConfig returns the appropriate TSDBConfig to use for a request
// If override parameters are provided, creates a new config otherwise uses default
func resolveTSDBConfig(override mcptypes.TSDBOverride) auth.TSDBConfig {
	if override.URL == "" {
		return tsdbConfig
	}

	logger.Debug("using per-request TSDB URL override",
		slog.String("url", override.URL),
		slog.Bool("custom_auth", override.Username != ""))

	config := auth.TSDBConfig{
		URL:         override.URL,
		Timeout:     tsdbConfig.Timeout,
		RulesPath:   tsdbConfig.RulesPath,
		LabelFilter: tsdbConfig.LabelFilter,
		Auth: auth.Config{
			Type:            auth.None,
			InsecureSkipTLS: tsdbConfig.Auth.InsecureSkipTLS,
		},
	}

	if override.Username != "" && override.Password != "" {
		config.Auth.Type = auth.Basic
		config.Auth.Username = override.Username
		config.Auth.Password = override.Password
	}

	return config
}

var (
	readOnlyLocalToolAnnotations = mcp.ToolAnnotations{
		ReadOnlyHint:  true,
		OpenWorldHint: new(false),
	}
	readOnlyRemoteToolAnnotations = mcp.ToolAnnotations{
		ReadOnlyHint:  true,
		OpenWorldHint: new(true),
	}
	destructiveMutationToolAnnotations = mcp.ToolAnnotations{
		DestructiveHint: new(true),
		OpenWorldHint:   new(false),
	}
)

func addTool[T any](server *mcp.Server, name, description string, annotations mcp.ToolAnnotations, handler func(context.Context, *mcp.CallToolRequest, T) (*mcp.CallToolResult, any, error)) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        name,
		Description: description,
		Annotations: &annotations,
	}, handler)
}

func executeTSDBQuery(config auth.TSDBConfig, queryURL string, params url.Values) (*mcptypes.MetricsResponse, error) {
	fullURL := fmt.Sprintf("%s?%s", queryURL, params.Encode())
	resp, err := auth.MakeRequest(config, fullURL)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	//goland:noinspection GoUnhandledErrorResult
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	var promResp mcptypes.MetricsResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	if promResp.Status != "success" {
		return nil, fmt.Errorf("prometheus error: %s - %s", promResp.ErrorType, promResp.Error)
	}

	return &promResp, nil
}

func formatJSONResponse(data any) ([]mcp.Content, error) {
	resultJSON, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		logger.Error("failed to marshal JSON response", slogx.Err(err), slog.String("data_type", fmt.Sprintf("%T", data)))
		return nil, err
	}

	return []mcp.Content{
		&mcp.TextContent{Text: string(resultJSON)},
	}, nil
}

// MetricsQuery executes a time series database instant query
func MetricsQuery(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.QueryRequest) (*mcp.CallToolResult, any, error) {
	if err := helper.ValidateQueryArgs(args.Query); err != nil {
		return handleValidationError(err.Error()), nil, err
	}

	config := resolveTSDBConfig(args.TSDBOverride)

	query := injectFilters(args.Query, parsedLabelFilter)
	queryURL := config.URL + "/api/v1/query"
	urlValues := url.Values{}
	urlValues.Set("query", query)

	logger.Debug("Executing Prometheus instant query",
		slog.String("query", query),
		slog.String("url", queryURL))

	promResp, err := executeTSDBQuery(config, queryURL, urlValues)
	if err != nil {
		logger.Error("Prometheus query failed", slogx.Err(err), slog.String("query", helper.TruncateString(args.Query, 100)))
		return handlePrometheusError(err, "Prometheus query"), nil, nil
	}

	return formatDataResponse(promResp)
}

// MetricsRangeQuery executes a time series database range query
func MetricsRangeQuery(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.RangeQueryRequest) (*mcp.CallToolResult, any, error) {
	if err := helper.ValidateRangeQueryArgs(args.Query, args.Start, args.End, args.Step); err != nil {
		return handleValidationError(err.Error()), nil, err
	}

	config := resolveTSDBConfig(args.TSDBOverride)

	query := injectFilters(args.Query, parsedLabelFilter)
	queryURL := config.URL + "/api/v1/query_range"
	urlValues := url.Values{}
	urlValues.Set("query", query)
	urlValues.Set("start", args.Start)
	urlValues.Set("end", args.End)
	urlValues.Set("step", args.Step)

	logger.Debug("Executing Prometheus range query",
		slog.String("query", query),
		slog.String("start", args.Start),
		slog.String("end", args.End),
		slog.String("step", args.Step),
		slog.String("url", queryURL))

	promResp, err := executeTSDBQuery(config, queryURL, urlValues)
	if err != nil {
		logger.Error("Prometheus range query failed", slogx.Err(err), slog.String("query", helper.TruncateString(args.Query, 100)))
		return handlePrometheusError(err, "Prometheus range query"), nil, nil
	}

	return formatDataResponse(promResp)
}

func filterStrings(items []string, pattern string) []string {
	if pattern == "" {
		return items
	}

	regex, err := regexp.Compile(pattern)
	if err != nil {
		logger.Debug("Pattern is not valid regex, using string matching", slog.String("pattern", pattern), slogx.Err(err))
		var filtered []string
		lowerPattern := strings.ToLower(pattern)
		for _, item := range items {
			if strings.Contains(strings.ToLower(item), lowerPattern) {
				filtered = append(filtered, item)
			}
		}
		return filtered
	}

	// Use regex matching
	var filtered []string
	for _, item := range items {
		if regex.MatchString(item) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

// makePrometheusAPICallWithMatches performs API call with optional label matchers
func makePrometheusAPICallWithMatches(config auth.TSDBConfig, endpoint string, matches []string) ([]byte, error) {
	var fullURL string
	if len(matches) > 0 {
		// Build URL with matches parameter
		params := url.Values{}
		for _, match := range matches {
			params.Add("match[]", match)
		}
		fullURL = config.URL + endpoint + "?" + params.Encode()
	} else {
		fullURL = config.URL + endpoint
	}

	logger.Debug("Making Prometheus API call with matches",
		slog.String("url", fullURL),
		slog.Any("matches", matches))

	resp, err := auth.MakeRequest(config, fullURL)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}

	//goland:noinspection GoUnhandledErrorResult
	defer resp.Body.Close()

	return io.ReadAll(resp.Body)
}

// ListMetrics lists available metrics from time series database
func ListMetrics(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.ListMetricsRequest) (*mcp.CallToolResult, any, error) {
	var body []byte
	var err error

	config := resolveTSDBConfig(args.TSDBOverride)

	var matchList []string
	if args.Matches != "" {
		for m := range strings.SplitSeq(args.Matches, ",") {
			if s := strings.TrimSpace(m); s != "" {
				matchList = append(matchList, s)
			}
		}
	}

	// Inject label filter into match[] for server-side scoping
	if len(parsedLabelFilter) > 0 {
		if len(matchList) > 0 {
			for i, m := range matchList {
				matchList[i] = injectFilters(m, parsedLabelFilter)
			}
		} else {
			matchList = append(matchList, injectFilters("{}", parsedLabelFilter))
		}
	}

	if len(matchList) > 0 {
		logger.Debug("Using server-side filtering with matches", slog.Any("matches", matchList))
		body, err = makePrometheusAPICallWithMatches(config, "/api/v1/label/__name__/values", matchList)
	} else {
		body, err = makePrometheusAPICall(config, "/api/v1/label/__name__/values")
	}

	if err != nil {
		return handlePrometheusError(err, "query Prometheus metrics"), nil, nil
	}

	var promResp mcptypes.LabelsResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return handlePrometheusError(err, "parse metrics response"), nil, nil
	}

	if promResp.Status != "success" {
		return handlePrometheusError(errors.New(promResp.Error), "Prometheus metrics query"), nil, nil
	}

	metrics := promResp.Data
	if args.Match != "" && len(matchList) == 0 {
		metrics = filterStrings(metrics, args.Match)
	}

	// Include descriptions only when filtering is applied to limit response size
	includeDescriptions := (args.Match != "" || len(matchList) > 0) && len(metricDescriptions) > 0

	metricsArray := make([]map[string]any, 0, len(metrics))
	for _, metric := range metrics {
		metricInfo := map[string]any{"name": metric}
		if includeDescriptions {
			if description, found := metricDescriptions[metric]; found {
				metricInfo["description"] = description
			}
		}
		metricsArray = append(metricsArray, metricInfo)
	}

	response := map[string]any{
		"status": "success",
		"data": map[string]any{
			"total_count": len(metrics),
			"filtering": map[string]any{
				"server_side_matches": len(matchList) > 0,
				"client_side_pattern": args.Match != "" && len(matchList) == 0,
				"pattern_used":        args.Match,
				"matches_used":        matchList,
			},
			"descriptions_included": includeDescriptions,
			"metrics":               metricsArray,
		},
	}

	return formatDataResponse(response)
}

// ListLabelValues lists available values for a specific label from Prometheus
func ListLabelValues(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.ListLabelValuesRequest) (*mcp.CallToolResult, any, error) {
	if args.Label == "" {
		return handleValidationError("label parameter is required"), nil, errors.New("label parameter is required")
	}

	config := resolveTSDBConfig(args.TSDBOverride)

	var body []byte
	var err error
	endpoint := "/api/v1/label/" + args.Label + "/values"
	if config.LabelFilter != "" {
		body, err = makePrometheusAPICallWithMatches(config, endpoint, []string{"{" + config.LabelFilter + "}"})
	} else {
		body, err = makePrometheusAPICall(config, endpoint)
	}
	if err != nil {
		logger.Error("Failed to query Prometheus label values", slogx.Err(err), slog.String("label", args.Label))
		return handlePrometheusError(err, fmt.Sprintf("query label values for '%s'", args.Label)), nil, nil
	}

	var promResp mcptypes.LabelsResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return handlePrometheusError(err, "parse label values response"), nil, nil
	}

	if promResp.Status != "success" {
		return handlePrometheusError(errors.New(promResp.Error), fmt.Sprintf("Prometheus label values query for '%s'", args.Label)), nil, nil
	}

	values := promResp.Data
	if args.Match != "" {
		values = filterStrings(values, args.Match)
	}

	response := map[string]any{
		"status": "success",
		"data": map[string]any{
			"label_name":   args.Label,
			"label_values": values,
			"total_count":  len(values),
		},
	}

	return formatDataResponse(response)
}

// ListAllLabelNames lists all available label names (dimensions) from Prometheus
func ListAllLabelNames(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.ListAllLabelNamesRequest) (*mcp.CallToolResult, any, error) {
	config := resolveTSDBConfig(args.TSDBOverride)

	var body []byte
	var err error
	if config.LabelFilter != "" {
		body, err = makePrometheusAPICallWithMatches(config, "/api/v1/labels", []string{"{" + config.LabelFilter + "}"})
	} else {
		body, err = makePrometheusAPICall(config, "/api/v1/labels")
	}
	if err != nil {
		return handlePrometheusError(err, "query Prometheus label names"), nil, nil
	}

	var promResp mcptypes.LabelsResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return handlePrometheusError(err, "parse label names response"), nil, nil
	}

	if promResp.Status != "success" {
		return handlePrometheusError(errors.New(promResp.Error), "Prometheus label names query"), nil, nil
	}

	response := map[string]any{
		"status": "success",
		"data": map[string]any{
			"label_names": promResp.Data,
			"total_count": len(promResp.Data),
		},
	}

	return formatDataResponse(response)
}

func GetActiveAlerts(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.GetActiveAlertsRequest) (*mcp.CallToolResult, any, error) {
	args.Cluster = strings.TrimSpace(args.Cluster)
	args.ClusterMatch = strings.TrimSpace(args.ClusterMatch)
	if strings.ContainsAny(args.Cluster, `"\`) {
		msg := fmt.Sprintf("invalid cluster filter value %q: must not contain '\"' or '\\'", args.Cluster)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}
	if strings.Contains(args.ClusterMatch, `"`) {
		msg := fmt.Sprintf("invalid cluster_match filter value %q: must not contain '\"'", args.ClusterMatch)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}
	var clusterRe *regexp.Regexp
	if args.ClusterMatch != "" {
		var err error
		clusterRe, err = regexp.Compile(args.ClusterMatch)
		if err != nil {
			msg := fmt.Sprintf("invalid cluster_match regex %q: %v", args.ClusterMatch, err)
			return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
		}
	}

	config := resolveTSDBConfig(args.TSDBOverride)

	if notFound, err := checkClusterExists(config, args.Cluster, args.ClusterMatch); err != nil {
		return nil, nil, err
	} else if notFound != nil {
		return notFound, nil, nil
	}

	queryURL := config.URL + "/api/v1/alerts"

	var filterAnnotation string
	if args.Cluster != "" {
		filterAnnotation = fmt.Sprintf("_Filtered by cluster: %q_\n\n", args.Cluster)
	} else if args.ClusterMatch != "" {
		filterAnnotation = fmt.Sprintf("_Filtered by cluster: %q_\n\n", args.ClusterMatch)
	}

	resp, err := auth.MakeRequest(config, queryURL)
	if err != nil {
		logger.Error("Failed to query Prometheus alerts", slogx.Err(err))
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Failed to query Prometheus alerts: %v", err)},
			},
			IsError: true,
		}, nil, nil
	}

	//goland:noinspection GoUnhandledErrorResult
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Failed to read alerts response: %v", err)},
			},
			IsError: true,
		}, nil, nil
	}

	var promResp mcptypes.AlertsResponse
	if err := json.Unmarshal(body, &promResp); err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Failed to parse alerts response: %v", err)},
			},
			IsError: true,
		}, nil, nil
	}

	alertReport := "## Prometheus Active Alerts\n\n" + filterAnnotation

	alerts := filterAlertsByCluster(promResp.Data.Alerts, args.Cluster, clusterRe)
	promResp.Data.Alerts = alerts

	if len(alerts) == 0 {
		alertReport += "✅ **No active alerts found**\n\n"
	} else {
		alertReport += fmt.Sprintf("🚨 **%d active alerts found:**\n\n", len(alerts))

		// Group alerts by severity
		criticalCount, warningCount, infoCount := countAlertsBySeverity(alerts)

		if criticalCount > 0 {
			alertReport += fmt.Sprintf("🔴 **Critical**: %d alerts\n", criticalCount)
		}
		if warningCount > 0 {
			alertReport += fmt.Sprintf("🟡 **Warning**: %d alerts\n", warningCount)
		}
		if infoCount > 0 {
			alertReport += fmt.Sprintf("🔵 **Info**: %d alerts\n", infoCount)
		}
		otherCount := len(alerts) - (criticalCount + warningCount + infoCount)
		if otherCount > 0 {
			alertReport += fmt.Sprintf("⚪ **Other**: %d alerts\n", otherCount)
		}
	}

	resultJSON, err := json.MarshalIndent(promResp, "", "  ")
	if err != nil {
		alertReport += "\n**Error formatting detailed response**"
	} else {
		alertReport += "\n**Detailed Response:**\n```json\n" + string(resultJSON) + "\n```"
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: alertReport},
		},
	}, nil, nil
}

func countAlertsBySeverity(alerts []any) (int, int, int) {
	critical, warning, info := 0, 0, 0
	for _, alert := range alerts {
		if alertMap, ok := alert.(map[string]any); ok {
			if labels, ok := alertMap["labels"].(map[string]any); ok {
				if severity, ok := labels["severity"].(string); ok {
					switch strings.ToLower(severity) {
					case "critical":
						critical++
					case "warning":
						warning++
					case "info":
						info++
					}
				}
			}
		}
	}
	return critical, warning, info
}

// filterAlertsByCluster returns only the alerts whose "cluster" label matches
func filterAlertsByCluster(alerts []any, cluster string, re *regexp.Regexp) []any {
	if cluster == "" && re == nil {
		return alerts
	}
	filtered := make([]any, 0, len(alerts))
	for _, alert := range alerts {
		alertMap, ok := alert.(map[string]any)
		if !ok {
			continue
		}
		labels, _ := alertMap["labels"].(map[string]any)
		name, _ := labels["cluster"].(string)
		if clusterMatches(name, cluster, re) {
			filtered = append(filtered, alert)
		}
	}
	return filtered
}

func clusterMatches(name, cluster string, re *regexp.Regexp) bool {
	switch {
	case cluster != "":
		return name == cluster
	case re != nil:
		loc := re.FindStringIndex(name)
		return len(loc) == 2 && loc[0] == 0 && loc[1] == len(name)
	default:
		return true
	}
}

// checkClusterExists verifies that at least one time series exists for the given cluster
func checkClusterExists(config auth.TSDBConfig, cluster, clusterMatch string) (*mcp.CallToolResult, error) {
	if cluster == "" && clusterMatch == "" {
		return nil, nil
	}

	existQuery := injectFilters("cluster_new_status", parsedLabelFilter)
	existQuery = applyClusterFilter(existQuery, cluster, clusterMatch)
	existValues := url.Values{}
	existValues.Set("query", existQuery)
	existResp, err := executeTSDBQuery(config, config.URL+"/api/v1/query", existValues)
	if err != nil {
		return nil, fmt.Errorf("cluster existence check failed: %w", err)
	}
	resultSlice, _ := existResp.Data.Result.([]any)

	if len(resultSlice) > 0 {
		return nil, nil
	}

	var clusterList string
	activeValues := url.Values{}
	activeValues.Set("query", injectFilters("cluster_new_status", parsedLabelFilter))
	if activeResp, activeErr := executeTSDBQuery(config, config.URL+"/api/v1/query", activeValues); activeErr == nil {
		names := extractClusterNames(activeResp.Data.Result)
		if len(names) > 0 {
			sb := strings.Builder{}
			for _, c := range names {
				sb.WriteString("\n- ")
				sb.WriteString(c)
			}
			clusterList = fmt.Sprintf("\n\n**Active clusters (%d):**%s", len(names), sb.String())
		}
	}

	var msg string
	if cluster != "" {
		msg = fmt.Sprintf("❌ **Cluster %q not found** in the connected TSDB.\n\nNo metrics with `cluster=%q` exist. Check the cluster name — it may differ from the poller name.%s", cluster, cluster, clusterList)
	} else {
		msg = fmt.Sprintf("❌ **No clusters matched pattern %#q** in the connected TSDB.\n\nNo metrics with `cluster=~%q` exist.%s", clusterMatch, clusterMatch, clusterList)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}, nil
}

// parseSelector parses a raw selector string like `job="harvest"` into a slice
// of LabelFilter values. Returns nil if the selector is empty or not valid PromQL.
func parseSelector(selector string) []metricsql.LabelFilter {
	if selector == "" {
		return nil
	}
	selectorExpr, err := metricsql.Parse("{" + selector + "}")
	if err != nil {
		return nil
	}
	selectorMetric, ok := selectorExpr.(*metricsql.MetricExpr)
	if !ok || len(selectorMetric.LabelFilterss) == 0 {
		return nil
	}
	var filters []metricsql.LabelFilter
	for _, lf := range selectorMetric.LabelFilterss[0] {
		if lf.Label != "__name__" {
			filters = append(filters, lf)
		}
	}
	return filters
}

// applyClusterFilter injects a cluster label matcher into a PromQL query expression.
// When neither cluster nor clusterMatch is set the query is returned unchanged.
func applyClusterFilter(query, cluster, clusterMatch string) string {
	var filters []metricsql.LabelFilter
	switch {
	case cluster != "":
		filters = []metricsql.LabelFilter{{Label: "cluster", Value: cluster}}
	case clusterMatch != "":
		filters = []metricsql.LabelFilter{{Label: "cluster", Value: clusterMatch, IsRegexp: true}}
	default:
		return query
	}
	return injectFilters(query, filters)
}

// injectFilters appends the given filters into every MetricExpr in a PromQL query.
// Returns the query unchanged if filters is empty or the query cannot be parsed.
func injectFilters(query string, filters []metricsql.LabelFilter) string {
	if len(filters) == 0 {
		return query
	}
	expr, err := metricsql.Parse(query)
	if err != nil {
		return query
	}
	metricsql.VisitAll(expr, func(node metricsql.Expr) {
		me, ok := node.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		if len(me.LabelFilterss) == 0 {
			me.LabelFilterss = [][]metricsql.LabelFilter{append([]metricsql.LabelFilter{}, filters...)}
		} else {
			for i := range me.LabelFilterss {
				me.LabelFilterss[i] = append(me.LabelFilterss[i], filters...)
			}
		}
	})
	return string(expr.AppendString(nil))
}

func InfrastructureHealth(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.InfrastructureHealthRequest) (*mcp.CallToolResult, any, error) {
	args.Cluster = strings.TrimSpace(args.Cluster)
	args.ClusterMatch = strings.TrimSpace(args.ClusterMatch)
	if strings.ContainsAny(args.Cluster, `"\`) {
		msg := fmt.Sprintf("invalid cluster filter value %q: must not contain '\"' or '\\'", args.Cluster)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}
	if strings.Contains(args.ClusterMatch, `"`) {
		msg := fmt.Sprintf("invalid cluster_match filter value %q: must not contain '\"'", args.ClusterMatch)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}

	if args.ClusterMatch != "" {
		if _, err := regexp.Compile(args.ClusterMatch); err != nil {
			msg := fmt.Sprintf("invalid cluster_match regex %q: %v", args.ClusterMatch, err)
			return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
		}
	}

	healthReport := strings.Builder{}
	var report string

	header := "## ONTAP Infrastructure Health Report"
	switch {
	case args.Cluster != "":
		header += " (cluster: " + args.Cluster + ")"
	case args.ClusterMatch != "":
		header += " (cluster_match: " + args.ClusterMatch + ")"
	}
	healthReport.WriteString(header + "\n\n")
	issuesFound := false

	// Health checks to perform
	healthChecks := []struct {
		name        string
		query       string
		description string
		critical    bool
	}{
		{"Cluster Status", "cluster_new_status != 1", "Clusters not in healthy state", true},
		{"Node Status", "node_new_status != 1", "Nodes not online", true},
		{"Aggregate Status", "aggr_new_status != 1", "Aggregates not online", true},
		{"Volume Status", "volume_new_status != 1", "Volumes not online", false},
		{"Full Volumes", "volume_size_used_percent == 100", "Volumes at 100% capacity", true},
		{"High Volume Usage", "volume_size_used_percent > 95", "Volumes over 95% capacity", false},
		{"High Aggregate Inode Usage", "aggr_inode_used_percent > 90", "Aggregates over 90% inode capacity", false},
		{"Health Alerts", "{__name__=~\"health_.*\"}", "Active health alerts", true},
		// Hardware & environmental
		{"Disk Status", "disk_new_status != 1", "Disks not online or failed", true},
		{"Shelf Status", "shelf_new_status != 1", "Disk shelves not online", true},
		{"FRU Status", "fru_status != 1", "Field-replaceable units (fans, PSUs) in non-ok state", false},
		{"Environmental Sensors", "environment_sensor_status != 1", "Environmental sensors (temperature, voltage, fan) out of normal range", false},
		// Aggregate space capacity
		{"Critical Aggregate Space", "aggr_space_physical_used_percent > 95", "Aggregates over 95% physical space used", true},
		{"High Aggregate Space", "aggr_space_physical_used_percent > 85", "Aggregates over 85% physical space used", false},
		// Data protection
		{"SnapMirror Lag Critical", "snapmirror_lag_time > 86400", "SnapMirror relationships with lag > 24 hours (DR at risk)", true},
		// Network
		{"LIF Receive Errors", "lif_recv_errors > 0", "Logical interfaces with receive errors", false},
		{"LIF Send Errors", "lif_sent_errors > 0", "Logical interfaces with send errors", false},
		{"Switch Port Status", "ethernet_switch_port_new_status != 1", "Ethernet switch ports not online", true},
		// Licensing
		{"License Entitlement Risk", `license_labels{entitlement_risk="high"}`, "Licenses with high entitlement risk", true},
		{"License Compliance", `license_labels{compliance_state!="compliant"}`, "Licenses not in compliant state", false},
		{"License Capacity", "license_capacity_used_percent > 90", "Licenses over 90% capacity used", false},
		// SAN
		{"LUN Status", "lun_new_status != 1", "LUNs not online", true},
		// Cluster subsystems & SVMs
		{"Cluster Subsystem Status", "cluster_subsystem_new_status != 1", "Cluster subsystems not healthy", true},
		{"SVM Status", "svm_new_status != 1", "SVMs not running", true},
	}

	config := resolveTSDBConfig(args.TSDBOverride)

	if notFound, err := checkClusterExists(config, args.Cluster, args.ClusterMatch); err != nil {
		return nil, nil, err
	} else if notFound != nil {
		return notFound, nil, nil
	}

	for _, check := range healthChecks {
		queryURL := config.URL + "/api/v1/query"
		urlValues := url.Values{}
		filteredQuery := injectFilters(check.query, parsedLabelFilter)
		filteredQuery = applyClusterFilter(filteredQuery, args.Cluster, args.ClusterMatch)
		urlValues.Set("query", filteredQuery)

		// Debug logging for infrastructure health check query
		logger.Debug("Executing infrastructure health check",
			slog.String("check_name", check.name),
			slog.String("query", filteredQuery),
			slog.String("url", queryURL))

		promResp, err := executeTSDBQuery(config, queryURL, urlValues)
		if err != nil {
			fmt.Fprintf(&healthReport, "❌ **%s**: Error querying - %v\n", check.name, err)
			continue
		}

		// Check if there are any results
		if resultSlice, ok := promResp.Data.Result.([]any); ok && len(resultSlice) > 0 {
			issuesFound = true
			icon := "⚠️"
			if check.critical {
				icon = "🚨"
			}

			fmt.Fprintf(&healthReport, "%s **%s**: %d issues found - %s\n", icon, check.name, len(resultSlice), check.description)

			// Add details if requested
			if args.IncludeDetails {
				healthReport.WriteString("   Details:\n")
				for i, result := range resultSlice {
					if i >= 5 { // Limit to first 5 for readability
						fmt.Fprintf(&healthReport, "   ... and %d more\n", len(resultSlice)-5)
						break
					}
					if resultMap, ok := result.(map[string]any); ok {
						if metric, ok := resultMap["metric"].(map[string]any); ok {
							name := extractIdentifiers(metric)
							fmt.Fprintf(&healthReport, "   - %s\n", name)
						}
					}
				}
			}
		} else {
			fmt.Fprintf(&healthReport, "✅ **%s**: No issues found\n", check.name)
		}
	}

	// Summary
	if issuesFound {
		report = "🚨 **HEALTH ISSUES DETECTED** 🚨\n\n" + healthReport.String() +
			"\n**Recommendation**: Review and address the issues above, prioritizing critical (🚨) alerts.\n\n" +
			"**Health Monitoring Context**: \n" +
			"- Status metrics (*_new_status): 1 = healthy/online, 0 = unhealthy/offline. Covers cluster, node, aggr, volume, disk, shelf, lun, cluster subsystem, SVM, ethernet switch port\n" +
			"- Health metrics (health_*): Any value ≥ 1 indicates an active alert or issue\n" +
			"- FRU/sensor metrics (fru_status, environment_sensor_status): 1 = ok/normal, 0 = degraded/abnormal\n" +
			"- Capacity metrics: volume_size_used_percent (per-volume), aggr_inode_used_percent (inode exhaustion), aggr_space_physical_used_percent (aggregate space)\n" +
			"- Data protection: snapmirror_lag_time in seconds (>86400 = >24h lag, DR risk)\n" +
			"- Network: lif_recv_errors / lif_sent_errors (non-zero = active errors), ethernet_switch_port_new_status\n" +
			"- Licensing: license_capacity_used_percent (>90% = approaching limit)\n"
	} else {
		report = "✅ **ALL SYSTEMS HEALTHY** ✅\n\n" + healthReport.String() +
			"\n**Status**: Your ONTAP infrastructure appears to be operating normally.\n"
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: report},
		},
	}, nil, nil
}

func extractClusterNames(result any) []string {
	resultSlice, ok := result.([]any)
	if !ok {
		return nil
	}
	seen := make(map[string]struct{}, len(resultSlice))
	var names []string
	for _, r := range resultSlice {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		metric, ok := rm["metric"].(map[string]any)
		if !ok {
			continue
		}
		c, ok := metric["cluster"].(string)
		if !ok || c == "" {
			continue
		}
		if _, dup := seen[c]; !dup {
			seen[c] = struct{}{}
			names = append(names, c)
		}
	}
	sort.Strings(names)
	return names
}

func extractIdentifiers(metric map[string]any) string {
	var identifiers []string

	if cluster, ok := metric["cluster"].(string); ok {
		identifiers = append(identifiers, "cluster:"+cluster)
	}
	if node, ok := metric["node"].(string); ok {
		identifiers = append(identifiers, "node:"+node)
	}
	if svm, ok := metric["svm"].(string); ok {
		identifiers = append(identifiers, "svm:"+svm)
	}
	if volume, ok := metric["volume"].(string); ok {
		identifiers = append(identifiers, "volume:"+volume)
	}
	if aggr, ok := metric["aggr"].(string); ok {
		identifiers = append(identifiers, "aggr:"+aggr)
	}
	if disk, ok := metric["disk"].(string); ok {
		identifiers = append(identifiers, "disk:"+disk)
	}
	if shelf, ok := metric["shelf"].(string); ok {
		identifiers = append(identifiers, "shelf:"+shelf)
	}
	if lif, ok := metric["lif"].(string); ok {
		identifiers = append(identifiers, "lif:"+lif)
	}
	if lun, ok := metric["lun"].(string); ok {
		identifiers = append(identifiers, "lun:"+lun)
	}
	if port, ok := metric["port"].(string); ok {
		identifiers = append(identifiers, "port:"+port)
	}
	if srcVol, ok := metric["source_volume"].(string); ok {
		identifiers = append(identifiers, "source_volume:"+srcVol)
	}
	if destVol, ok := metric["destination_volume"].(string); ok {
		identifiers = append(identifiers, "destination_volume:"+destVol)
	}
	if subsystem, ok := metric["subsystem"].(string); ok {
		identifiers = append(identifiers, "subsystem:"+subsystem)
	}
	if license, ok := metric["license"].(string); ok {
		identifiers = append(identifiers, "license:"+license)
	}
	if severity, ok := metric["severity"].(string); ok {
		identifiers = append(identifiers, "severity:"+severity)
	}

	if len(identifiers) == 0 {
		return "unknown"
	}
	return strings.Join(identifiers, " ")
}

// getResourcePath returns path to a resource, trying common locations
func getResourcePath(resource string) string {
	paths := []string{
		filepath.Join("..", resource),        // From mcp/bin directory
		filepath.Join("..", "mcp", resource), // From harvest/bin
		filepath.Join("..", "..", resource),  // From mcp/cmd/server
		resource,                             // From mcp root or container
	}

	executable, err := os.Executable()
	if err != nil {
		logger.Error("failed to get executable path", slogx.Err(err))
		return resource
	}

	for _, path := range paths {
		fullPath := filepath.Join(executable, path)

		if _, err := os.Stat(fullPath); err == nil {
			return fullPath
		}
	}

	return resource
}

// validateTSDBConnection tests the connection to the time-series database (Prometheus/VictoriaMetrics)
// Retries 5 times with 10 second delay between attempts
func validateTSDBConnection(ctx context.Context, config auth.TSDBConfig) error {
	const maxRetries = 5
	const retryDelay = 10 * time.Second

	buildInfoURL := config.URL + "/api/v1/status/buildinfo"
	logger.Info("validating time-series database connection", slog.String("url", config.URL))

	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryDelay):
			}
			logger.Info("retrying connection", slog.Int("attempt", attempt))
		}

		resp, err := auth.MakeRequest(config, buildInfoURL)
		if err != nil {
			lastErr = fmt.Errorf("time-series database connection attempt failed: %w", err)
			continue
		}

		statusCode := resp.StatusCode
		_ = resp.Body.Close()

		if statusCode < 200 || statusCode >= 300 {
			lastErr = fmt.Errorf("time-series database returned HTTP %d", statusCode)
			continue
		}

		logger.Info("connection validated successfully", slog.Int("attempts", attempt))
		return nil
	}

	return fmt.Errorf("time-series database connection validation failed after %d attempts: %w", maxRetries, lastErr)
}

var rootCmd = &cobra.Command{
	Use:   "harvest-mcp",
	Short: "NetApp Harvest MCP Server - Model Context Protocol server for time-series metrics",
	Long: `NetApp Harvest MCP Server

A Model Context Protocol (MCP) server that provides access to Prometheus and VictoriaMetrics 
time-series data for ONTAP infrastructure monitoring and analysis.

Use "harvest-mcp start" to start the MCP server.

` + envVarHelpText,
}

// Command-line flags
var (
	httpMode  bool
	httpPort  int
	httpHost  string
	stateless bool
)

func init() {
	// Add flags to the start command
	startCmd.Flags().BoolVar(&httpMode, "http", false, "Enable HTTP transport mode (default: stdio)")
	startCmd.Flags().IntVar(&httpPort, "port", 8080, "Port for HTTP transport (default: 8080)")
	startCmd.Flags().StringVar(&httpHost, "host", "localhost", "Host for HTTP transport (default: localhost)")
	startCmd.Flags().BoolVar(&stateless, "stateless", false, "Keep no MCP sessions for HTTP transport (recommended behind proxies and gateways). GET (SSE stream) and DELETE return 405")
}

// startCmd represents the start command
var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the MCP server",
	Long: `Start the NetApp Harvest MCP Server.

This command starts the Model Context Protocol (MCP) server that provides access to 
Prometheus and VictoriaMetrics time-series data for ONTAP infrastructure monitoring 
and analysis.

` + envVarHelpText,
	Run: runMcpServer,
}

func runMcpServer(_ *cobra.Command, _ []string) {
	logger.Info("starting harvest mcp server", slog.String("version", version.Info()))

	tsdbURL := os.Getenv("HARVEST_TSDB_URL")
	if tsdbURL == "" {
		logger.Error("HARVEST_TSDB_URL environment variable is required but not set")
		logger.Error("Please set HARVEST_TSDB_URL to point to your Prometheus/VictoriaMetrics server")
		os.Exit(1)
	}

	tsdbConfig = auth.GetTSDBConfig()

	if tsdbConfig.LabelFilter != "" {
		parsedLabelFilter = parseSelector(tsdbConfig.LabelFilter)
		if parsedLabelFilter == nil {
			logger.Error("invalid HARVEST_TSDB_LABEL_FILTER: not a valid PromQL label selector",
				slog.String("value", tsdbConfig.LabelFilter),
				slog.String("example", `job="harvest"`))
			os.Exit(1)
		}
		logger.Info("label filter active", slog.String("filter", tsdbConfig.LabelFilter))
	}

	logger.Info("server configuration",
		slog.String("tsdb_url", tsdbConfig.URL),
		slog.String("auth_type", string(tsdbConfig.Auth.Type)),
		slog.Bool("username_set", tsdbConfig.Auth.Username != ""),
		slog.Bool("password_set", tsdbConfig.Auth.Password != ""))

	var opts *mcp.StreamableHTTPOptions
	if httpMode {
		var err error
		if opts, err = streamableOptions(stateless); err != nil {
			logger.Error("invalid session timeout", slog.Any("error", err))
			os.Exit(1)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := validateTSDBConnection(ctx, tsdbConfig); err != nil {
		logger.Error("failed to connect to time-series database server",
			slogx.Err(err),
			slog.String("url", tsdbConfig.URL))
		logger.Error("please verify HARVEST_TSDB_URL and authentication settings")
		os.Exit(1) //nolint:gocritic
	}

	server := createMCPServer()

	if httpMode {
		runHTTPServer(server, opts)
	} else {
		runStdioServer(server)
	}
}

func createMCPServer() *mcp.Server {
	instructions := "IMPORTANT:" + descriptions.Instructions

	server := mcp.NewServer(&mcp.Implementation{Name: AppName, Version: version.Info()}, &mcp.ServerOptions{
		Instructions: instructions,
	})

	metricDescriptions = loader.LoadMetricDescriptions(getResourcePath("metadata"), logger)

	addTool(server, "get_metric_description", descriptions.GetMetricDescriptionDesc, readOnlyLocalToolAnnotations, GetMetricDescription)
	addTool(server, "search_metrics", descriptions.SearchMetricsDesc, readOnlyLocalToolAnnotations, SearchMetrics)
	addTool(server, "metrics_query", descriptions.MetricsQueryDesc, readOnlyRemoteToolAnnotations, MetricsQuery)
	addTool(server, "metrics_range_query", descriptions.MetricsRangeQueryDesc, readOnlyRemoteToolAnnotations, MetricsRangeQuery)
	addTool(server, "list_metrics", descriptions.ListMetricsDesc, readOnlyRemoteToolAnnotations, ListMetrics)
	addTool(server, "get_active_alerts", descriptions.GetActiveAlertsDesc, readOnlyRemoteToolAnnotations, GetActiveAlerts)
	addTool(server, "infrastructure_health", descriptions.InfrastructureHealthDesc, readOnlyRemoteToolAnnotations, InfrastructureHealth)
	addTool(server, "list_label_values", descriptions.ListLabelValuesDesc, readOnlyRemoteToolAnnotations, ListLabelValues)
	addTool(server, "list_all_label_names", descriptions.ListAllLabelNamesDesc, readOnlyRemoteToolAnnotations, ListAllLabelNames)
	addTool(server, "get_response_format_template", descriptions.GetResponseFormatTemplateDesc, readOnlyLocalToolAnnotations, GetResponseFormatTemplate)

	// Initialize rule manager
	var err error
	ruleManager, err = rules.NewRuleManager(logger)
	if err != nil {
		logger.Warn("failed to initialize rule manager", slogx.Err(err))
		logger.Info("rule management tools will be disabled - see environment configuration")
	} else {
		// Add rule management tools
		addTool(server, "list_alert_rules", descriptions.ListAlertRulesDesc, readOnlyLocalToolAnnotations, ListAlertRules)
		addTool(server, "create_alert_rule", "Create a new Prometheus alert rule in the appropriate file (alert_rules.yml or ems_alert_rules.yml)", destructiveMutationToolAnnotations, CreateAlertRule)
		addTool(server, "update_alert_rule", "Update an existing Prometheus alert rule", destructiveMutationToolAnnotations, UpdateAlertRule)
		addTool(server, "delete_alert_rule", "Delete a Prometheus alert rule", destructiveMutationToolAnnotations, DeleteAlertRule)
		addTool(server, "validate_alert_syntax", "Validate the syntax of a PromQL expression for an alert rule", readOnlyLocalToolAnnotations, ValidateAlertSyntax)
		addTool(server, "reload_prometheus_rules", "Manually trigger a Prometheus configuration reload to apply rule changes", destructiveMutationToolAnnotations, ReloadPrometheusRules)
		addTool(server, "get_rules_config_help", "Get help and documentation for configuring the rules management system", readOnlyLocalToolAnnotations, GetRulesConfigHelp)
	}

	promptDefinitions, err := loader.LoadPromptDefinitions(getResourcePath("prompts"), logger)
	if err != nil {
		logger.Error("failed to load prompt definitions", slogx.Err(err))
	}

	for _, promptDef := range promptDefinitions {
		content := promptDef.Content
		server.AddPrompt(
			&mcp.Prompt{
				Name:        promptDef.Name,
				Title:       promptDef.Title,
				Description: promptDef.Description,
			},
			func(_ context.Context, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				return &mcp.GetPromptResult{
					Messages: []*mcp.PromptMessage{
						{
							Role: "user",
							Content: &mcp.TextContent{
								Text: content,
							},
						},
					},
				}, nil
			},
		)
	}

	if len(promptDefinitions) == 0 {
		logger.Warn("no prompts loaded - MCP server will run without prompts")
	} else {
		logger.Info("registered prompts", slog.Int("count", len(promptDefinitions)))
	}

	return server
}

func runStdioServer(server *mcp.Server) {
	logger.Info("starting MCP server over stdio transport")
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		logger.Error("mcp server failed to start", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

const defaultSessionTimeout = 24 * time.Hour

// sessionTimeout returns how long an HTTP session may stay idle before it is closed.
// Clients and gateways that never DELETE their sessions would otherwise leak one per connect.
func sessionTimeout() (time.Duration, error) {
	s := os.Getenv("HARVEST_MCP_SESSION_TIMEOUT")
	if s == "" {
		return defaultSessionTimeout, nil
	}
	timeout, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("HARVEST_MCP_SESSION_TIMEOUT: %w", err)
	}
	if timeout < 0 {
		return 0, fmt.Errorf("HARVEST_MCP_SESSION_TIMEOUT must be 0 (disabled) or positive, got %s", timeout)
	}
	return timeout, nil
}

func streamableOptions(stateless bool) (*mcp.StreamableHTTPOptions, error) {
	timeout, err := sessionTimeout()
	if err != nil {
		return nil, err
	}
	if stateless {
		return &mcp.StreamableHTTPOptions{Stateless: true}, nil
	}
	return &mcp.StreamableHTTPOptions{SessionTimeout: timeout}, nil
}

func runHTTPServer(server *mcp.Server, opts *mcp.StreamableHTTPOptions) {
	address := httpHost + ":" + strconv.Itoa(httpPort)
	logger.Info("starting MCP server over HTTP transport",
		slog.String("address", address),
		slog.String("host", httpHost),
		slog.Int("port", httpPort))

	// Health check endpoint
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})

	switch {
	case opts.Stateless:
		logger.Info("MCP server is running in stateless mode; no MCP sessions are kept")
	case opts.SessionTimeout > 0:
		logger.Info("idle MCP sessions will be closed", slog.Duration("session_timeout", opts.SessionTimeout))
	default:
		logger.Warn("session timeout is 0 (disabled); idle MCP sessions are never closed")
	}

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, opts)

	wrappedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip MCP handler for health endpoint
		if r.URL.Path == "/health" {
			http.DefaultServeMux.ServeHTTP(w, r)
			return
		}

		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Mcp-Protocol-Version, Mcp-Session-Id")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		handler.ServeHTTP(w, r)
	})

	logger.Info("MCP server endpoint available", slog.String("url", "http://"+address))
	logger.Info("Server ready to accept connections")

	httpServer := &http.Server{
		Addr:              address,
		Handler:           newHTTPHandler(server, nil),
		ReadHeaderTimeout: 60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if err := httpServer.ListenAndServe(); err != nil {
		logger.Error("http server failed to start", slog.String("error", err.Error()))
		os.Exit(1)
	}
	logger.Info("mcp server shutdown gracefully")
}

// newHTTPHandler routes /health and the MCP endpoint, which serves every
// other path, and rejects cross-origin browser requests to both. opts are
// passed to the MCP handler unchanged; nil uses the SDK defaults.
func newHTTPHandler(server *mcp.Server, opts *mcp.StreamableHTTPOptions) http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, opts)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", health)
	mux.Handle("/", mcpHandler)
	return crossOriginProtection().Handler(mux)
}

// health answers GET and HEAD. It checks the method itself because a
// "GET /health" pattern would send other methods to the MCP handler at "/".
func health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// crossOriginProtection rejects cross-origin requests from browsers. Without
// it, any web page the user opens could POST to this server, for example to
// localhost, and call tools that query metrics or change alert rules. MCP
// clients are not browsers: they send neither Sec-Fetch-Site nor Origin, so
// they are unaffected. GET, HEAD, and OPTIONS are always allowed; none of them
// changes state here.
func crossOriginProtection() *http.CrossOriginProtection {
	protection := http.NewCrossOriginProtection()
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.Warn("rejected cross-origin browser request",
			slog.String("method", r.Method),
			slog.String("origin", r.Header.Get("Origin")),
			slog.String("sec_fetch_site", r.Header.Get("Sec-Fetch-Site")),
			slog.String("remote_addr", r.RemoteAddr))
		http.Error(w, "Forbidden: cross-origin requests are not allowed", http.StatusForbidden)
	}))
	return protection
}

func GetMetricDescription(_ context.Context, _ *mcp.CallToolRequest, params mcptypes.GetMetricDescriptionRequest) (*mcp.CallToolResult, any, error) {
	if len(metricDescriptions) == 0 {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Metadata not available. Please ensure metadata files are generated and accessible."},
			},
			IsError: true,
		}, nil, nil
	}

	if params.MetricName == "" {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "MetricName parameter is required"},
			},
			IsError: true,
		}, nil, nil
	}

	description, found := metricDescriptions[params.MetricName]
	if !found {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "No metadata found for metric: " + params.MetricName},
			},
		}, nil, nil
	}

	responseText := fmt.Sprintf("**Metric:** %s\n\n**Description:** %s", params.MetricName, description)

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: responseText},
		},
	}, nil, nil
}

func SearchMetrics(_ context.Context, _ *mcp.CallToolRequest, params mcptypes.SearchMetricsRequest) (*mcp.CallToolResult, any, error) {
	if len(metricDescriptions) == 0 {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Metadata not available. Please ensure metadata files are generated and accessible."},
			},
			IsError: true,
		}, nil, nil
	}

	if params.Pattern == "" {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Pattern parameter is required"},
			},
			IsError: true,
		}, nil, nil
	}

	pattern := strings.ToLower(params.Pattern)
	var matches []struct {
		name        string
		description string
	}

	for metricName, description := range metricDescriptions {
		if strings.Contains(strings.ToLower(metricName), pattern) ||
			strings.Contains(strings.ToLower(description), pattern) {
			matches = append(matches, struct {
				name        string
				description string
			}{metricName, description})
		}
	}

	if len(matches) == 0 {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "No metrics found matching pattern: " + params.Pattern},
			},
		}, nil, nil
	}

	var responseBuilder strings.Builder
	fmt.Fprintf(&responseBuilder, "Found %d metrics matching pattern '%s':\n\n", len(matches), params.Pattern)

	for i, match := range matches {
		if i > 0 {
			responseBuilder.WriteString("\n---\n\n")
		}
		fmt.Fprintf(&responseBuilder, "**%s**\n%s", match.name, match.description)
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: responseBuilder.String()},
		},
	}, nil, nil
}

func GetResponseFormatTemplate(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: descriptions.CoreResponseFormat},
		},
	}, nil, nil
}

func ListAlertRules(_ context.Context, _ *mcp.CallToolRequest, args mcptypes.ListAlertRulesRequest) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	args.Cluster = strings.TrimSpace(args.Cluster)
	args.ClusterMatch = strings.TrimSpace(args.ClusterMatch)

	if strings.ContainsAny(args.Cluster, `"\`) {
		msg := fmt.Sprintf("invalid cluster filter value %q: must not contain '\"' or '\\'", args.Cluster)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}
	if strings.Contains(args.ClusterMatch, `"`) {
		msg := fmt.Sprintf("invalid cluster_match filter value %q: must not contain '\"'", args.ClusterMatch)
		return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
	}

	var clusterRe *regexp.Regexp
	if args.ClusterMatch != "" {
		var err error
		clusterRe, err = regexp.Compile(args.ClusterMatch)
		if err != nil {
			msg := fmt.Sprintf("invalid cluster_match regex %q: %v", args.ClusterMatch, err)
			return handleValidationError(msg), nil, fmt.Errorf("%s", msg)
		}
	}

	response, err := ruleManager.ListRules()
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error listing rules: %v", err)},
			},
		}, nil, nil
	}

	filteredAlertRules := filterRulesByCluster(response.AlertRules, args.Cluster, clusterRe)
	filteredEMSRules := filterRulesByCluster(response.EMSRules, args.Cluster, clusterRe)
	filteredTotal := len(filteredAlertRules) + len(filteredEMSRules)

	var builder strings.Builder
	builder.WriteString("**Alert Rules Summary**\n")

	if args.Cluster != "" {
		fmt.Fprintf(&builder, "_Filtered by cluster: %q_\n", args.Cluster)
	} else if args.ClusterMatch != "" {
		fmt.Fprintf(&builder, "_Filtered by cluster_match: %q_\n", args.ClusterMatch)
	}

	fmt.Fprintf(&builder, "Total Rules: %d\n", filteredTotal)
	fmt.Fprintf(&builder, "Last Modified: %s\n\n", response.LastModified)

	if len(filteredAlertRules) > 0 {
		builder.WriteString("**Standard Alert Rules (alert_rules.yml):**\n")
		for _, rule := range filteredAlertRules {
			fmt.Fprintf(&builder, "- **%s**\n", rule.Alert)
			fmt.Fprintf(&builder, "  Expression: `%s`\n", rule.Expr)
			if rule.For != "" {
				fmt.Fprintf(&builder, "  Duration: %s\n", rule.For)
			}
			if severity, ok := rule.Labels["severity"]; ok {
				fmt.Fprintf(&builder, "  Severity: %s\n", severity)
			}
			if summary, ok := rule.Annotations["summary"]; ok {
				fmt.Fprintf(&builder, "  Summary: %s\n", summary)
			}
			builder.WriteString("\n")
		}
	}

	if len(filteredEMSRules) > 0 {
		builder.WriteString("**EMS Alert Rules (ems_alert_rules.yml):**\n")
		for _, rule := range filteredEMSRules {
			fmt.Fprintf(&builder, "- **%s**\n", rule.Alert)
			fmt.Fprintf(&builder, "  Expression: `%s`\n", rule.Expr)
			if rule.For != "" {
				fmt.Fprintf(&builder, "  Duration: %s\n", rule.For)
			}
			if severity, ok := rule.Labels["severity"]; ok {
				fmt.Fprintf(&builder, "  Severity: %s\n", severity)
			}
			if summary, ok := rule.Annotations["summary"]; ok {
				fmt.Fprintf(&builder, "  Summary: %s\n", summary)
			}
			builder.WriteString("\n")
		}
	}

	if filteredTotal == 0 {
		if args.Cluster != "" || args.ClusterMatch != "" {
			builder.WriteString("No alert rules found matching the cluster filter.")
		} else {
			builder.WriteString("No alert rules found.")
		}
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: builder.String()},
		},
	}, response, nil
}

// filterRulesByCluster returns only rules whose Expr contains the cluster name.
// as a substring, or whose labels["cluster"] matches.
// If both cluster and clusterRe are empty/nil, all rules are returned unchanged.
func filterRulesByCluster(ruleList []rules.RuleInfo, cluster string, re *regexp.Regexp) []rules.RuleInfo {
	if cluster == "" && re == nil {
		return ruleList
	}
	filtered := make([]rules.RuleInfo, 0, len(ruleList))
	for _, rule := range ruleList {
		if ruleMatchesCluster(rule, cluster, re) {
			filtered = append(filtered, rule)
		}
	}
	return filtered
}

// ruleMatchesCluster checks if a rule references the given cluster in its expr
// (substring match) or in its labels["cluster"] field.
func ruleMatchesCluster(rule rules.RuleInfo, cluster string, re *regexp.Regexp) bool {
	// candidates to check: the expr string and labels["cluster"]
	exprValue := rule.Expr
	labelValue := rule.Labels["cluster"]

	switch {
	case cluster != "":
		return strings.Contains(exprValue, cluster) || labelValue == cluster
	case re != nil:
		return re.MatchString(exprValue) || re.MatchString(labelValue)
	default:
		return true
	}
}

func CreateAlertRule(_ context.Context, _ *mcp.CallToolRequest, params rules.CreateRuleRequest) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	err := ruleManager.CreateRule(&params)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error creating rule: %v", err)},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("Successfully created alert rule '%s'", params.RuleName)},
		},
	}, nil, nil
}

func UpdateAlertRule(_ context.Context, _ *mcp.CallToolRequest, params rules.UpdateRuleRequest) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	err := ruleManager.UpdateRule(&params)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error updating rule: %v", err)},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("Successfully updated alert rule '%s'", params.RuleName)},
		},
	}, nil, nil
}

func DeleteAlertRule(_ context.Context, _ *mcp.CallToolRequest, params rules.DeleteRuleRequest) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	err := ruleManager.DeleteRule(&params)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error deleting rule: %v", err)},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("Successfully deleted alert rule '%s'", params.RuleName)},
		},
	}, nil, nil
}

func ValidateAlertSyntax(_ context.Context, _ *mcp.CallToolRequest, params rules.ValidateRuleRequest) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	err := ruleManager.ValidateRule(&params)
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Validation failed: %v", err)},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: fmt.Sprintf("Rule '%s' with expression '%s' is valid", params.RuleName, params.Expression)},
		},
	}, nil, nil
}

func ReloadPrometheusRules(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	if ruleManager == nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Rule management is not available. Please configure HARVEST_RULES_PATH environment variable."},
			},
		}, nil, nil
	}

	err := ruleManager.ReloadPrometheus()
	if err != nil {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Error reloading Prometheus: %v\n\n%s", err, ruleManager.GetReloadInstructions())},
			},
		}, nil, nil
	}

	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "Successfully triggered Prometheus configuration reload"},
		},
	}, nil, nil
}

func GetRulesConfigHelp(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: envVarHelpText},
		},
	}, nil, nil
}

func main() {
	auth.SetLogger(logger)
	// Add version command
	rootCmd.AddCommand(version.Cmd())
	// Add start command
	rootCmd.AddCommand(startCmd)

	rootCmd.Version = version.String()
	rootCmd.SetVersionTemplate(version.String())

	cobra.CheckErr(rootCmd.Execute())
}
