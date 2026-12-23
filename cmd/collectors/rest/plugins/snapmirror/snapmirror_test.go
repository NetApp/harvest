package snapmirror

import (
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

const (
	svmPeersPath     = "/api/svm/peers"
	clusterPeersPath = "/api/cluster/peers"
	fabricLinkPath   = "/api/private/cli/fabriclink"
)

type testONTAP struct {
	mu      sync.Mutex
	records map[string]string
	status  map[string]int
	calls   map[string]int
}

func (f *testONTAP) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	f.calls[req.URL.Path]++
	records, ok := f.records[req.URL.Path]
	status := f.status[req.URL.Path]
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if status != 0 {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"boom","code":"1"}}`)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":"%d"}}`, errs.APINotFound.Name, errs.APINotFound.Code)
		return
	}
	_, _ = fmt.Fprintf(w, `{"records":%s,"num_records":%d}`, records, strings.Count(records, "{"))
}

func (f *testONTAP) callCount(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func newTestONTAP(records map[string]string) *testONTAP {
	all := map[string]string{svmPeersPath: `[]`, clusterPeersPath: `[]`}
	maps.Copy(all, records)
	records = all
	return &testONTAP{records: records, status: map[string]int{}, calls: map[string]int{}}
}

func newSnapMirror(t *testing.T, testO *testONTAP, parentParams *node.Node) *SnapMirror {
	t.Helper()
	server := httptest.NewTLSServer(testO)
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

	if parentParams == nil {
		parentParams = node.NewS("parent")
	}
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("use_insecure_tls", "true")

	m := New(plugin.New("Rest", options.New(), node.NewS("SnapMirror"), parentParams, "snapmirror", credentials)).(*SnapMirror)
	// A non-zero remote skips the cluster discovery call.
	assert.Nil(t, m.Init(conf.Remote{Name: "dst-cluster", UUID: "cluster-uuid", Version: "9.14.1"}))
	return m
}

type relationship struct {
	key    string
	labels map[string]string
}

func smMatrix(t *testing.T, rels ...relationship) *matrix.Matrix {
	t.Helper()
	data := matrix.New("SnapMirror", "snapmirror", "snapmirror")
	data.SetGlobalLabel("cluster", "dst-cluster")
	_, err := data.NewMetricFloat64("last_transfer_size")
	assert.Nil(t, err)
	_, err = data.NewMetricFloat64("lag_time")
	assert.Nil(t, err)

	for _, r := range rels {
		instance, err := data.NewInstance(r.key)
		assert.Nil(t, err)
		for k, v := range r.labels {
			instance.SetLabel(k, v)
		}
	}
	return data
}

func run(t *testing.T, m *SnapMirror, data *matrix.Matrix) *matrix.Matrix {
	t.Helper()
	output, _, err := m.Run(map[string]*matrix.Matrix{"snapmirror": data})
	assert.Nil(t, err)
	if len(output) != 1 {
		t.Fatalf("got %d output matrices, want 1", len(output))
	}
	return output[0]
}

func TestInitCopiesParentExportOptions(t *testing.T) {
	parent := node.NewS("parent")
	exportOptions := parent.NewChildS("export_options", "")
	keys := exportOptions.NewChildS("instance_keys", "")
	keys.NewChildS("", "relationship_id")
	labels := exportOptions.NewChildS("instance_labels", "")
	labels.NewChildS("", "healthy")
	labels.NewChildS("", "source_volume")

	m := newSnapMirror(t, newTestONTAP(nil), parent)

	got := m.data.GetExportOptions()
	assert.Equal(t, got.GetChildS("instance_keys").GetAllChildContentS(), []string{"relationship_id"})
	assert.Equal(t, got.GetChildS("instance_labels").GetAllChildContentS(), []string{"healthy", "source_volume"})
}

func TestRunResolvesPeerNames(t *testing.T) {
	testO := newTestONTAP(map[string]string{
		svmPeersPath:     `[{"name":"src_svm_alias","peer":{"svm":{"name":"src_svm"},"cluster":{"name":"src_cluster_alias"}}}]`,
		clusterPeersPath: `[{"name":"src_cluster_alias","remote":{"name":"src-cluster"}}]`,
	})
	m := newSnapMirror(t, testO, nil)

	data := smMatrix(t,
		relationship{key: "peered", labels: map[string]string{
			"source_vserver": "src_svm_alias",
			"source_cluster": "src_cluster_alias",
		}},
		relationship{key: "local", labels: map[string]string{
			"source_vserver": "dst_svm",
		}},
		relationship{key: "remote-unknown-svm", labels: map[string]string{
			"source_vserver": "other_svm",
			"source_cluster": "other-cluster",
		}},
	)
	run(t, m, data)

	peered := data.GetInstance("peered")
	assert.Equal(t, peered.GetLabel("source_vserver"), "src_svm")
	assert.Equal(t, peered.GetLabel("source_cluster"), "src-cluster")
	assert.Equal(t, peered.GetLabel("local"), "")

	// A relationship with no source cluster is within the local cluster.
	local := data.GetInstance("local")
	assert.Equal(t, local.GetLabel("source_vserver"), "dst_svm")
	assert.Equal(t, local.GetLabel("source_cluster"), "dst-cluster")
	assert.Equal(t, local.GetLabel("local"), "true")

	unknown := data.GetInstance("remote-unknown-svm")
	assert.Equal(t, unknown.GetLabel("source_vserver"), "other_svm")
	assert.Equal(t, unknown.GetLabel("source_cluster"), "other-cluster")
}

func TestRunCachesPeerData(t *testing.T) {
	testO := newTestONTAP(map[string]string{fabricLinkPath: `[]`})
	m := newSnapMirror(t, testO, nil)
	data := smMatrix(t)

	for range PluginInvocationRate {
		run(t, m, data)
	}
	assert.Equal(t, testO.callCount(svmPeersPath), 1)
	assert.Equal(t, testO.callCount(clusterPeersPath), 1)
	assert.Equal(t, testO.callCount(fabricLinkPath), PluginInvocationRate)

	run(t, m, data)
	assert.Equal(t, testO.callCount(svmPeersPath), 2)
	assert.Equal(t, testO.callCount(clusterPeersPath), 2)
}

func TestRunSkipsPeerLookupWithoutClusterLabel(t *testing.T) {
	testO := newTestONTAP(nil)
	m := newSnapMirror(t, testO, nil)
	data := smMatrix(t)
	delete(data.GetGlobalLabels(), "cluster")

	run(t, m, data)
	assert.Equal(t, testO.callCount(svmPeersPath), 0)
	assert.Equal(t, testO.callCount(clusterPeersPath), 0)
}

func TestRunReturnsPeerErrors(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "svm peers", path: svmPeersPath},
		{name: "cluster peers", path: clusterPeersPath},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testO := newTestONTAP(nil)
			testO.status[tt.path] = http.StatusInternalServerError
			m := newSnapMirror(t, testO, nil)

			output, _, err := m.Run(map[string]*matrix.Matrix{"snapmirror": smMatrix(t)})
			assert.NotNil(t, err)
			assert.Nil(t, output)
		})
	}
}

func TestRunSkipsLabelUpdatesWithoutMetrics(t *testing.T) {
	m := newSnapMirror(t, newTestONTAP(nil), nil)

	data := matrix.New("SnapMirror", "snapmirror", "snapmirror")
	data.SetGlobalLabel("cluster", "dst-cluster")
	instance, err := data.NewInstance("rel")
	assert.Nil(t, err)
	instance.SetLabel("source_vserver", "svm1")

	run(t, m, data)
	assert.Equal(t, instance.GetLabel("source_cluster"), "")
	assert.Equal(t, instance.GetLabel("local"), "")
}

func TestRunZeroesLagTime(t *testing.T) {
	tests := []struct {
		name         string
		healthy      string
		schedule     string
		lastError    string
		lastTransfer float64
		wantLag      float64
	}{
		{name: "idle healthy scheduled", healthy: "true", schedule: "hourly", wantLag: 0},
		{name: "bytes transferred", healthy: "true", schedule: "hourly", lastTransfer: 10, wantLag: 3600},
		{name: "unhealthy", healthy: "false", schedule: "hourly", wantLag: 3600},
		{name: "no schedule", healthy: "true", wantLag: 3600},
		{name: "transfer error", healthy: "true", schedule: "hourly", lastError: "failed", wantLag: 3600},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newSnapMirror(t, newTestONTAP(nil), nil)
			data := smMatrix(t, relationship{key: "rel", labels: map[string]string{
				"healthy":             tt.healthy,
				"schedule":            tt.schedule,
				"last_transfer_error": tt.lastError,
			}})
			instance := data.GetInstance("rel")
			data.GetMetric("last_transfer_size").SetValueFloat64(instance, tt.lastTransfer)
			data.GetMetric("lag_time").SetValueFloat64(instance, 3600)

			run(t, m, data)

			lag, ok := data.GetMetric("lag_time").GetValueFloat64(instance)
			assert.True(t, ok)
			assert.Equal(t, lag, tt.wantLag)
		})
	}
}

func TestRunExpandsConsistencyGroups(t *testing.T) {
	m := newSnapMirror(t, newTestONTAP(nil), nil)
	data := smMatrix(t, relationship{key: "cg-rel", labels: map[string]string{
		"group_type":           "consistencygroup",
		"relationship_id":      "cg-rel",
		"source_location":      "src_svm:/cg/src_cg",
		"destination_location": "dst_svm:/cg/dst_cg",
		"cg_item_mappings":     "vols2:@vold2,vols1:@vold1,malformed",
		"source_cluster":       "src-cluster",
	}})

	out := run(t, m, data)

	parent := data.GetInstance("cg-rel")
	assert.Equal(t, parent.GetLabel("source_cg_name"), "src_cg")
	assert.Equal(t, parent.GetLabel("destination_cg_name"), "dst_cg")
	assert.Equal(t, parent.GetLabel("source_volume"), "vols1,vols2")
	assert.Equal(t, parent.GetLabel("destination_volume"), "vold1,vold2")
	assert.Equal(t, parent.GetLabel("protectedBy"), "cg")

	assert.Equal(t, len(out.GetInstances()), 2)
	for _, pair := range [][2]string{{"vols1", "vold1"}, {"vols2", "vold2"}} {
		child := out.GetInstance("cg-rel" + pair[0] + pair[1])
		if child == nil {
			t.Fatalf("missing CG volume instance for %v", pair)
		}
		assert.Equal(t, child.GetLabel("source_volume"), pair[0])
		assert.Equal(t, child.GetLabel("destination_volume"), pair[1])
		assert.Equal(t, child.GetLabel("relationship_id"), "")
		assert.Equal(t, child.GetLabel("source_cg_name"), "src_cg")
		assert.Equal(t, child.GetLabel("source_cluster"), "src-cluster")
	}
}

func TestRunPurgesPluginInstancesEachPoll(t *testing.T) {
	m := newSnapMirror(t, newTestONTAP(nil), nil)
	labels := map[string]string{
		"group_type":           "consistencygroup",
		"destination_location": "dst_svm:/cg/dst_cg",
		"cg_item_mappings":     "vols1:@vold1,vols2:@vold2",
	}
	out := run(t, m, smMatrix(t, relationship{key: "cg", labels: labels}))
	assert.Equal(t, len(out.GetInstances()), 2)

	labels["cg_item_mappings"] = "vols1:@vold1"
	out = run(t, m, smMatrix(t, relationship{key: "cg", labels: labels}))
	assert.Equal(t, len(out.GetInstances()), 1)
	assert.NotNil(t, out.GetInstance("cgvols1vold1"))
}

func TestRunSVMDRRelationships(t *testing.T) {
	m := newSnapMirror(t, newTestONTAP(nil), nil)
	data := smMatrix(t,
		relationship{key: "svm-dr", labels: map[string]string{
			"group_type":           "vserver",
			"relationship_id":      "svm-dr",
			"destination_location": "dst_svm:",
		}},
		relationship{key: "svm-dr-vol", labels: map[string]string{
			"group_type":           "vserver",
			"relationship_id":      "svm-dr-vol",
			"destination_location": "dst_svm:vol1",
			"source_volume":        "vol1",
			"destination_volume":   "vol1",
		}},
	)

	run(t, m, data)

	svmDR := data.GetInstance("svm-dr")
	assert.Equal(t, svmDR.GetLabel("relationship_id"), "svm-dr")
	assert.Equal(t, svmDR.GetLabel("protectedBy"), "storage_vm")
	assert.Equal(t, svmDR.GetLabel("protectionSourceType"), "storage_vm")

	vol := data.GetInstance("svm-dr-vol")
	assert.Equal(t, vol.GetLabel("relationship_id"), "")
	assert.Equal(t, vol.GetLabel("protectedBy"), "storage_vm")
}

func TestRunSetsFabricLinkHealth(t *testing.T) {
	tests := []struct {
		flStatus string
		healthy  string
		want     string
	}{
		{flStatus: "", healthy: "true", want: "true"},
		{flStatus: "ok", healthy: "true", want: "true"},
		{flStatus: "  ok; throughput 11.9MB/sec, 11 ops/sec", healthy: "true", want: "true"},
		{flStatus: "active: 33 objects to transfer, pushing 19.9MB", healthy: "true", want: "true"},
		{flStatus: "20m overdue: 9 objects to transfer, pushing 9.4kb", healthy: "true", want: "false"},
		{flStatus: "ok", healthy: "false", want: "false"},
		{flStatus: "ok", healthy: "", want: "false"},
	}

	m := newSnapMirror(t, newTestONTAP(nil), nil)
	rels := make([]relationship, 0, len(tests))
	for i, tt := range tests {
		rels = append(rels, relationship{key: fmt.Sprintf("rel%d", i), labels: map[string]string{
			"fl_status": tt.flStatus,
			"healthy":   tt.healthy,
		}})
	}
	data := smMatrix(t, rels...)
	data.GetInstance("rel0").SetExportable(false)

	run(t, m, data)

	// Non-exportable instances are left untouched.
	assert.Equal(t, data.GetInstance("rel0").GetLabel("fl_healthy"), "")
	for i, tt := range tests[1:] {
		t.Run(fmt.Sprintf("%q healthy=%q", tt.flStatus, tt.healthy), func(t *testing.T) {
			assert.Equal(t, data.GetInstance(fmt.Sprintf("rel%d", i+1)).GetLabel("fl_healthy"), tt.want)
		})
	}
}

func TestRunHidesReverseFabricLinks(t *testing.T) {
	testO := newTestONTAP(map[string]string{
		fabricLinkPath: `[
			{"link_uuid":"rel-reverse","direction":"reverse"},
			{"link_uuid":"rel-forward","direction":"forward"},
			{"link_uuid":"","direction":"reverse"}
		]`,
	})
	m := newSnapMirror(t, testO, nil)
	data := smMatrix(t,
		relationship{key: "reverse", labels: map[string]string{"relationship_id": "rel-reverse"}},
		relationship{key: "forward", labels: map[string]string{"relationship_id": "rel-forward"}},
		relationship{key: "no-id", labels: map[string]string{"relationship_id": ""}},
	)

	run(t, m, data)

	assert.False(t, data.GetInstance("reverse").IsExportable())
	assert.True(t, data.GetInstance("forward").IsExportable())
	assert.True(t, data.GetInstance("no-id").IsExportable())
}

func TestRunToleratesFabricLinkErrors(t *testing.T) {
	testO := newTestONTAP(map[string]string{fabricLinkPath: `[]`})
	testO.status[fabricLinkPath] = http.StatusInternalServerError
	m := newSnapMirror(t, testO, nil)
	data := smMatrix(t, relationship{key: "rel", labels: map[string]string{"relationship_id": "rel"}})

	run(t, m, data)
	assert.True(t, data.GetInstance("rel").IsExportable())
}
