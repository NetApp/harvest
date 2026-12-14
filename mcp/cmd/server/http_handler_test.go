package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	toolCallBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{}}}`
	// A JSON-RPC batch that initializes a stateful session and calls a tool in
	// one request, so the caller never needs to read the Mcp-Session-Id header.
	batchBody = `[` +
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}},` +
		`{"jsonrpc":"2.0","method":"notifications/initialized"},` +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{}}}` +
		`]`
	crossOriginDenied = "cross-origin requests are not allowed"
)

var crossSite = map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "http://attacker.example"}

// newTestHTTPHandler serves the HTTP routes with an MCP server that has one
// tool, echo. The returned counter counts how many times echo ran. Stateful
// tests pass nil options, as runHTTPServer does.
func newTestHTTPHandler(stateless bool) (http.Handler, *atomic.Int32) {
	calls := &atomic.Int32{}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "echo", Description: "returns ok"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			calls.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo-ok"}}}, nil, nil
		})
	var opts *mcp.StreamableHTTPOptions
	if stateless {
		opts = &mcp.StreamableHTTPOptions{Stateless: true}
	}
	return newHTTPHandler(server, opts), calls
}

func newMCPRequest(body, protocolVersion string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "http://localhost:8080/", strings.NewReader(body))
	req.Host = "localhost:8080"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", protocolVersion)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func TestHTTPHandlerCrossOriginProtection(t *testing.T) {
	tests := []struct {
		name       string
		stateless  bool
		body       string
		version    string
		headers    map[string]string
		wantStatus int
	}{
		{
			name:       "non-browser client is allowed",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			wantStatus: http.StatusOK,
		},
		{
			name:       "same-origin browser request is allowed",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			headers:    map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://localhost:8080"},
			wantStatus: http.StatusOK,
		},
		{
			name:       "cross-site browser request is rejected",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			headers:    crossSite,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "page on another localhost port is rejected",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			headers:    map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://localhost:18999"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "cross-origin request without Sec-Fetch-Site is rejected by Origin",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			headers:    map[string]string{"Origin": "http://attacker.example"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "cross-site simple request with text/plain is rejected",
			stateless:  true,
			body:       toolCallBody,
			version:    "2025-11-25",
			headers:    map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "http://attacker.example", "Content-Type": "text/plain"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "stateful non-browser batch is allowed",
			body:       batchBody,
			version:    "2025-03-26",
			wantStatus: http.StatusOK,
		},
		{
			name:       "stateful cross-site batch is rejected",
			body:       batchBody,
			version:    "2025-03-26",
			headers:    crossSite,
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, calls := newTestHTTPHandler(tt.stateless)
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, newMCPRequest(tt.body, tt.version, tt.headers))

			if resp.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", resp.Code, tt.wantStatus, resp.Body.String())
			}
			if got := resp.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
			}
			wantCalls, wantBody := int32(1), "echo-ok"
			if tt.wantStatus != http.StatusOK {
				wantCalls, wantBody = 0, crossOriginDenied
			}
			if got := calls.Load(); got != wantCalls {
				t.Errorf("echo ran %d times, want %d", got, wantCalls)
			}
			if !strings.Contains(resp.Body.String(), wantBody) {
				t.Errorf("body = %q, want it to contain %q", resp.Body.String(), wantBody)
			}
		})
	}
}

func TestHTTPHandlerSendsNoCORSHeaders(t *testing.T) {
	for _, stateless := range []bool{false, true} {
		handler, _ := newTestHTTPHandler(stateless)
		req := httptest.NewRequest(http.MethodOptions, "http://localhost:8080/", http.NoBody)
		req.Host = "localhost:8080"
		req.Header.Set("Origin", "http://attacker.example")
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		req.Header.Set("Access-Control-Request-Headers", "content-type,mcp-protocol-version")
		resp := httptest.NewRecorder()

		handler.ServeHTTP(resp, req)

		for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers"} {
			if got := resp.Header().Get(h); got != "" {
				t.Errorf("stateless=%v: %s = %q, want none", stateless, h, got)
			}
		}
	}
}

func TestHTTPHandlerHealth(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		headers    map[string]string
		wantStatus int
		wantBody   string
		wantAllow  string
	}{
		{name: "GET is served", method: http.MethodGet, wantStatus: http.StatusOK, wantBody: "OK"},
		{name: "HEAD is served", method: http.MethodHead, wantStatus: http.StatusOK},
		{name: "cross-site GET is served but not readable by the page", method: http.MethodGet, headers: crossSite, wantStatus: http.StatusOK, wantBody: "OK"},
		{name: "POST is not allowed", method: http.MethodPost, wantStatus: http.StatusMethodNotAllowed, wantBody: "Method Not Allowed", wantAllow: "GET, HEAD"},
		{name: "OPTIONS is not allowed", method: http.MethodOptions, wantStatus: http.StatusMethodNotAllowed, wantBody: "Method Not Allowed", wantAllow: "GET, HEAD"},
		{name: "cross-site POST is rejected before routing", method: http.MethodPost, headers: crossSite, wantStatus: http.StatusForbidden, wantBody: crossOriginDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _ := newTestHTTPHandler(false)
			req := httptest.NewRequest(tt.method, "http://localhost:8080/health", http.NoBody)
			req.Host = "localhost:8080"
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			if resp.Code != tt.wantStatus {
				t.Fatalf("%s /health status = %d, want %d; body: %s", tt.method, resp.Code, tt.wantStatus, resp.Body.String())
			}
			if !strings.Contains(resp.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", resp.Body.String(), tt.wantBody)
			}
			if got := resp.Header().Get("Allow"); got != tt.wantAllow {
				t.Errorf("Allow = %q, want %q", got, tt.wantAllow)
			}
			if got := resp.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("Access-Control-Allow-Origin = %q, want none", got)
			}
			if tt.wantStatus == http.StatusOK {
				if got := resp.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
					t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", got)
				}
				if got := resp.Header().Get("X-Content-Type-Options"); got != "nosniff" {
					t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
				}
			}
		})
	}
}
