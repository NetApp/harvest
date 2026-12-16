package statperf

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors"
	rest2 "github.com/netapp/harvest/v2/cmd/collectors/rest"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/cmd/poller/plugin/aggregator"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
)

const (
	pollerName = "test"
)

func TestStatPerf_pollData(t *testing.T) {
	conf.TestLoadHarvestConfig("testdata/config.yml")
	tests := []struct {
		object        string
		path          string
		name          string
		wantErr       bool
		pollInstance  string
		pollDataPath1 string
		pollDataPath2 string
		numInstances  int
		numMetrics    uint64
		sum           int64
		pollCounters  string
		counter       string
		record        bool
	}{
		{
			object:        "flexcache_per_volume",
			path:          "flexcache.yaml",
			name:          "blocks_requested_from_client",
			counter:       "blocks_requested_from_client",
			pollCounters:  "testdata/counters.txt",
			pollInstance:  "testdata/instances.txt",
			pollDataPath1: "testdata/data.txt",
			pollDataPath2: "testdata/data-2.txt",
			numInstances:  6,
			numMetrics:    108,
			sum:           30000000,
			record:        true,
		},
		{
			object:        "flexcache_per_volume",
			path:          "flexcache.yaml",
			name:          "blocks_requested_from_client",
			counter:       "blocks_requested_from_client",
			pollCounters:  "testdata/counters_1.txt",
			pollInstance:  "testdata/instances_1.txt",
			pollDataPath1: "testdata/data_1.txt",
			pollDataPath2: "testdata/data-2.txt",
			numInstances:  6,
			numMetrics:    108,
			sum:           30000000,
			record:        true,
		},
		{
			object:        "flexcache_per_volume",
			path:          "flexcache.yaml",
			name:          "blocks_requested_from_client",
			counter:       "blocks_requested_from_client",
			pollCounters:  "testdata/counters_2.txt",
			pollInstance:  "testdata/instances_2.txt",
			pollDataPath1: "testdata/data_2.txt",
			pollDataPath2: "testdata/data-2.txt",
			numInstances:  6,
			numMetrics:    108,
			sum:           30000000,
			record:        true,
		},
		{
			object:        "flexcache_per_volume",
			path:          "flexcache.yaml",
			name:          "blocks_requested_from_client",
			counter:       "blocks_requested_from_client",
			pollCounters:  "testdata/counters_2.txt",
			pollInstance:  "testdata/instances_2.txt",
			pollDataPath1: "testdata/data.txt",
			pollDataPath2: "testdata/data-2-partial.txt",
			numInstances:  0,
			numMetrics:    108,
			sum:           30000000,
			record:        false,
		},
		{
			object:        "lun",
			path:          "lun.yaml",
			name:          "read_align_histo",
			counter:       "read_align_histo#0",
			pollCounters:  "testdata/array/lun_counters.txt",
			pollInstance:  "testdata/array/lun_instances.txt",
			pollDataPath1: "testdata/array/lun_data.txt",
			pollDataPath2: "testdata/array/lun_data_1.txt",
			numInstances:  5,
			numMetrics:    195,
			sum:           90,
			record:        true,
		},
		{
			object:        "lun",
			path:          "lun.yaml",
			name:          "read_ops",
			counter:       "read_ops",
			pollCounters:  "testdata/array/lun_counters.txt",
			pollInstance:  "testdata/array/lun_instances.txt",
			pollDataPath1: "testdata/partialAggregation/data_1.txt",
			pollDataPath2: "testdata/partialAggregation/data_2.txt",
			numInstances:  0,
			numMetrics:    195,
			sum:           10000,
			record:        false,
		},
		{
			object:        "node",
			path:          "system_node.yaml",
			name:          "cpu_busy",
			counter:       "cpu_busy",
			pollCounters:  "testdata/allowPartialAggregation/counters.txt",
			pollInstance:  "testdata/allowPartialAggregation/instances.txt",
			pollDataPath1: "testdata/allowPartialAggregation/data_1.txt",
			pollDataPath2: "testdata/allowPartialAggregation/data_2.txt",
			numInstances:  3,
			numMetrics:    150,
			sum:           26,
			record:        true,
		},
		{
			object:        "nvm_mirror",
			path:          "nvm_mirror.yaml",
			name:          "write_throughput",
			counter:       "write_throughput",
			pollCounters:  "testdata/space/counters.txt",
			pollInstance:  "testdata/space/instances.txt",
			pollDataPath1: "testdata/space/data_1.txt",
			pollDataPath2: "testdata/space/data_2.txt",
			numInstances:  2,
			numMetrics:    8,
			sum:           2711128,
			record:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStatPerf(tt.object, tt.path)

			counters, err := getDataJSON(tt.pollCounters)
			assert.Nil(t, err)

			err = s.pollCounter(counters, 0)
			assert.Nil(t, err)

			instances, err := getDataJSON(tt.pollInstance)
			assert.Nil(t, err)

			_, err = s.pollInstance(s.Matrix[s.Object], instances, nil, 0)
			assert.Nil(t, err)

			data, err := getDataJSON(tt.pollDataPath1)
			assert.Nil(t, err)

			prevMat := s.Matrix[s.Object]
			_, _, err = processAndCookCounters(s, data, prevMat)
			assert.Nil(t, err)

			data2, err := getDataJSON(tt.pollDataPath2)
			assert.Nil(t, err)

			prevMat = s.Matrix[s.Object]
			got, metricCount, err := processAndCookCounters(s, data2, prevMat)
			if err != nil {
				assert.True(t, tt.wantErr)
				return
			}

			m := got[tt.object]
			var exportInstances int
			// collect exported instances
			for _, instance := range m.GetInstances() {
				if instance.IsExportable() {
					exportInstances++
				}
			}
			assert.Equal(t, exportInstances, tt.numInstances)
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

func TestPollCounter(t *testing.T) {
	var (
		err error
	)
	s := newStatPerf("flexcache_per_volume", "flexcache.yaml")

	counters, err := getDataJSON("testdata/counters.txt")
	assert.Nil(t, err)
	err = s.pollCounter(counters, 0)
	assert.Nil(t, err)

	assert.Equal(t, len(s.Prop.Metrics), len(s.perfProp.counterInfo))
}

func TestStatPerf_EmptyRecords(t *testing.T) {
	s := newStatPerf("flexcache_per_volume", "flexcache.yaml")

	err := s.pollCounter([]gjson.Result{}, 0)
	assert.True(t, errors.Is(err, errs.ErrNoMetric))

	_, err = s.pollInstance(s.Matrix[s.Object], []gjson.Result{}, nil, 0)
	assert.True(t, errors.Is(err, errs.ErrNoInstance))
}

func TestCounterErr(t *testing.T) {
	err := counterErr(errs.NewRest().Code(8585320).Build())
	assert.True(t, errors.Is(err, errs.ErrObjectNotAvailable))

	for _, code := range []int64{4, 999} {
		in := errs.NewRest().Code(code).Build()
		assert.Equal(t, counterErr(in), in)
	}
}

func TestInstanceErr(t *testing.T) {
	s := newStatPerf("flexcache_per_volume", "flexcache.yaml")
	tests := []struct {
		name string
		code int64
		want error
	}{
		{name: "counter collection disabled", code: 8585360, want: errs.ErrObjectNotAvailable},
		{name: "instance name does not exist", code: 8585355, want: errs.ErrObjectNotAvailable},
		{name: "entry does not exist", code: 4, want: errs.ErrNoInstance},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.instanceErr(errs.NewRest().Code(tt.code).Build())
			assert.True(t, errors.Is(err, tt.want))
		})
	}

	t.Run("other code unchanged", func(t *testing.T) {
		in := errs.NewRest().Code(999).Build()
		assert.Equal(t, s.instanceErr(in), in)
	})
}

func TestStatPerf_PollDataSkipsUntilInstancesLoad(t *testing.T) {
	s := newStatPerf("flexcache_per_volume", "flexcache.yaml")
	if _, err := s.Matrix[s.Object].NewMetricUint64(collectors.TimestampMetricName); err != nil {
		t.Fatal(err)
	}

	got, err := s.PollData()
	assert.Nil(t, err)
	assert.Nil(t, got)
}

// Instances are loaded but PollCounter has not succeeded, so there is no timestamp metric.
// PollData skips instead of failing, so the counter task's error stays the reported status.
func TestStatPerf_PollDataSkipsUntilCountersLoad(t *testing.T) {
	s := newStatPerf("flexcache_per_volume", "flexcache.yaml")
	s.instanceNames.Add("vol1")

	got, err := s.PollData()
	assert.Nil(t, err)
	assert.Nil(t, got)
}

func TestStatPerf_InstanceParseErrorKeepsInstanceNames(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	pollFlexlog(t, s)
	before := s.instanceNames.Size()
	assert.True(t, before > 0)

	_, err := s.pollInstance(s.Matrix[s.Object], []gjson.Result{gjson.Parse(`"no header here"`)}, nil, 0)
	assert.NotNil(t, err)
	assert.Equal(t, s.instanceNames.Size(), before)
}

func getDataJSON(filePath string) ([]gjson.Result, error) {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	jsonContent := `"` + strings.ReplaceAll(strings.TrimSpace(string(content)), `"`, ``) + `"`
	var counters = []gjson.Result{gjson.Parse(jsonContent)}
	return counters, nil
}

func newStatPerf(object string, path string) *StatPerf {
	var err error
	homePath := "../../../"
	conf.TestLoadHarvestConfig("testdata/config.yml")
	opts := options.New(options.WithConfPath(homePath + "/conf"))
	opts.Poller = pollerName
	opts.HomePath = "testdata"
	opts.IsTest = true

	ac := collector.New("StatPerf", object, opts, params(object, path), nil, conf.Remote{})
	s := StatPerf{}
	err = s.Init(ac)
	if err != nil {
		panic(err)
	}
	return &s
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

func processAndCookCounters(s *StatPerf, pollData []gjson.Result, prevMat *matrix.Matrix) (map[string]*matrix.Matrix, uint64, error) {
	curMat := prevMat.CloneForCollection()
	curMat.Reset()
	metricCount, _, _ := s.processPerfRecords(pollData, curMat, prevMat)
	got, err := s.cookCounters(curMat, prevMat)
	return got, metricCount, err
}

func pollFlexlog(t *testing.T, s *StatPerf) *matrix.Matrix {
	t.Helper()
	counters, err := getDataJSON("testdata/flexlog/counters.txt")
	assert.Nil(t, err)
	assert.Nil(t, s.pollCounter(counters, 0))

	instances, err := getDataJSON("testdata/flexlog/instances.txt")
	assert.Nil(t, err)
	_, err = s.pollInstance(s.Matrix[s.Object], instances, nil, 0)
	assert.Nil(t, err)

	var got map[string]*matrix.Matrix
	for _, path := range []string{"testdata/flexlog/data_1.txt", "testdata/flexlog/data_2.txt"} {
		data, err := getDataJSON(path)
		assert.Nil(t, err)
		got, _, err = processAndCookCounters(s, data, s.Matrix[s.Object])
		assert.Nil(t, err)
	}
	return got[s.Object]
}

func flexlogValue(t *testing.T, m *matrix.Matrix, key string, nodeName string) float64 {
	t.Helper()
	metric := m.GetMetric(key)
	if metric == nil {
		t.Fatalf("metric %s missing", key)
	}
	for _, instance := range m.GetInstances() {
		if instance.GetLabel("node") == nodeName {
			v, ok := metric.GetValueFloat64(instance)
			assert.True(t, ok)
			return v
		}
	}
	t.Fatalf("instance for node %s missing", nodeName)
	return 0
}

func TestCookCounters_ArrayBaseCounter(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	s.arrayLabels = nil
	m := pollFlexlog(t, s)

	tests := []struct {
		key  string
		node string
		want float64
	}{
		{"ldma_latency#wafl_spinnp_write", "panaffa400x05", 4646045.0 / 113031},
		{"rdma_latency#wafl_spinnp_write", "panaffa400x05", 5044872.0 / 113031},
		{"ldma_latency#wafl_write", "panaffa400x05", 14639.0 / 1435},
		{"ldma_latency#wafl_spinnp_write", "panaffa400x06", 1697122.0 / 37701},
		{"ldma_latency#wafl_write", "panaffa400x06", 5045.0 / 497},
		{"ldma_latency#null_message", "panaffa400x05", 0},
		{"logging_count#wafl_spinnp_write", "panaffa400x05", 113031},
	}
	for _, tt := range tests {
		got := flexlogValue(t, m, tt.key, tt.node)
		assert.True(t, math.Abs(got-tt.want) < 1e-9)
	}
}

func TestCookCounters_ArrayBaseLatencyThreshold(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	s.arrayLabels = nil
	// 61 s between samples, so an element needs more than 610 logging_count ops
	s.perfProp.latencyIoReqd = 10
	m := pollFlexlog(t, s)

	got := flexlogValue(t, m, "ldma_latency#wafl_write", "panaffa400x05")
	assert.True(t, math.Abs(got-14639.0/1435) < 1e-9)

	got = flexlogValue(t, m, "ldma_latency#wafl_write", "panaffa400x06")
	assert.Equal(t, got, 0.0)
}

func TestCookCounters_ArrayBaseAggregator(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	m := pollFlexlog(t, s)
	for _, instance := range m.GetInstances() {
		instance.SetLabel("cluster", "cluster_1")
	}

	params := node.NewS("Aggregator")
	params.NewChildS("", "cluster")
	agg := &aggregator.Aggregator{AbstractPlugin: plugin.New("Test", nil, params, nil, m.Object, nil)}
	assert.Nil(t, agg.Init(conf.Remote{}))

	results, _, err := agg.Run(map[string]*matrix.Matrix{m.Object: m})
	assert.Nil(t, err)
	assert.Equal(t, len(results), 1)

	cluster := results[0].GetInstance("cluster_1")
	assert.NotNil(t, cluster)
	got, ok := results[0].GetMetric("ldma_latency#wafl_spinnp_write").GetValueFloat64(cluster)
	assert.True(t, ok)
	// weighted by each node's logging_count delta
	assert.True(t, math.Abs(got-(4646045.0+1697122.0)/(113031+37701)) < 1e-9)
}

func TestDenominatorKey(t *testing.T) {
	m := matrix.New("uuid", "object", "object")
	for _, key := range []string{"lat#a", "lat#b", "count#a", "ops", "scalar_lat"} {
		metric, err := m.NewMetricFloat64(key)
		assert.Nil(t, err)
		metric.SetArray(strings.Contains(key, arrayKeyToken))
	}

	tests := []struct {
		key         string
		denominator string
		want        string
	}{
		{"lat#a", "count", "count#a"},
		{"lat#b", "count", "count"},
		{"lat#a", "ops", "ops"},
		{"scalar_lat", "ops", "ops"},
		{"lat#a", "", ""},
	}
	for _, tt := range tests {
		got := denominatorKey(m, m.GetMetric(tt.key), tt.key, &counter{denominator: tt.denominator})
		assert.Equal(t, got, tt.want)
	}
}

func arrayKeys(m *matrix.Matrix) []string {
	var keys []string
	for key := range m.GetMetrics() {
		if strings.Contains(key, arrayKeyToken) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func TestArrayLabels_Template(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	assert.Equal(t, s.arrayLabels["ldma_latency"], []string{"wafl_spinnp_write"})
	m := pollFlexlog(t, s)

	assert.Equal(t, arrayKeys(m), []string{
		"ldma_latency#wafl_spinnp_write",
		"logging_count#wafl_spinnp_write",
		"rdma_latency#wafl_spinnp_write",
	})
	got := flexlogValue(t, m, "ldma_latency#wafl_spinnp_write", "panaffa400x05")
	assert.True(t, math.Abs(got-4646045.0/113031) < 1e-9)
}

func TestArrayLabels_BaseKeepsEveryNeededLabel(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	s.arrayLabels = map[string][]string{
		"ldma_latency":        {"wafl_write"},
		"ldma_actual_latency": {"wafl_write"},
		"rdma_latency":        {"wafl_spinnp_write"},
		"rdma_actual_latency": {"wafl_spinnp_write"},
	}
	m := pollFlexlog(t, s)

	assert.Equal(t, arrayKeys(m), []string{
		"ldma_latency#wafl_write",
		"logging_count#wafl_spinnp_write",
		"logging_count#wafl_write",
		"rdma_latency#wafl_spinnp_write",
	})
	got := flexlogValue(t, m, "ldma_latency#wafl_write", "panaffa400x05")
	assert.True(t, math.Abs(got-14639.0/1435) < 1e-9)
	got = flexlogValue(t, m, "rdma_latency#wafl_spinnp_write", "panaffa400x05")
	assert.True(t, math.Abs(got-5044872.0/113031) < 1e-9)
}

func TestArrayLabels_UnlistedCounterUnchanged(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	s.arrayLabels = map[string][]string{"ldma_latency": {"wafl_spinnp_write"}}
	m := pollFlexlog(t, s)

	var rdma, base int
	for _, key := range arrayKeys(m) {
		switch {
		case strings.HasPrefix(key, "ldma_latency#"):
			assert.Equal(t, key, "ldma_latency#wafl_spinnp_write")
		case strings.HasPrefix(key, "rdma_latency#"):
			rdma++
		case strings.HasPrefix(key, "logging_count#"):
			base++
		}
	}
	// rdma_latency has no rule, so it and its base logging_count keep all four labels
	assert.Equal(t, rdma, 4)
	assert.Equal(t, base, 4)
}

func TestArrayLabels_CollectedBase(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	s.Prop.Counters["logging_count"] = "logging_count"
	s.Prop.Metrics["logging_count"] = &rest2.Metric{Name: "logging_count", Label: "logging_count", Exportable: true}
	s.arrayLabels["logging_count"] = []string{"null_message"}
	m := pollFlexlog(t, s)

	assert.Equal(t, arrayKeys(m), []string{
		"ldma_latency#wafl_spinnp_write",
		"logging_count#null_message",
		"logging_count#wafl_spinnp_write",
		"rdma_latency#wafl_spinnp_write",
	})
	assert.True(t, m.GetMetric("logging_count#null_message").IsExportable())
	// kept for the ldma_latency and rdma_latency averages, but not exported
	assert.False(t, m.GetMetric("logging_count#wafl_spinnp_write").IsExportable())
	got := flexlogValue(t, m, "ldma_latency#wafl_spinnp_write", "panaffa400x05")
	assert.True(t, math.Abs(got-4646045.0/113031) < 1e-9)
}

func TestBuildArrayFilters(t *testing.T) {
	counters := map[string]*counter{
		"lat":       {name: "lat", counterType: "array", denominator: "count", labels: []string{"a", "b", "c"}},
		"count":     {name: "count", counterType: "array", labels: []string{"a", "b", "c"}},
		"hist":      {name: "hist", counterType: "array", description: "Latency histogram", labels: []string{"<1ms", "<2ms"}},
		"scalar":    {name: "scalar"},
		"timing":    {name: "timing", counterType: "array", labels: []string{"wafl_exempt.run", "wafl_hipri.run"}},
		"ops":       {name: "ops", counterType: "array", denominator: "ops_count", labels: []string{"a", "b"}},
		"ops_count": {name: "ops_count", counterType: "array", labels: []string{"a", "b"}},
	}
	collected := map[string]string{"lat": "lat", "hist": "hist", "scalar": "scalar", "timing": "timing", "ops": "ops"}
	rules := map[string][]string{
		"lat":     {"a", "typo"},
		"count":   {"b"},
		"hist":    {"<1ms"},
		"scalar":  {"x"},
		"missing": {"x"},
		"timing":  {"run.wafl_exempt"},
		"ops":     {"typo1", "typo2"},
	}
	var buf bytes.Buffer
	filters := buildArrayFilters(rules, counters, collected, slog.New(slog.NewTextHandler(&buf, nil)))

	keep := func(name string) []string {
		f := filters[name]
		if f == nil {
			return nil
		}
		v := f.keep.Values()
		sort.Strings(v)
		return v
	}
	assert.Equal(t, len(filters), 3)
	assert.Equal(t, keep("lat"), []string{"a"})
	// count isn't collected: its own rule is ignored and it keeps what lat needs
	assert.Equal(t, keep("count"), []string{"a"})
	assert.Equal(t, keep("timing"), []string{"wafl_exempt.run"})
	// no value of ops's rule matches: the rule is ignored, so ops and its base keep every element
	assert.Nil(t, keep("ops"))
	assert.Nil(t, keep("ops_count"))

	logs := buf.String()
	for _, want := range []string{
		`level=ERROR msg="array_labels rule for a base counter that is not collected, ignoring it" counter=count`,
		`level=ERROR msg="array_labels rule for a histogram counter, ignoring it" counter=hist`,
		`level=WARN msg="array_labels rule for a counter that is not an array counter in the template, ignoring it" counter=scalar`,
		`level=WARN msg="array_labels rule for a counter that is not an array counter in the template, ignoring it" counter=missing`,
		`level=WARN msg="array_labels value matches no label of the counter" counter=lat value=typo`,
		`level=ERROR msg="array_labels rule matches no labels of the counter, ignoring it" counter=ops`,
	} {
		assert.True(t, strings.Contains(logs, want))
	}
}

func TestArrayLabels_NormalizedValues(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	root, err := tree.LoadYaml([]byte(`
array_labels:
  cp_count:
    include_equals:
      - back-to-back CP
      - WAFL_TIMER generated CP
`))
	assert.Nil(t, err)
	s.Params = root
	rules := s.loadArrayLabels()
	assert.Equal(t, rules["cp_count"], []string{"back_to_back_cp", "wafl_timer_generated_cp"})

	content, err := os.ReadFile("testdata/array/wafl_counters.txt")
	assert.Nil(t, err)
	catalog, err := s.ParseCounters(string(content))
	assert.Nil(t, err)
	counters := map[string]*counter{
		"cp_count": {name: "cp_count", counterType: "array", labels: strings.Split(catalog["cp_count"].Label, ",")},
	}
	var buf bytes.Buffer
	filters := buildArrayFilters(rules, counters, map[string]string{"cp_count": "cp_count"}, slog.New(slog.NewTextHandler(&buf, nil)))

	v := filters["cp_count"].keep.Values()
	sort.Strings(v)
	assert.Equal(t, v, []string{"back_to_back_cp", "wafl_timer_generated_cp"})
	assert.Equal(t, buf.String(), "")
}

func TestArrayLabels_PaddedValues(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	root, err := tree.LoadYaml([]byte(`
array_labels:
  rdma_latency:
    include_equals:
      - " WAFL_SPINNP_READ "
      - "  "
`))
	assert.Nil(t, err)
	s.Params = root
	rules := s.loadArrayLabels()
	assert.Equal(t, rules["rdma_latency"], []string{"wafl_spinnp_read"})
}

func TestArrayLabels_ScalarIncludeEquals(t *testing.T) {
	s := newStatPerf("wafl_flexlog", "wafl_flexlog.yaml")
	var buf bytes.Buffer
	s.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	root, err := tree.LoadYaml([]byte(`
array_labels:
  ldma_latency:
    include_equals: WAFL_WRITE
`))
	assert.Nil(t, err)
	s.Params = root
	rules := s.loadArrayLabels()
	_, ok := rules["ldma_latency"]
	assert.False(t, ok)
	assert.True(t, strings.Contains(buf.String(), "include_equals must be a list"))
	assert.True(t, strings.Contains(buf.String(), "counter=ldma_latency"))
}

func TestExportedArrayLabel(t *testing.T) {
	assert.Equal(t, exportedArrayLabel("wafl_spinnp_write"), "wafl_spinnp_write")
	assert.Equal(t, exportedArrayLabel("wafl_exempt.run"), "run.wafl_exempt")
}

func TestParseRows_MultiLineInstanceUUID(t *testing.T) {
	s := newStatPerf("nvm_mirror", "nvm_mirror.yaml")

	content, err := os.ReadFile("testdata/nvm_mirror_data.txt")
	assert.Nil(t, err)

	groups, err := s.parseRows(string(content))
	assert.Nil(t, err)
	assert.Equal(t, len(groups), 2)

	assert.Equal(t, groups[0]["instance_name"], "NVM Mirror")
	assert.Equal(t, groups[0]["instance_uuid"], "sa-tme-flexpod-a800-rdma-01:kernel:NVM Mirror")
	assert.Equal(t, groups[0]["node_name"], "sa-tme-flexpod-a800-rdma-01")
	assert.Equal(t, groups[0]["write_throughput"], "13847639326958")

	assert.Equal(t, groups[1]["instance_name"], "NVM Mirror")
	assert.Equal(t, groups[1]["instance_uuid"], "sa-tme-flexpod-a800-rdma-02:kernel:NVM Mirror")
	assert.Equal(t, groups[1]["node_name"], "sa-tme-flexpod-a800-rdma-02")
	assert.Equal(t, groups[1]["write_throughput"], "629627001678")
}

func loadQosWorkloads(t *testing.T, path string) map[string]gjson.Result {
	t.Helper()
	content, err := os.ReadFile(path)
	assert.Nil(t, err)
	workloads := make(map[string]gjson.Result)
	for line := range strings.SplitSeq(strings.TrimSpace(string(content)), "\n") {
		r := gjson.Parse(line)
		workloads[r.Get("uuid").ClonedString()] = r
	}
	return workloads
}

const (
	wqUserspaceUUID = "8ab02089-df7c-11f1-8f93-005056bd11ba"
	wqRootVolUUID   = "94929e78-df7d-11f1-8f93-005056bd11ba"
	// _WAFL_SCAN is in the perf catalog and data fixtures but has no QoS workload
	wqWaflScanUUID = "8ab1af67-df7c-11f1-8f93-005056bd11ba"
	// _USERSPACE_APPS iops_total delta between the two data fixtures, which are 61 seconds apart (about 511 IOPS)
	wqUserspaceIopsDelta = 128727953 - 128696761
)

// pollWorkloadQueueInstances runs the counter and instance polls on the workload_queue_combined
// fixtures, captured from an ONTAP 9.21.1 cluster.
func pollWorkloadQueueInstances(t *testing.T, latencyIoReqd int) *StatPerf {
	t.Helper()
	s := newStatPerf("workload_queue_combined", "workload_queue_combined.yaml")
	s.perfProp.latencyIoReqd = latencyIoReqd

	counters, err := getDataJSON("testdata/workload_queue/counters.txt")
	assert.Nil(t, err)
	assert.Nil(t, s.pollCounter(counters, 0))

	instances, err := getDataJSON("testdata/workload_queue/instances.txt")
	assert.Nil(t, err)
	qos := loadQosWorkloads(t, "testdata/workload_queue/qos_workloads.json")
	_, err = s.pollInstance(s.Matrix[s.Object], instances, qos, 0)
	assert.Nil(t, err)
	return s
}

// cookWorkloadQueueData runs both data fixtures and returns the cooked matrix of the second poll.
func cookWorkloadQueueData(t *testing.T, s *StatPerf) *matrix.Matrix {
	t.Helper()
	data1, err := getDataJSON("testdata/workload_queue/data_1.txt")
	assert.Nil(t, err)
	_, _, err = processAndCookCounters(s, data1, s.Matrix[s.Object])
	assert.Nil(t, err)

	data2, err := getDataJSON("testdata/workload_queue/data_2.txt")
	assert.Nil(t, err)
	got, _, err := processAndCookCounters(s, data2, s.Matrix[s.Object])
	assert.Nil(t, err)
	return got["workload_queue_combined"]
}

// _WAFL_SCAN is in the perf catalog fixture but missing from the QoS workloads, so it is not collected.
func TestStatPerf_WorkloadQueueCombined(t *testing.T) {
	s := pollWorkloadQueueInstances(t, collectors.DefaultLatencyIOReqd)

	// the instance poll keeps only instances with a QoS workload, and data is requested for those
	polled := s.Matrix[s.Object]
	assert.Equal(t, len(polled.GetInstances()), 2)
	assert.Equal(t, s.instanceNames.Size(), 2)
	assert.False(t, s.instanceNames.Has("_WAFL_SCAN"))

	root := polled.GetInstance(wqRootVolUUID)
	assert.NotNil(t, root)
	assert.Equal(t, root.GetLabels(), map[string]string{
		"class":        "autovolume",
		"policy_group": "User-Best-Effort",
		"svm":          "vs0",
		"volume":       "root_vs0",
		"wid":          "1541",
		"workload":     "root_vs0-wid1541",
	})

	m := cookWorkloadQueueData(t, s)
	// the data fixtures include _WAFL_SCAN, which must not be added without its QoS labels
	assert.Equal(t, len(m.GetInstances()), 2)
	assert.Nil(t, m.GetInstance(wqWaflScanUUID))
	assert.Nil(t, s.Matrix[s.Object].GetInstance(wqWaflScanUUID))

	userspace := m.GetInstance(wqUserspaceUUID)
	assert.NotNil(t, userspace)
	assert.Equal(t, userspace.GetLabel("workload"), "_USERSPACE_APPS")
	assert.Equal(t, userspace.GetLabel("policy_group"), "_System-Work")
	assert.Equal(t, userspace.GetLabel("class"), "system_defined")

	// average counters are divided by the iops_total delta; about 511 IOPS passes the default latency_io_reqd
	tests := []struct {
		key  string
		want float64
	}{
		{key: "cpu_dblade_residence_time", want: float64(3531648002-3530941633) / wqUserspaceIopsDelta},
		{key: "cpu_dblade_background_service_time#direct", want: float64(1468431175-1468115456) / wqUserspaceIopsDelta},
	}
	for _, tt := range tests {
		metric := m.GetMetric(tt.key)
		assert.NotNil(t, metric)
		v, ok := metric.GetValueFloat64(userspace)
		assert.True(t, ok)
		if math.Abs(v-tt.want) > 1e-9 {
			t.Errorf("%s got=%v want=%v", tt.key, v, tt.want)
		}
	}

	// the base counters are overridden to rate, so dashboards can weight the averages, which still
	// divide by their deltas above
	for _, key := range []string{"iops_total", "delay_cop_num_wait"} {
		base := m.GetMetric(key)
		if base == nil {
			t.Fatalf("metric %s missing", key)
		}
		assert.True(t, base.IsExportable())
		assert.Equal(t, base.GetProperty(), "rate")
	}
	v, ok := m.GetMetric("iops_total").GetValueFloat64(userspace)
	assert.True(t, ok)
	if want := float64(wqUserspaceIopsDelta) / 61; math.Abs(v-want) > 1e-9 {
		t.Errorf("iops_total got=%v want=%v", v, want)
	}
}

// Averages over iops_total are latencies, so latency_io_reqd zeroes them for workloads with too few IOPS.
func TestStatPerf_WorkloadQueueCombinedLatencyThreshold(t *testing.T) {
	// _USERSPACE_APPS has about 511 IOPS, below a 1000 IOPS threshold
	m := cookWorkloadQueueData(t, pollWorkloadQueueInstances(t, 1000))
	userspace := m.GetInstance(wqUserspaceUUID)
	assert.NotNil(t, userspace)

	for _, key := range []string{"cpu_dblade_residence_time", "cpu_dblade_background_service_time#direct"} {
		v, ok := m.GetMetric(key).GetValueFloat64(userspace)
		assert.True(t, ok)
		assert.Equal(t, v, float64(0))
	}
}

func TestQosWorkloadsByUUID_SkipsConstituents(t *testing.T) {
	records := []gjson.Result{
		gjson.Parse(`{"uuid":"b6494479-e417-11f1-bd31-005056ace728","name":"sti84_fg_0__0001-wid66187","wid":66187,"volume":"sti84_fg_0__0001"}`),
		gjson.Parse(`{"uuid":"94929e78-df7d-11f1-8f93-005056bd11ba","name":"root_vs0-wid1541","wid":1541,"volume":"root_vs0"}`),
		gjson.Parse(`{"uuid":"8ab02089-df7c-11f1-8f93-005056bd11ba","name":"_USERSPACE_APPS","wid":14}`),
	}
	s := newStatPerf("workload_queue_combined", "workload_queue_combined.yaml")
	assert.True(t, s.perfProp.disableConstituents)

	got := s.qosWorkloadsByUUID(records)
	assert.Equal(t, len(got), 2)
	_, hasConstituent := got["b6494479-e417-11f1-bd31-005056ace728"]
	assert.False(t, hasConstituent)

	s.perfProp.disableConstituents = false
	assert.Equal(t, len(s.qosWorkloadsByUUID(records)), 3)
}

// The workload_class param narrows the QoS workloads, and so the instances, StatPerf collects.
func TestQosWorkloadsHref(t *testing.T) {
	const prefix = "api/storage/qos/workloads?return_records=true&fields=*&file=null&lun=null&qtree=null"
	s := newStatPerf("workload_queue_combined", "workload_queue_combined.yaml")
	assert.Equal(t, s.qosWorkloadsHref(), prefix+"&max_records=500")

	wc := s.Params.NewChildS("workload_class", "")
	wc.NewChildS("", "autovolume")
	wc.NewChildS("", "user_defined")
	assert.Equal(t, s.qosWorkloadsHref(), prefix+"&workload_class=autovolume|user_defined&max_records=500")
}
