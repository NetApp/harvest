package rest

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
)

// gjson.ParseBytesNoCopy does not copy, so parsed values point into the response bytes.
// That is only safe while every response is a fresh slice that nothing else writes to.
// This test fails if the client ever pools or reuses response buffers, for example through a sync.Pool.
func TestGetRest_ReturnsFreshSlicePerRequest(t *testing.T) {
	const body = `{"records":[{"name":"vol1"}],"num_records":1}`

	client := &Client{
		client: &http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		})},
		Logger:  slog.Default(),
		baseURL: "https://cluster.example/",
		auth: auth.NewCredentials(&conf.Poller{
			Name:     "test",
			Addr:     "cluster.example",
			Username: "user",
			Password: "pass",
		}, slog.Default()),
	}

	a, err := client.GetRest(nil, "api/storage/volumes")
	assert.Nil(t, err)
	name := gjson.ParseBytesNoCopy(a).Get("records.0.name").String()

	b, err := client.GetRest(nil, "api/storage/volumes")
	assert.Nil(t, err)

	// Overwrite the second response. If both responses shared memory, name would change.
	for i := range b {
		b[i] = 'x'
	}

	assert.Equal(t, name, "vol1")
	assert.Equal(t, string(a), body)
}
