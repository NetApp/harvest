package volumeanalytics

import (
	"fmt"
	"log/slog"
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

const filesResponse = `{
	"records": [
		{
			"name": ".",
			"analytics": {
				"bytes_used": 4096,
				"file_count": 10,
				"subdir_count": 2,
				"by_modified_time": {"bytes_used": {"values": [100, 200, 0], "percentages": [10.5, 20.5, 0]}},
				"by_accessed_time": {"bytes_used": {"values": [300, 400, 500], "percentages": [30, 40, 50]}}
			}
		},
		{
			"name": "dir1",
			"analytics": {"bytes_used": 1024, "file_count": 3, "subdir_count": 1}
		}
	],
	"num_records": 2,
	"analytics": {
		"by_modified_time": {"bytes_used": {"labels": ["2026-W51", "2026-11", "--2025"]}},
		"by_accessed_time": {"bytes_used": {"labels": ["2026-Q4", "2025", "unknown"]}}
	}
}`

type testONTAP struct {
	mu        sync.Mutex
	responses map[string]string // volume uuid -> files response; missing -> API not found
	queries   []string
}

func (f *testONTAP) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	f.queries = append(f.queries, req.URL.RawQuery)
	f.mu.Unlock()

	uuid, ok := strings.CutPrefix(req.URL.Path, "/api/storage/volumes/")
	uuid, ok2 := strings.CutSuffix(uuid, "/files")
	body, has := f.responses[uuid]

	w.Header().Set("Content-Type", "application/json")
	if !ok || !ok2 || !has {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":"%d"}}`, errs.APINotFound.Name, errs.APINotFound.Code)
		return
	}
	_, _ = w.Write([]byte(body))
}

func (f *testONTAP) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

func newVolumeAnalytics(t *testing.T, test *testONTAP, version string, params *node.Node) *VolumeAnalytics {
	t.Helper()
	// MaxDirectoryCount is stored in a package variable; restore it so tests
	// do not leak into one another.
	saved := maxDirCollectCount
	t.Cleanup(func() { maxDirCollectCount = saved })

	server := httptest.NewTLSServer(test)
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

	if params == nil {
		params = node.NewS("VolumeAnalytics")
	}
	v := New(plugin.New("Rest", options.New(), params, parentParams, "volume", credentials)).(*VolumeAnalytics)
	// A non-zero remote skips the cluster discovery call.
	assert.Nil(t, v.Init(conf.Remote{Name: "cluster1", UUID: "cluster-uuid", Version: version}))
	return v
}

func volumeMatrix(t *testing.T, uuids ...string) *matrix.Matrix {
	t.Helper()
	data := matrix.New("Volume", "volume", "volume")
	data.SetGlobalLabel("cluster", "cluster1")
	for _, uuid := range uuids {
		instance, err := data.NewInstance(uuid)
		assert.Nil(t, err)
		instance.SetLabel("uuid", uuid)
		instance.SetLabel("volume", "vol_"+uuid)
		instance.SetLabel("svm", "svm1")
	}
	return data
}

func runAnalytics(t *testing.T, v *VolumeAnalytics, data *matrix.Matrix) *matrix.Matrix {
	t.Helper()
	output, _, err := v.Run(map[string]*matrix.Matrix{"volume": data})
	assert.Nil(t, err)
	if len(output) != 1 {
		t.Fatalf("got %d output matrices, want 1", len(output))
	}
	assert.Equal(t, output[0].Object, explorer)
	return output[0]
}

func value(t *testing.T, mat *matrix.Matrix, metric string, instance *matrix.Instance) float64 {
	t.Helper()
	m := mat.GetMetric(metric)
	if m == nil {
		t.Fatalf("metric %s not found", metric)
	}
	v, ok := m.GetValueFloat64(instance)
	if !ok {
		t.Fatalf("metric %s has no value for %s", metric, instance.GetLabel("dir_name"))
	}
	return v
}

func TestRunCollectsDirectoryMetrics(t *testing.T) {
	testO := &testONTAP{responses: map[string]string{"uuid-1": filesResponse}}
	v := newVolumeAnalytics(t, testO, "9.14.1", nil)

	out := runAnalytics(t, v, volumeMatrix(t, "uuid-1"))

	assert.Equal(t, len(out.GetInstances()), 2)
	assert.Equal(t, out.GetGlobalLabels()["cluster"], "cluster1")

	root := out.GetInstance("uuid-1.")
	assert.NotNil(t, root)
	assert.Equal(t, root.GetLabel("dir_name"), ".")
	assert.Equal(t, root.GetLabel("volume"), "vol_uuid-1")
	assert.Equal(t, root.GetLabel("svm"), "svm1")
	assert.Equal(t, value(t, out, "dir_bytes_used", root), 4096.0)
	assert.Equal(t, value(t, out, "dir_file_count", root), 10.0)
	// ONTAP does not count the volume root itself, so the plugin adds one.
	assert.Equal(t, value(t, out, "dir_subdir_count", root), 3.0)

	dir1 := out.GetInstance("uuid-1dir1")
	assert.NotNil(t, dir1)
	assert.Equal(t, value(t, out, "dir_bytes_used", dir1), 1024.0)
	assert.Equal(t, value(t, out, "dir_subdir_count", dir1), 1.0)
}

func TestRunCollectsTimeBuckets(t *testing.T) {
	testO := &testONTAP{responses: map[string]string{"uuid-1": filesResponse}}
	v := newVolumeAnalytics(t, testO, "9.14.1", nil)

	out := runAnalytics(t, v, volumeMatrix(t, "uuid-1"))
	root := out.GetInstance("uuid-1.")

	tests := []struct {
		metric   string
		name     string
		time     string
		order    string
		activity string
		want     float64
	}{
		{"modified_value_2026-W51", "bytes_used_by_modified_time", "2026-W51", "0", "Weekly", 100},
		{"modified_value_2026-11", "bytes_used_by_modified_time", "2026-11", "1", "Monthly", 200},
		{"modified_value_--2025", "bytes_used_by_modified_time", "--2025", "2", "Yearly", 0},
		{"modified_percent_2026-W51", "bytes_used_percent_by_modified_time", "2026-W51", "0", "Weekly", 10.5},
		{"modified_percent_2026-11", "bytes_used_percent_by_modified_time", "2026-11", "1", "Monthly", 20.5},
		{"access_value_2026-Q4", "bytes_used_by_accessed_time", "2026-Q4", "0", "Quarterly", 300},
		{"access_value_2025", "bytes_used_by_accessed_time", "2025", "1", "Yearly", 400},
		{"access_value_unknown", "bytes_used_by_accessed_time", "unknown", "2", "Unknown", 500},
		{"access_percent_unknown", "bytes_used_percent_by_accessed_time", "unknown", "2", "Unknown", 50},
	}
	for _, tt := range tests {
		t.Run(tt.metric, func(t *testing.T) {
			m := out.GetMetric(tt.metric)
			if m == nil {
				t.Fatalf("metric %s not found", tt.metric)
			}
			assert.Equal(t, m.GetName(), tt.name)
			assert.Equal(t, m.GetLabel("time"), tt.time)
			assert.Equal(t, m.GetLabel("order"), tt.order)
			assert.Equal(t, m.GetLabel("activity"), tt.activity)
			assert.Equal(t, value(t, out, tt.metric, root), tt.want)
		})
	}

	// dir1 has no time-bucket data, so it gets no values for those metrics.
	dir1 := out.GetInstance("uuid-1dir1")
	_, ok := out.GetMetric("access_value_2025").GetValueFloat64(dir1)
	assert.False(t, ok)
}

func TestRunIgnoresMismatchedTimeBuckets(t *testing.T) {
	response := `{
		"records": [{"name": "dir1", "analytics": {"bytes_used": 1,
			"by_modified_time": {"bytes_used": {"values": [1, 2], "percentages": [50, 50]}},
			"by_accessed_time": {"bytes_used": {"values": [1, 2, 3], "percentages": [10, 20]}}
		}}],
		"num_records": 1,
		"analytics": {
			"by_modified_time": {"bytes_used": {"labels": ["2026-W51"]}},
			"by_accessed_time": {"bytes_used": {"labels": ["2026-Q4", "2025", "2024"]}}
		}
	}`
	testO := &testONTAP{responses: map[string]string{"uuid-1": response}}
	v := newVolumeAnalytics(t, testO, "9.14.1", nil)

	out := runAnalytics(t, v, volumeMatrix(t, "uuid-1"))

	assert.Equal(t, len(out.GetMetrics()), len(metrics))
	assert.Equal(t, value(t, out, "dir_bytes_used", out.GetInstance("uuid-1dir1")), 1.0)
}

func TestRunSkipsClustersBefore98(t *testing.T) {
	testO := &testONTAP{responses: map[string]string{"uuid-1": filesResponse}}
	for _, version := range []string{"9.7.0", "not-a-version"} {
		t.Run(version, func(t *testing.T) {
			v := newVolumeAnalytics(t, testO, version, nil)
			output, _, err := v.Run(map[string]*matrix.Matrix{"volume": volumeMatrix(t, "uuid-1")})
			assert.Nil(t, err)
			assert.Nil(t, output)
		})
	}
	assert.Equal(t, testO.callCount(), 0)
}

func TestRunContinuesAfterVolumeErrors(t *testing.T) {
	testO := &testONTAP{responses: map[string]string{"uuid-2": filesResponse}}
	v := newVolumeAnalytics(t, testO, "9.14.1", nil)

	out := runAnalytics(t, v, volumeMatrix(t, "uuid-1", "uuid-2"))

	assert.Equal(t, testO.callCount(), 2)
	assert.Equal(t, len(out.GetInstances()), 2)
	assert.NotNil(t, out.GetInstance("uuid-2."))
	assert.Nil(t, out.GetInstance("uuid-1."))
}

func TestRunResetsMatrixEachPoll(t *testing.T) {
	testO := &testONTAP{responses: map[string]string{"uuid-1": filesResponse}}
	v := newVolumeAnalytics(t, testO, "9.14.1", nil)

	out := runAnalytics(t, v, volumeMatrix(t, "uuid-1"))
	assert.NotNil(t, out.GetMetric("access_value_2025"))

	testO.mu.Lock()
	testO.responses["uuid-1"] = `{"records":[{"name":"dir2","analytics":{"bytes_used":7}}],"num_records":1}`
	testO.mu.Unlock()

	out = runAnalytics(t, v, volumeMatrix(t, "uuid-1"))
	assert.Equal(t, len(out.GetInstances()), 1)
	assert.NotNil(t, out.GetInstance("uuid-1dir2"))
	assert.Nil(t, out.GetMetric("access_value_2025"))
}

func TestInitMaxDirectoryCount(t *testing.T) {
	tests := []struct {
		name  string
		count string
		want  string
	}{
		{name: "default", want: "max_records=100"},
		{name: "valid", count: "25", want: "max_records=25"},
		{name: "invalid keeps default", count: "lots", want: "max_records=100"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := node.NewS("VolumeAnalytics")
			if tt.count != "" {
				params.NewChildS("MaxDirectoryCount", tt.count)
			}
			testO := &testONTAP{responses: map[string]string{"uuid-1": filesResponse}}
			v := newVolumeAnalytics(t, testO, "9.14.1", params)

			runAnalytics(t, v, volumeMatrix(t, "uuid-1"))

			assert.Equal(t, testO.callCount(), 1)
			query := testO.queries[0]
			assert.True(t, strings.Contains(query, tt.want))
			assert.True(t, strings.Contains(query, "type=directory"))
			assert.True(t, strings.Contains(query, "order_by=analytics.bytes_used"))
		})
	}
}

func TestGetLabelBucket(t *testing.T) {
	v := &VolumeAnalytics{}
	tests := map[string]string{
		"2026-W51": "Weekly",
		"2026-Q4":  "Quarterly",
		"2026-11":  "Monthly",
		"--2025":   "Yearly",
		"2025":     "Yearly",
		"unknown":  "Unknown",
	}
	for label, want := range tests {
		assert.Equal(t, v.getLabelBucket(label), want)
	}
}
