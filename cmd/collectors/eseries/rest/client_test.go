/*
 * Copyright NetApp Inc, 2025 All rights reserved
 */

package rest

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
)

// gjson.ParseBytesNoCopy does not copy, so parsed values point into the response bytes.
// That is only safe while every response is a fresh slice that nothing else writes to.
// This test fails if the client ever pools or reuses response buffers, for example through a sync.Pool.
func TestGetRaw_ReturnsFreshSlicePerRequest(t *testing.T) {
	const body = `[{"label":"vol1"}]`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	client := &Client{
		client:  srv.Client(),
		Logger:  slog.Default(),
		baseURL: srv.URL + "/",
		auth: auth.NewCredentials(&conf.Poller{
			Name:     "test",
			Addr:     "127.0.0.1",
			Username: "admin",
			Password: "secret",
		}, slog.Default()),
		Metadata: &collector.Metadata{},
	}

	_, a, err := client.GetRaw("devmgr/v2/storage-systems/1/volumes")
	assert.Nil(t, err)
	results, err := parseResults(a, srv.URL)
	assert.Nil(t, err)
	label := results[0].Get("label").String()

	_, b, err := client.GetRaw("devmgr/v2/storage-systems/1/volumes")
	assert.Nil(t, err)

	// Overwrite the second response. If both responses shared memory, label would change.
	for i := range b {
		b[i] = 'x'
	}

	assert.Equal(t, label, "vol1")
	assert.Equal(t, string(a), body)
}

func TestClient_normalizeBundleVersion(t *testing.T) {
	client := &Client{
		Logger:   slog.Default(),
		Metadata: &collector.Metadata{},
	}

	tests := []struct {
		name           string
		bundleDisplay  string
		expectedOutput string
	}{
		{
			name:           "NetApp branded with patch and revision",
			bundleDisplay:  "11.70.4R1",
			expectedOutput: "11.70.4",
		},
		{
			name:           "NetApp branded with revision only",
			bundleDisplay:  "11.90.R4",
			expectedOutput: "11.90.0",
		},
		{
			name:           "NetApp branded with GA suffix",
			bundleDisplay:  "12.00GA",
			expectedOutput: "12.00.0",
		},
		{
			name:           "NetApp branded with patch GA",
			bundleDisplay:  "11.30.5GA",
			expectedOutput: "11.30.5",
		},
		{
			name:           "Two component version",
			bundleDisplay:  "11.30",
			expectedOutput: "11.30.0",
		},
		{
			name:           "Patch with R suffix",
			bundleDisplay:  "11.50.3R1",
			expectedOutput: "11.50.3",
		},
		{
			name:           "Patch with P suffix",
			bundleDisplay:  "11.50.3R1P4",
			expectedOutput: "11.50.3",
		},
		{
			name:           "Zero patch version",
			bundleDisplay:  "11.70.0R1",
			expectedOutput: "11.70.0",
		},
		{
			name:           "Non-NetApp branded OEM version",
			bundleDisplay:  "08.74.02.00.005-LEN",
			expectedOutput: "08.74.02",
		},
		{
			name:           "Empty string",
			bundleDisplay:  "",
			expectedOutput: "",
		},
		{
			name:           "Single component",
			bundleDisplay:  "11",
			expectedOutput: "",
		},
		{
			name:           "Version with dot but no patch content",
			bundleDisplay:  "11.70.",
			expectedOutput: "11.70.0",
		},
		{
			name:           "Version with only alphabetic patch",
			bundleDisplay:  "11.70.R4",
			expectedOutput: "11.70.0",
		},
		{
			name:           "Four-component version",
			bundleDisplay:  "12.00.00.9018",
			expectedOutput: "12.00.00",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := client.normalizeVersion(tt.bundleDisplay)
			if result != tt.expectedOutput {
				t.Errorf("normalizeVersion(%q) = %q, want %q",
					tt.bundleDisplay, result, tt.expectedOutput)
			}
		})
	}
}
