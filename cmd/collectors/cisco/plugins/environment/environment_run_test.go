package environment

import (
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

const (
	envCommand = "show environment"
	fanCommand = "show environment fan detail"
)

// newEnvServer answers the two Environment commands. A command listed in reject is rejected with
// code 400 inside an HTTP 500 response, which is how NX-API reports a CLI error.
func newEnvServer(t *testing.T, reject ...string) *httptest.Server {
	t.Helper()
	envData, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show-environment.json")
	assert.Nil(t, err)
	fanData, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show-environment-fan-detail.json")
	assert.Nil(t, err)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.Nil(t, readErr)

		w.Header().Set("Content-Type", "application/json")
		input := gjson.GetBytes(body, "ins_api.input").String()
		if slices.Contains(reject, input) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"` + input + `","code":"400",
				"msg":"CLI execution error","clierror":"% Invalid command at '^' marker.\n"}}}}`))
			return
		}

		var data []byte
		switch input {
		case envCommand:
			data = envData
		case fanCommand:
			data = fanData
		default:
			t.Errorf("unexpected command %q", input)
			return
		}
		_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"` + input + `","code":"200","msg":"Success","body":` +
			string(data) + `}}}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newRunEnvironment(t *testing.T, srv *httptest.Server) *Environment {
	t.Helper()

	addr := strings.TrimPrefix(srv.URL, "https://")
	parentParams := node.NewS("CiscoRest")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("username", "ro")
	parentParams.NewChildS("password", "pw")
	parentParams.NewChildS("use_insecure_tls", "true")
	parentParams.NewChildS("object", "cisco_environment")
	parentParams.NewChildS("query", envCommand+" ; "+fanCommand)

	creds := auth.NewCredentials(&conf.Poller{
		Addr:           addr,
		Username:       "ro",
		Password:       "pw",
		UseInsecureTLS: new(true),
	}, slog.New(slog.DiscardHandler))

	abc := plugin.New("CiscoRest", &options.Options{Poller: "mds-test", IsTest: true},
		node.NewS("Environment"), parentParams, "cisco_environment", creds)

	e, ok := New(abc).(*Environment)
	assert.True(t, ok)
	assert.Nil(t, e.Init(conf.Remote{Model: conf.MDS, Version: "9.4.5", Name: "mds-sw1", Serial: "MDS 9148V 48X64G FC (1 RU) Chassis"}))
	e.SLogger = slog.New(slog.DiscardHandler)
	return e
}

func TestRun_PartialFailure(t *testing.T) {
	const (
		sensor = "Intake1(s1)"  // from show environment
		fan    = "ChassisFan1-" // from show environment fan detail
	)

	tests := []struct {
		name     string
		reject   []string
		wantErr  bool
		wantTemp bool
		wantFan  bool
	}{
		{name: "both succeed", wantTemp: true, wantFan: true},
		{name: "fan detail rejected", reject: []string{fanCommand}, wantTemp: true},
		{name: "environment rejected", reject: []string{envCommand}, wantFan: true},
		{name: "both rejected", reject: []string{envCommand, fanCommand}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRunEnvironment(t, newEnvServer(t, tt.reject...))
			dataMap := map[string]*matrix.Matrix{
				"cisco_environment": matrix.New("CiscoRest", "cisco_environment", "cisco_environment"),
			}

			matrices, metadata, err := e.Run(dataMap)
			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Equal(t, len(matrices), 0)
				// Both failed requests are still counted
				assert.NotNil(t, metadata)
				assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
				return
			}

			assert.Nil(t, err)
			assert.Equal(t, len(matrices), 1)
			assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
			assert.Equal(t, matrices[0].GetInstance(sensor) != nil, tt.wantTemp)
			assert.Equal(t, matrices[0].GetInstance(fan) != nil, tt.wantFan)
		})
	}
}
