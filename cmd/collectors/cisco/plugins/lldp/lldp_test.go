package lldp

import (
	"bytes"
	"github.com/google/go-cmp/cmp"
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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewLLDPModel(t *testing.T) {
	tests := []struct {
		name string
		want Model
	}{
		{
			name: "1",
			want: Model{
				Capabilities:   []string{"Station"},
				ChassisID:      "dead.beef.7fef",
				RemotePlatform: "AFF-A800, NetApp Release 9.13.1P9: Fri Apr 19 13:13:02 EDT 2024",
				RemoteName:     "na2a-mc1-nbg3",
				LocalPort:      "mgmt0",
				RemotePort:     "e0M",
				TTL:            114,
			},
		},
	}

	// Read the file from the testdata directory
	filename := "testdata/lldp.json"
	data, err := os.ReadFile(filename)
	assert.Nil(t, err)

	result := gjson.ParseBytes(data)
	jsons := result.Get("TABLE_nbor_detail.ROW_nbor_detail").Array()

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewLLDPModel(jsons[i])
			diff1 := cmp.Diff(tt.want, got)
			assert.Equal(t, diff1, "")
		})
	}
}

func TestParse(t *testing.T) {
	// Read the file from the testdata directory
	filename := "testdata/lldp2.json"
	data, err := os.ReadFile(filename)
	assert.Nil(t, err)

	result := gjson.ParseBytes(data)
	output := result.Get("ins_api.outputs")
	l := New(&plugin.AbstractPlugin{SLogger: slog.Default()}).(*LLDP)

	m := matrix.New("lldp", "lldp", "lldp")
	_, _ = m.NewMetricFloat64("labels")
	l.parseLLDP(output, m)

	assert.Equal(t, len(m.GetInstances()), 13)
}

func TestLLDPCapabilitiesAndSingleObjectParse(t *testing.T) {
	assert.Equal(t, lldpCapabilities("B, R"), []string{"Bridge", "Router"})
	assert.Equal(t, lldpCapabilities("BR"), []string{"Bridge", "Router"})
	assert.Equal(t, lldpCapabilities("B"), []string{"Bridge"})
	assert.Equal(t, lldpCapabilities("Z"), []string{"Unknown (Z)"})
	assert.Equal(t, lldpCapabilities("XZ"), []string{"Unknown (X)", "Unknown (Z)"})
	assert.Equal(t, lldpCapabilities("BZ"), []string{"Bridge", "Unknown (Z)"})
	assert.Equal(t, lldpCapabilities("BZR"), []string{"Bridge", "Router", "Unknown (Z)"})
	assert.Equal(t, lldpCapabilities("not advertised"), []string{"Unknown (not advertised)"})

	// MDS cli_show returns ROW_nbor_detail as a single object when only mgmt0 has a neighbor
	single := gjson.Parse(`{"output": {"body": {"TABLE_nbor_detail": {"ROW_nbor_detail": {
		"chassis_id": "3488.189a.8700", "port_id": "Gi1/0/3", "l_port_id": "mgmt0",
		"sys_name": "access-sw-02.example.com", "enabled_capability": "BR", "ttl": 101
	}}}}}`)
	l := New(&plugin.AbstractPlugin{SLogger: slog.Default()}).(*LLDP)
	m := matrix.New("lldp", "lldp", "lldp")
	assert.Nil(t, m.NewMetricsFloat64(labels))
	l.parseLLDP(single, m)

	assert.Equal(t, len(m.GetInstances()), 1)
	inst := m.GetInstance("3488.189a.8700-mgmt0")
	assert.NotNil(t, inst)
	assert.Equal(t, inst.GetLabel("capabilities"), "Bridge,Router")
}

// rejectedLLDP is how NX-API answers `show lldp neighbors detail` when the LLDP feature is disabled.
// The msg matches the errors Nexus 9000 switches log in the field: "API call failed with code 400: CLI execution error".
const rejectedLLDP = `{"ins_api":{"outputs":{"output":{"input":"show lldp neighbors detail","code":"400",
	"msg":"CLI execution error","clierror":"% Invalid command at '^' marker.\n"}}}}`

func showFeature(lldpStatus string) string {
	return `{"ins_api":{"outputs":{"output":{"input":"show feature","code":"200","msg":"Success",
		"body":{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
			{"cfcFeatureCtrlName2":"lldp","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"` + lldpStatus + `"},
			{"cfcFeatureCtrlName2":"nxapi","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"enabled"}
		]}}}}}}`
}

func newTestLLDP(t *testing.T, srv *httptest.Server) *LLDP {
	t.Helper()

	addr := strings.TrimPrefix(srv.URL, "https://")
	parentParams := node.NewS("CiscoRest")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("username", "ro")
	parentParams.NewChildS("password", "pw")
	parentParams.NewChildS("use_insecure_tls", "true")
	parentParams.NewChildS("object", "cisco_lldp_neighbor")
	parentParams.NewChildS("query", "show lldp neighbors detail")

	creds := auth.NewCredentials(&conf.Poller{
		Addr:           addr,
		Username:       "ro",
		Password:       "pw",
		UseInsecureTLS: new(true),
	}, slog.New(slog.DiscardHandler))

	abc := plugin.New(
		"CiscoRest",
		&options.Options{Poller: "mds-test", IsTest: true},
		node.NewS("LLDP"),
		parentParams,
		"cisco_lldp_neighbor",
		creds,
	)

	l, ok := New(abc).(*LLDP)
	assert.True(t, ok)
	assert.Nil(t, l.Init(conf.Remote{
		Model:   conf.MDS,
		Version: "9.4.3",
		Name:    "mds-sw1",
		Serial:  "MDS 9132T 32X32G FC (1 RU) Chassis",
	}))
	l.SLogger = slog.New(slog.DiscardHandler)
	return l
}

func newLLDPServer(t *testing.T, handle func(w http.ResponseWriter, input string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		assert.Nil(t, readErr)
		w.Header().Set("Content-Type", "application/json")
		handle(w, gjson.GetBytes(body, "ins_api.input").String())
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRun_LLDPDisabledSkipsAndRecovers(t *testing.T) {
	lldpData, err := os.ReadFile("testdata/lldp.json")
	assert.Nil(t, err)

	var lldpEnabled atomic.Bool
	var requestCount atomic.Int32

	srv := newLLDPServer(t, func(w http.ResponseWriter, input string) {
		requestCount.Add(1)
		switch input {
		case "show lldp neighbors detail":
			if !lldpEnabled.Load() {
				_, _ = w.Write([]byte(rejectedLLDP))
				return
			}
			_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show lldp neighbors detail","code":"200","msg":"Success","body":` + string(lldpData) + `}}}}`))
		case "show feature":
			_, _ = w.Write([]byte(showFeature("disabled")))
		default:
			t.Errorf("unexpected command %q", input)
		}
	})

	l := newTestLLDP(t, srv)
	current := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return current }

	parentMat := matrix.New("CiscoRest", "cisco_lldp_neighbor", "cisco_lldp_neighbor")
	parentMat.SetGlobalLabel("switch", "mds-sw1")
	dataMap := map[string]*matrix.Matrix{"cisco_lldp_neighbor": parentMat}

	// First poll: the command is rejected, show feature says LLDP is disabled, so skip without an error.
	// The empty matrix replaces any neighbors the exporter cached from before LLDP was disabled.
	matrices, metadata, runErr := l.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 0)
	assert.NotNil(t, metadata)
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.Equal(t, requestCount.Load(), int32(2))

	// Inside the back-off window: no requests and no error
	current = current.Add(3 * time.Minute)
	matrices, metadata, runErr = l.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Nil(t, metadata)
	assert.Equal(t, len(matrices), 0)
	assert.Equal(t, requestCount.Load(), int32(2))

	// After the window, with LLDP now enabled, collection resumes
	lldpEnabled.Store(true)
	current = current.Add(featureDisabledRetryWait)
	matrices, metadata, runErr = l.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 3)
	assert.Equal(t, metadata.NumCalls.Load(), uint64(1))
	assert.Equal(t, requestCount.Load(), int32(3))
}

func TestRun_LLDPDisabledClearsNeighbors(t *testing.T) {
	lldpData, err := os.ReadFile("testdata/lldp.json")
	assert.Nil(t, err)

	var lldpEnabled atomic.Bool
	lldpEnabled.Store(true)
	srv := newLLDPServer(t, func(w http.ResponseWriter, input string) {
		switch input {
		case "show lldp neighbors detail":
			if !lldpEnabled.Load() {
				_, _ = w.Write([]byte(rejectedLLDP))
				return
			}
			_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show lldp neighbors detail","code":"200","msg":"Success","body":` + string(lldpData) + `}}}}`))
		case "show feature":
			_, _ = w.Write([]byte(showFeature("disabled")))
		}
	})

	l := newTestLLDP(t, srv)
	dataMap := map[string]*matrix.Matrix{
		"cisco_lldp_neighbor": matrix.New("CiscoRest", "cisco_lldp_neighbor", "cisco_lldp_neighbor"),
	}

	matrices, _, err := l.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices[0].GetInstances()), 3)

	// LLDP is disabled: the poll that confirms it returns the same matrix, now empty, so the
	// exporter's cached neighbors are replaced instead of served until they expire
	lldpEnabled.Store(false)
	matrices, _, err = l.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, matrices[0], l.matrix)
	assert.Equal(t, len(matrices[0].GetInstances()), 0)
}

func TestRun_LLDPRejectedNotKnownDisabledReturnsError(t *testing.T) {
	// When show feature does not say LLDP is disabled, a rejected command is a real failure
	// and must not be hidden by the back-off
	tests := []struct {
		name        string
		showFeature string
	}{
		{name: "LLDP enabled", showFeature: showFeature("enabled")},
		{
			name: "LLDP not listed",
			showFeature: `{"ins_api":{"outputs":{"output":{"input":"show feature","code":"200","msg":"Success",
				"body":{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
					{"cfcFeatureCtrlName2":"nxapi","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"enabled"}
				]}}}}}}`,
		},
		{
			name: "unrecognized feature table",
			showFeature: `{"ins_api":{"outputs":{"output":{"input":"show feature","code":"200","msg":"Success",
				"body":{"TABLE_feature":{"ROW_feature":[{"name":"lldp","state":"disabled"}]}}}}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newLLDPServer(t, func(w http.ResponseWriter, input string) {
				switch input {
				case "show lldp neighbors detail":
					_, _ = w.Write([]byte(rejectedLLDP))
				case "show feature":
					_, _ = w.Write([]byte(tt.showFeature))
				}
			})

			l := newTestLLDP(t, srv)
			dataMap := map[string]*matrix.Matrix{
				"cisco_lldp_neighbor": matrix.New("CiscoRest", "cisco_lldp_neighbor", "cisco_lldp_neighbor"),
			}

			matrices, metadata, err := l.Run(dataMap)
			assert.NotNil(t, err)
			assert.Equal(t, len(matrices), 0)
			assert.NotNil(t, metadata)
			assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
			assert.True(t, l.skipUntil.IsZero())
		})
	}
}

func TestRun_LLDPFailedFeatureProbeIsCounted(t *testing.T) {
	srv := newLLDPServer(t, func(w http.ResponseWriter, input string) {
		switch input {
		case "show lldp neighbors detail":
			_, _ = w.Write([]byte(rejectedLLDP))
		case "show feature":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<html>oops</html>`))
		}
	})

	l := newTestLLDP(t, srv)
	dataMap := map[string]*matrix.Matrix{
		"cisco_lldp_neighbor": matrix.New("CiscoRest", "cisco_lldp_neighbor", "cisco_lldp_neighbor"),
	}

	_, metadata, err := l.Run(dataMap)
	assert.NotNil(t, err)
	assert.NotNil(t, metadata)
	// Both requests were made: the rejected LLDP command and the failed show feature
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.True(t, l.skipUntil.IsZero())
}

func TestParseLLDP_NoNeighbors(t *testing.T) {
	// NX-API answers a successful command with no neighbors in several shapes; none is an error
	tests := []struct {
		name   string
		output string
	}{
		{name: "body absent", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success"}}`},
		{name: "empty string body", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success", "body": ""}}`},
		{name: "empty object body", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success", "body": {}}}`},
		{name: "null body", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success", "body": null}}`},
		{name: "count only", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success", "body": {"neigh_hdr": "neigh_hdr", "neigh_count": "0"}}}`},
		// Cisco MDS reports neigh_count as a number, e.g. "neigh_count": 1 on an MDS 9148V running NX-OS 9.4(5)
		{name: "numeric zero count", output: `{"output": {"input": "show lldp neighbors detail", "code": "200", "msg": "Success", "body": {"neigh_hdr": "neigh_hdr", "neigh_count": 0}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			p := New(&plugin.AbstractPlugin{SLogger: logger}).(*LLDP)

			mat := matrix.New("cisco_lldp_neighbor", "cisco_lldp_neighbor", "cisco_lldp_neighbor")
			_, err := mat.GetOrCreateMetric(labels)
			assert.Nil(t, err)

			p.parseLLDP(gjson.Parse(tt.output), mat)

			assert.Equal(t, len(mat.GetInstances()), 0)
			assert.True(t, strings.Contains(logs.String(), "level=DEBUG msg=\"No LLDP neighbors\""))
			assert.False(t, strings.Contains(logs.String(), "level=WARN"))
		})
	}
}
