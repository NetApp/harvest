package aggregate

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
)

const showSpacePath = "/" + apiQuery

const showSpaceRecords = `[
	{"aggregate_name":"aggr1","bin_num":0,"tier_name":"s3-tier","object_store_logical_used":1000,"object_store_physical_used":800},
	{"aggregate_name":"aggr1","bin_num":1,"tier_name":"s3-tier","object_store_logical_used":2000,"object_store_physical_used":1500},
	{"aggregate_name":"aggr2","bin_num":0,"tier_name":"azure-tier","object_store_logical_used":300},
	{"aggregate_name":"unknown_aggr","bin_num":0,"tier_name":"s3-tier","object_store_logical_used":5,"object_store_physical_used":5}
]`

func newAggregate(t *testing.T, query string, handler http.HandlerFunc) *Aggregate {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	addr := strings.TrimPrefix(server.URL, "https://")
	insecure := true
	poller := &conf.Poller{
		Addr:           addr,
		Username:       "test-user",
		Password:       "test-password",
		UseInsecureTLS: &insecure,
	}
	credentials := auth.NewCredentials(poller, slog.New(slog.DiscardHandler))

	parentParams := node.NewS("parent")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("use_insecure_tls", "true")
	parentParams.NewChildS("query", query)

	a := New(plugin.New("Rest", options.New(), node.NewS("Aggregate"), parentParams, "aggr", credentials)).(*Aggregate)
	// A non-zero remote skips the cluster discovery call.
	assert.Nil(t, a.Init(conf.Remote{Name: "cluster1", UUID: "cluster-uuid", Version: "9.14.1"}))
	return a
}

func showSpaceHandler(t *testing.T, records string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != showSpacePath {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"records":%s,"num_records":%d}`, records, strings.Count(records, "aggregate_name"))
	}
}

func aggrMatrix(t *testing.T, byUUID bool) *matrix.Matrix {
	t.Helper()
	data := matrix.New("Aggregate", "aggr", "aggr")
	data.SetGlobalLabel("cluster", "cluster1")

	exportOptions := node.NewS("export_options")
	keys := exportOptions.NewChildS("instance_keys", "")
	keys.NewChildS("", "aggr")
	keys.NewChildS("", "node")
	data.SetExportOptions(exportOptions)

	for _, a := range []struct{ name, uuid, node string }{
		{"aggr1", "uuid-1", "node-a"},
		{"aggr2", "uuid-2", "node-b"},
	} {
		key := a.name
		if byUUID {
			key = a.uuid
		}
		instance, err := data.NewInstance(key)
		assert.Nil(t, err)
		instance.SetLabel("aggr", a.name)
		instance.SetLabel("uuid", a.uuid)
		instance.SetLabel("node", a.node)
	}
	return data
}

func runAggregate(t *testing.T, a *Aggregate, data *matrix.Matrix) *matrix.Matrix {
	t.Helper()
	output, _, err := a.Run(map[string]*matrix.Matrix{"aggr": data})
	assert.Nil(t, err)
	assert.Equal(t, len(output), 1)
	assert.Equal(t, output[0].Object, aggrObjectStoreMatrix)
	return output[0]
}

func metricValue(t *testing.T, mat *matrix.Matrix, metric string, instance *matrix.Instance) (float64, bool) {
	t.Helper()
	m := mat.GetMetric(metric)
	if m == nil {
		t.Fatalf("metric %s not found", metric)
	}
	return m.GetValueFloat64(instance)
}

func TestRunBuildsObjectStoreInstances(t *testing.T) {
	tests := []struct {
		name   string
		query  string
		byUUID bool
	}{
		{name: "rest aggregates keyed by uuid", query: "api/storage/aggregates", byUUID: true},
		{name: "private cli keyed by name", query: "api/private/cli/aggr", byUUID: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAggregate(t, tt.query, showSpaceHandler(t, showSpaceRecords))
			out := runAggregate(t, a, aggrMatrix(t, tt.byUUID))

			// unknown_aggr has no parent instance, so only three records survive.
			assert.Equal(t, len(out.GetInstances()), 3)
			assert.Equal(t, out.GetGlobalLabels()["cluster"], "cluster1")

			bin0 := out.GetInstance("aggr1_s3-tier_0")
			assert.NotNil(t, bin0)
			assert.Equal(t, bin0.GetLabel("aggr"), "aggr1")
			assert.Equal(t, bin0.GetLabel("node"), "node-a")
			assert.Equal(t, bin0.GetLabel("tier"), "s3-tier")
			assert.Equal(t, bin0.GetLabel("bin_num"), "0")

			v, ok := metricValue(t, out, "logical_used", bin0)
			assert.True(t, ok)
			assert.Equal(t, v, 1000.0)
			v, ok = metricValue(t, out, "physical_used", bin0)
			assert.True(t, ok)
			assert.Equal(t, v, 800.0)

			bin1 := out.GetInstance("aggr1_s3-tier_1")
			assert.NotNil(t, bin1)
			v, _ = metricValue(t, out, "logical_used", bin1)
			assert.Equal(t, v, 2000.0)

			// aggr2 reports no physical_used, so that metric must stay unset.
			aggr2 := out.GetInstance("aggr2_azure-tier_0")
			assert.NotNil(t, aggr2)
			assert.Equal(t, aggr2.GetLabel("node"), "node-b")
			_, ok = metricValue(t, out, "physical_used", aggr2)
			assert.False(t, ok)

			assert.Nil(t, out.GetInstance("unknown_aggr_s3-tier_0"))
		})
	}
}

func TestRunDoesNotShareLabelsWithParent(t *testing.T) {
	a := newAggregate(t, "api/storage/aggregates", showSpaceHandler(t, showSpaceRecords))
	data := aggrMatrix(t, true)

	out := runAggregate(t, a, data)

	assert.Equal(t, out.GetInstance("aggr1_s3-tier_0").GetLabel("bin_num"), "0")
	assert.Equal(t, out.GetInstance("aggr1_s3-tier_1").GetLabel("bin_num"), "1")

	parent := data.GetInstance("uuid-1")
	assert.Equal(t, parent.GetLabel("bin_num"), "")
	assert.Equal(t, parent.GetLabel("tier"), "")
	assert.Equal(t, len(parent.GetLabels()), 3)
}

func TestRunExportOptionsAddBinAndTierKeys(t *testing.T) {
	a := newAggregate(t, "api/storage/aggregates", showSpaceHandler(t, `[]`))
	out := runAggregate(t, a, aggrMatrix(t, true))

	keys := out.GetExportOptions().GetChildS("instance_keys").GetAllChildContentS()
	assert.Equal(t, keys, []string{"aggr", "node", "bin_num", "tier"})
	assert.Equal(t, len(out.GetInstances()), 0)
}

func TestRunSkipsNonExportableAggregates(t *testing.T) {
	a := newAggregate(t, "api/storage/aggregates", showSpaceHandler(t, showSpaceRecords))
	data := aggrMatrix(t, true)
	data.GetInstance("uuid-1").SetExportable(false)

	out := runAggregate(t, a, data)

	assert.Nil(t, out.GetInstance("aggr1_s3-tier_0"))
	assert.Nil(t, out.GetInstance("aggr1_s3-tier_1"))
	assert.NotNil(t, out.GetInstance("aggr2_azure-tier_0"))
}

func TestRunToleratesRestErrors(t *testing.T) {
	tests := []struct {
		name     string
		ontapErr errs.OntapRestCode
		status   int
	}{
		{name: "api not found", ontapErr: errs.APINotFound, status: http.StatusNotFound},
		{name: "other error", ontapErr: errs.OntapRestCode{Name: "boom", Code: 1}, status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAggregate(t, "api/storage/aggregates", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":"%d"}}`, tt.ontapErr.Name, tt.ontapErr.Code)
			})

			out := runAggregate(t, a, aggrMatrix(t, true))
			assert.Equal(t, len(out.GetInstances()), 0)
		})
	}
}
