package restperf

import (
	"errors"
	"fmt"
	"github.com/google/go-cmp/cmp"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors"
	rest2 "github.com/netapp/harvest/v2/cmd/collectors/rest"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/tools/rest"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/set"
	"github.com/netapp/harvest/v2/pkg/tree"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
	"unsafe"
)

const (
	pollerName = "test"
)

func Test_parseMetricResponses(t *testing.T) {
	data, err := os.ReadFile("testdata/submetrics.json")
	assert.Nil(t, err)
	instanceData := gjson.GetBytes(data, "records.0")
	type args struct {
		instanceData gjson.Result
		metric       string
	}
	tests := []struct {
		name string
		args args
		want *metricResponse
	}{
		{
			name: "rss_matrix",
			args: args{
				instanceData: instanceData, metric: "rss_matrix",
			}, want: &metricResponse{
				label:   "queue_0#tx_frames,queue_1#tx_frames,queue_2#tx_frames,queue_0#tx_bytes,queue_1#tx_bytes,queue_2#tx_bytes",
				value:   "6177010,1605252882,0,3,1,4",
				isArray: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := map[string]*rest2.Metric{
				tt.args.metric: {
					Name: tt.args.metric,
				},
			}
			metricResponses := parseMetricResponses(tt.args.instanceData, metrics)
			got := metricResponses[tt.args.metric]
			diff := cmp.Diff(got, tt.want, cmp.AllowUnexported(metricResponse{}))
			assert.Equal(t, diff, "")
		})
	}
}

// Test_parseMetricResponse covers each return path of parseMetricResponse. It also checks that no
// returned string points into the instance JSON: parseMetricResponse reads instanceData without
// copying it, so a value that is not cloned or newly built would keep the whole response alive.
func Test_parseMetricResponse(t *testing.T) {
	data, err := os.ReadFile("testdata/submetrics.json")
	assert.Nil(t, err)

	tests := []struct {
		name   string
		json   string
		path   string // where the instance lives in json, empty for the root
		metric string
		want   *metricResponse
	}{
		{
			name:   "number value",
			json:   `{"counters":[{"name":"m","value":42}]}`,
			metric: "m",
			want:   &metricResponse{value: "42"},
		},
		{
			name:   "string value",
			json:   `{"counters":[{"name":"m","value":"abc"}]}`,
			metric: "m",
			want:   &metricResponse{value: "abc"},
		},
		{
			name:   "array",
			json:   `{"counters":[{"name":"m","values":[1,2],"labels":["a","b"]}]}`,
			metric: "m",
			want:   &metricResponse{value: "1,2", label: "a,b", isArray: true},
		},
		{
			name:   "sub-counters",
			json:   string(data),
			path:   "records.0",
			metric: "rss_matrix",
			want: &metricResponse{
				label:   "tx_frames#queue_0,tx_frames#queue_1,tx_frames#queue_2,tx_bytes#queue_0,tx_bytes#queue_1,tx_bytes#queue_2",
				value:   "6177010,1605252882,0,3,1,4",
				isArray: true,
			},
		},
		{
			// strings.Join returns a lone element unchanged. The sub-values come from a # query, which gjson
			// builds into a new string, so this catches a missing clone only if the loop reads sub-counters directly.
			name:   "single sub-value",
			json:   `{"counters":[{"name":"m","labels":["a"],"counters":[{"label":"x","values":[7]}]}]}`,
			metric: "m",
			want:   &metricResponse{value: "7", label: "x#a", isArray: true},
		},
		{
			name:   "missing metric",
			json:   `{"counters":[{"name":"m","value":42}]}`,
			metric: "other",
			want:   &metricResponse{},
		},
		{
			// the # query skips sub-counters without a label, so there are fewer labels than values
			name:   "sub-counter without label",
			json:   `{"counters":[{"name":"m","labels":["a","b"],"counters":[{"values":[1]},{"label":"y","values":[2]}]}]}`,
			metric: "m",
			want:   &metricResponse{},
		},
		{
			name:   "more sub-values than labels",
			json:   `{"counters":[{"name":"m","labels":["a"],"counters":[{"label":"x","values":[1,2]}]}]}`,
			metric: "m",
			want:   &metricResponse{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instanceData := gjson.Parse(tt.json)
			if tt.path != "" {
				instanceData = instanceData.Get(tt.path)
			}

			got := parseMetricResponse(instanceData, tt.metric)

			diff := cmp.Diff(got, tt.want, cmp.AllowUnexported(metricResponse{}))
			assert.Equal(t, diff, "")
			if pointsInto(got.value, tt.json) {
				t.Errorf("value %q points into the instance JSON, it must be cloned", got.value)
			}
			if pointsInto(got.label, tt.json) {
				t.Errorf("label %q points into the instance JSON, it must be cloned", got.label)
			}
		})
	}
}

// pointsInto reports whether s starts inside buf's memory.
func pointsInto(s, buf string) bool {
	if s == "" || buf == "" {
		return false
	}
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	start := uintptr(unsafe.Pointer(unsafe.StringData(buf)))
	return p >= start && p < start+uintptr(len(buf))
}

var (
	benchPerf      *RestPerf
	fullPollData   []rest.PerfRecord
	propertiesData []rest.PerfRecord
)

func TestMain(m *testing.M) {
	conf.TestLoadHarvestConfig("testdata/config.yml")

	benchPerf = newRestPerf("Volume", "volume.yaml")
	counters := jsonToPerfRecords("testdata/volume-counters-1.json")
	_, _ = benchPerf.pollCounter(counters[0].Records.Array(), 0)
	now := time.Now().Truncate(time.Second)
	propertiesData = jsonToPerfRecords("testdata/volume-poll-properties.json.gz")
	fullPollData = jsonToPerfRecords("testdata/volume-poll-full.json.gz")
	fullPollData[0].Timestamp = now.UnixNano()
	mat := benchPerf.Matrix[benchPerf.Object]
	_, _ = benchPerf.pollInstance(mat, perfToJSON(propertiesData), 0)
	if count, _, _ := benchPerf.processPerfRecords(fullPollData, mat, mat, set.New()); count == 0 {
		fmt.Fprintln(os.Stderr, "TestMain: processPerfRecords processed no metrics")
		os.Exit(1)
	}
	_, _ = benchPerf.cookCounters(mat, mat)

	os.Exit(m.Run())
}

// b.Loop keeps the loop body from being optimized away, so results are not kept in a package-level sink.
// Retaining every iteration's matrices would grow the heap with b.N and add GC work to ns/op.
func BenchmarkRestPerf_PollData(b *testing.B) {
	now := time.Now().Truncate(time.Second)
	fullPollData[0].Timestamp = now.UnixNano()

	for b.Loop() {
		now = now.Add(time.Minute * 15)
		fullPollData[0].Timestamp = now.UnixNano()
		// Start from the collector's metric template so the timestamp metric that
		// processPerfRecords requires is registered, without carrying data or instances over.
		mat := benchPerf.Matrix[benchPerf.Object].CloneMetricTemplate()
		_, _ = benchPerf.pollInstance(mat, perfToJSON(propertiesData), 0)
		if count, _, _ := benchPerf.processPerfRecords(fullPollData, mat, mat, set.New()); count == 0 {
			b.Fatal("processPerfRecords processed no metrics")
		}
		if _, err := benchPerf.cookCounters(mat, mat); err != nil {
			b.Errorf("error: %v", err)
		}
	}
}

func TestRestPerf_pollData(t *testing.T) {
	conf.TestLoadHarvestConfig("testdata/config.yml")
	tests := []struct {
		name          string
		wantErr       bool
		pollInstance  string
		pollDataPath1 string
		pollDataPath2 string
		numInstances  int
		numMetrics    uint64
		sum           int64
		pollCounters  string
		pollCounters2 string
		counter       string
		record        bool
	}{
		{
			name:          "bytes_read",
			counter:       "bytes_read",
			pollCounters:  "testdata/volume-counters-1.json",
			pollCounters2: "testdata/volume-counters-2.json",
			pollInstance:  "testdata/volume-poll-instance.json",
			pollDataPath1: "testdata/volume-poll-1.json",
			pollDataPath2: "testdata/volume-poll-2.json",
			numInstances:  2,
			numMetrics:    40,
			sum:           26,
			record:        true,
		},
		{
			name:          "abc",
			counter:       "abc",
			pollCounters:  "testdata/volume-counters-1.json",
			pollCounters2: "testdata/volume-counters-2.json",
			pollInstance:  "testdata/volume-poll-instance.json",
			pollDataPath1: "testdata/volume-poll-1.json",
			pollDataPath2: "testdata/volume-poll-3.json",
			numInstances:  2,
			numMetrics:    42,
			sum:           526336,
			record:        false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRestPerf("Volume", "volume.yaml")

			counters := jsonToPerfRecords(tt.pollCounters)
			_, err := r.pollCounter(counters[0].Records.Array(), 0)
			assert.Nil(t, err)
			pollInstance := jsonToPerfRecords(tt.pollInstance)
			pollData := jsonToPerfRecords(tt.pollDataPath1)
			_, err = r.pollInstance(r.Matrix[r.Object], perfToJSON(pollInstance), 0)
			assert.Nil(t, err)

			prevMat := r.Matrix[r.Object]
			_, _, err = processAndCookCounters(r, pollData, prevMat)
			assert.Nil(t, err)

			counters = jsonToPerfRecords(tt.pollCounters2)
			_, err = r.pollCounter(counters[0].Records.Array(), 0)
			assert.Nil(t, err)

			future := time.Now().Add(time.Minute * 15)
			pollData = jsonToPerfRecords(tt.pollDataPath2)
			pollData[0].Timestamp = future.UnixNano()

			prevMat = r.Matrix[r.Object]
			got, metricCount, err := processAndCookCounters(r, pollData, prevMat)
			if err != nil {
				assert.True(t, tt.wantErr)
				return
			}

			m := got["Volume"]
			assert.Equal(t, len(m.GetInstances()), tt.numInstances)
			assert.Equal(t, metricCount, tt.numMetrics)

			var sum int64
			var names []string
			for n := range m.GetInstances() {
				names = append(names, n)
			}
			sort.Strings(names)
			metric := m.GetMetric(tt.counter)
			for _, name := range names {
				i := m.GetInstance(name)
				val, recorded := metric.GetValueInt64(i)
				assert.Equal(t, recorded, tt.record)
				sum += val
			}
			assert.Equal(t, sum, tt.sum)
		})
	}
}

func (r *RestPerf) testPollInstanceAndDataWithMetrics(t *testing.T, pollDataFile string, expectedExportedInst, expectedExportedMetrics int) {
	// Additional logic to count metrics
	prevMat := r.Matrix[r.Object]
	pollData := jsonToPerfRecords(pollDataFile)
	got, _, err := processAndCookCounters(r, pollData, prevMat)
	assert.Nil(t, err)

	totalMetrics := 0
	exportableInstance := 0
	mat := got[r.Object]
	if mat != nil {
		for _, instance := range mat.GetInstances() {
			if instance.IsExportable() {
				exportableInstance++
			}
		}
		for _, met := range mat.GetMetrics() {
			if !met.IsExportable() {
				continue
			}
			for _, instance := range mat.GetInstances() {
				if _, recorded := met.GetValueFloat64(instance); recorded {
					totalMetrics++
				}
			}
		}
	}

	assert.Equal(t, exportableInstance, expectedExportedInst)
	assert.Equal(t, totalMetrics, expectedExportedMetrics)
}

func TestPollCounter(t *testing.T) {
	var (
		err error
	)
	r := newRestPerf("Workload", "workload.yaml")

	counters := jsonToPerfRecords("testdata/partialAggregation/counters.json")
	_, err = r.pollCounter(counters[0].Records.Array(), 0)
	assert.Nil(t, err)
	assert.Equal(t, len(r.Prop.Metrics), len(r.perfProp.counterInfo))
}

type partialAggTestCase struct {
	name                    string
	dataFile                string
	expectedExportedInst    int
	expectedExportedMetrics int
}

func runPartialAggregationTests(t *testing.T, r *RestPerf, testDataDir string, cases []partialAggTestCase) {
	for _, tc := range cases {
		t.Log("Running " + tc.name)
		r.testPollInstanceAndDataWithMetrics(t, testDataDir+tc.dataFile, tc.expectedExportedInst, tc.expectedExportedMetrics)
		if t.Failed() {
			t.Fatal(tc.name + " failed")
		}
	}
}

func TestPartialAggregationSequence(t *testing.T) {
	conf.TestLoadHarvestConfig("testdata/config.yml")
	r := newRestPerf("Workload", "workload.yaml")

	counters := jsonToPerfRecords("testdata/partialAggregation/counters.json")
	_, err := r.pollCounter(counters[0].Records.Array(), 0)
	assert.Nil(t, err)
	pollInstance := jsonToPerfRecords("testdata/partialAggregation/poll-instance.json")
	_, err = r.pollInstance(r.Matrix[r.Object], perfToJSON(pollInstance), 0)
	assert.Nil(t, err)

	cases := []partialAggTestCase{
		{"First Poll", "poll-data-1.json", 0, 0},
		{"Complete Poll", "poll-data-1.json", 2, 48},
		{"Partial Poll", "poll-data-2.json", 0, 0},
		{"Partial Poll 2", "poll-data-2.json", 0, 0},
		{"First Complete Poll After Partial", "poll-data-1.json", 2, 0},
		{"Second Complete Poll After Partial", "poll-data-1.json", 2, 48},
		{"Partial Poll 3", "poll-data-2.json", 0, 0},
	}
	runPartialAggregationTests(t, r, "testdata/partialAggregation/", cases)
}

func TestAllowPartialAggregationSequence(t *testing.T) {
	conf.TestLoadHarvestConfig("testdata/config.yml")
	r := newRestPerf("SystemNode", "system_node.yaml")

	counters := jsonToPerfRecords("testdata/allowPartialAggregation/counters.json")
	_, err := r.pollCounter(counters[0].Records.Array(), 0)
	assert.Nil(t, err)
	pollInstance := jsonToPerfRecords("testdata/allowPartialAggregation/poll-instance.json")
	_, err = r.pollInstance(r.Matrix[r.Object], perfToJSON(pollInstance), 0)
	assert.Nil(t, err)

	cases := []partialAggTestCase{
		{"First Poll", "poll-data-1.json", 0, 0},
		{"Complete Poll", "poll-data-1.json", 4, 8},
		{"Partial Poll", "poll-data-2.json", 4, 6},
		{"Partial Poll 2", "poll-data-2.json", 4, 6},
		{"First Complete Poll After Partial", "poll-data-1.json", 4, 6},
		{"Second Complete Poll After Partial", "poll-data-1.json", 4, 8},
		{"Partial Poll 3", "poll-data-2.json", 4, 6},
	}
	runPartialAggregationTests(t, r, "testdata/allowPartialAggregation/", cases)
}

// Before PollCounter succeeds there is no timestamp metric. PollData skips instead of failing,
// so the counter task's error stays the reported status.
func TestPollDataSkipsUntilCountersLoad(t *testing.T) {
	r := newRestPerf("SystemNode", "system_node.yaml")

	got, err := r.PollData()
	assert.Nil(t, err)
	assert.Nil(t, got)
}

func TestPollDataWorkloadSkipsUntilInstancesLoad(t *testing.T) {
	r := newRestPerf("Workload", "workload.yaml")
	r.Prop.Query = qosQuery
	collectors.EnsureTimestampMetric(r.Matrix[r.Object], r.Logger)

	got, err := r.PollData()
	assert.Nil(t, err)
	assert.Nil(t, got)
}

func TestPollCounterEmptyRecords(t *testing.T) {
	r := newRestPerf("SystemNode", "system_node.yaml")
	_, err := r.pollCounter([]gjson.Result{}, 0)
	assert.True(t, errors.Is(err, errs.ErrNoMetric))
}

func TestPollCounterEmptySchemaKeepsCounters(t *testing.T) {
	tests := []struct {
		name     string
		response string
	}{
		{name: "empty counter_schemas", response: `{"name": "system:node", "counter_schemas": []}`},
		{name: "missing counter_schemas", response: `{"name": "system:node"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRestPerf("SystemNode", "system_node.yaml")
			want := len(r.Prop.Metrics)
			assert.True(t, want > 0)

			_, err := r.pollCounter([]gjson.Result{gjson.Parse(tt.response)}, 0)
			assert.True(t, errors.Is(err, errs.ErrNoMetric))
			assert.Equal(t, len(r.Prop.Metrics), want)
		})
	}
}

func newRestPerf(object string, path string) *RestPerf {
	var err error
	homePath := "../../../"
	conf.TestLoadHarvestConfig("testdata/config.yml")
	opts := options.New(options.WithConfPath(homePath + "/conf"))
	// An additional histogram metric is being tested, so load the data from the test dataset.
	if path == "volume.yaml" {
		opts = options.New(options.WithConfPath("testdata/conf"))
	}
	opts.Poller = pollerName
	opts.HomePath = "testdata"
	opts.IsTest = true

	ac := collector.New("RestPerf", object, opts, params(object, path), nil, conf.Remote{})
	r := RestPerf{}
	err = r.Init(ac)
	if err != nil {
		panic(err)
	}
	return &r
}

func jsonToPerfRecords(path string) []rest.PerfRecord {
	var (
		p rest.PerfRecord
	)
	perfRecords := make([]rest.PerfRecord, 0, 1)
	gson := collectors.JSONToGson(path, false)
	p = rest.PerfRecord{Records: gson[0], Timestamp: time.Now().UnixNano()}
	perfRecords = append(perfRecords, p)

	return perfRecords
}

func params(object string, path string) *node.Node {
	yml := `
schedule:
  - counter: 9999h
  - instance: 9999h
  - data: 9999h
objects:
  %s: %s
`
	yml = fmt.Sprintf(yml, object, path)
	root, err := tree.LoadYaml([]byte(yml))
	if err != nil {
		panic(err)
	}
	return root
}

func TestQosVolume(t *testing.T) {
	conf.TestLoadHarvestConfig("testdata/config.yml")
	tests := []struct {
		name          string
		wantErr       bool
		pollDataPath1 string
		pollDataPath2 string
		numInstances  int
		numMetrics    uint64
		sum           int64
		pollCounters  string
		pollInstance  string
	}{
		{
			name:          "qos_volume_read_latency",
			pollCounters:  "testdata/qos-volume-counters.json",
			pollInstance:  "testdata/qos-volume-getInstances.json",
			pollDataPath1: "testdata/qos-volume-poll-1.json",
			pollDataPath2: "testdata/qos-volume-poll-2.json",
			numInstances:  9,
			numMetrics:    243,
			sum:           18,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRestPerf("WorkloadVolume", "workload_volume.yaml")

			counters := jsonToPerfRecords(tt.pollCounters)
			_, err := r.pollCounter(counters[0].Records.Array(), 0)
			assert.Nil(t, err)

			pollInst := jsonToPerfRecords(tt.pollInstance)
			_, err = r.pollInstance(r.Matrix[r.Object], perfToJSON(pollInst), 0)
			assert.Nil(t, err)

			pollData := jsonToPerfRecords(tt.pollDataPath1)
			now := time.Now().Truncate(time.Second)
			pollData[0].Timestamp = now.UnixNano()
			prevMat := r.Matrix[r.Object]

			_, _, err = processAndCookCounters(r, pollData, prevMat)
			assert.Nil(t, err)

			future := now.Add(time.Minute * 1)
			pollData = jsonToPerfRecords(tt.pollDataPath2)
			pollData[0].Timestamp = future.UnixNano()

			prevMat = r.Matrix[r.Object]
			got, metricCount, err := processAndCookCounters(r, pollData, prevMat)
			if err != nil {
				assert.True(t, tt.wantErr)
				return
			}

			m := got["WorkloadVolume"]
			assert.Equal(t, len(m.GetInstances()), tt.numInstances)
			assert.Equal(t, metricCount, tt.numMetrics)

			var sum int64
			var names []string
			for n := range m.GetInstances() {
				names = append(names, n)
			}
			sort.Strings(names)
			readLatency := m.GetMetric("read_latency")
			for _, name := range names {
				i := m.GetInstance(name)
				val, recorded := readLatency.GetValueInt64(i)
				assert.True(t, recorded)
				sum += val
			}
			assert.Equal(t, sum, tt.sum)
		})
	}
}

func TestSkipsSequence(t *testing.T) {
	r := newRestPerf("Qtree", "qtree.yaml")

	counters := jsonToPerfRecords("testdata/skips/pollCounter.json")
	_, err := r.pollCounter(counters[0].Records.Array(), 0)
	assert.Nil(t, err)

	// First Poll
	t.Log("Running First Poll")
	r.testPollInstanceAndDataWithMetrics(t, "testdata/skips/pollData1.json", 0, 0)
	if t.Failed() {
		t.Fatal("First Poll failed")
	}

	// Complete Poll
	t.Log("Running Complete Poll")
	r.testPollInstanceAndDataWithMetrics(t, "testdata/skips/pollData1.json", 1, 4)
	if t.Failed() {
		t.Fatal("Complete Poll failed")
	}

	// Skips Poll
	t.Log("Running Skips Poll")
	r.testPollInstanceAndDataWithMetrics(t, "testdata/skips/pollData2.json", 1, 3)
	if t.Failed() {
		t.Fatal("Skips Poll failed")
	}

	// Skips Poll 2
	t.Log("Running Skips Poll 2")
	r.testPollInstanceAndDataWithMetrics(t, "testdata/skips/pollData3.json", 1, 3)
	if t.Failed() {
		t.Fatal("Skips Poll 2 failed")
	}

	t.Log("Running Poll 3")
	r.testPollInstanceAndDataWithMetrics(t, "testdata/skips/pollData4.json", 1, 4)
	if t.Failed() {
		t.Fatal("Poll 3 failed")
	}
}

func processAndCookCounters(r *RestPerf, pollData []rest.PerfRecord, prevMat *matrix.Matrix) (map[string]*matrix.Matrix, uint64, error) {
	curMat := prevMat.CloneForCollection()
	curMat.Reset()
	metricCount, _, _ := r.processPerfRecords(pollData, curMat, prevMat, set.New())
	got, err := r.cookCounters(curMat, prevMat)
	return got, metricCount, err
}

func TestHandleError(t *testing.T) {
	tests := []struct {
		code         errs.OntapRestCode
		wantNotAvail bool
		wantRestCode bool
	}{
		{code: errs.TableNotFound, wantNotAvail: true},
		// APINotFound keeps the REST error, so handlePollError reports "API not found" like the Rest collector.
		{code: errs.APINotFound, wantRestCode: true},
	}
	r := &RestPerf{}
	for _, tt := range tests {
		t.Run(tt.code.Name, func(t *testing.T) {
			restErr := errs.NewRest().StatusCode(404).Message(tt.code.Name).Code(tt.code.Code).API("api/cluster/counter/tables/fcvi").Build()
			_, err := r.handleError(restErr, "api/cluster/counter/tables/fcvi")
			assert.Equal(t, errors.Is(err, errs.ErrObjectNotAvailable), tt.wantNotAvail)
			assert.Equal(t, errs.IsRestErr(err, tt.code), tt.wantRestCode)
			if !tt.wantNotAvail {
				// Poller.truncateReason cuts at the first ":", so the prefix before ":" becomes the reason label.
				prefix, _, _ := strings.Cut(err.Error(), ":")
				assert.Equal(t, prefix, "failed to fetch data")
			}
		})
	}
}

// A missing table at the data poll stands by like the counter and instance polls, instead of failing.
func TestPollDataTableMissingIsNotAvailable(t *testing.T) {
	r := newRestPerf("SystemNode", "system_node.yaml")

	counters := jsonToPerfRecords("testdata/allowPartialAggregation/counters.json")
	_, err := r.pollCounter(counters[0].Records.Array(), 0)
	assert.Nil(t, err)
	pollInstance := jsonToPerfRecords("testdata/allowPartialAggregation/poll-instance.json")
	_, err = r.pollInstance(r.Matrix[r.Object], perfToJSON(pollInstance), 0)
	assert.Nil(t, err)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error":{"message":%q,"code":"%d"}}`, errs.TableNotFound.Name, errs.TableNotFound.Code)
	}))
	t.Cleanup(server.Close)

	poller := &conf.Poller{
		Addr:           strings.TrimPrefix(server.URL, "https://"),
		Username:       "test-user",
		Password:       "test-password",
		UseInsecureTLS: new(true),
	}
	client, err := rest.New(poller, 5*time.Second, auth.NewCredentials(poller, slog.New(slog.DiscardHandler)))
	assert.Nil(t, err)
	r.Client = client

	_, err = r.PollData()

	assert.ErrorIs(t, err, errs.ErrObjectNotAvailable)
}
