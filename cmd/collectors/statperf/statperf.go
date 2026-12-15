package statperf

import (
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors"
	rest2 "github.com/netapp/harvest/v2/cmd/collectors/rest"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/disk"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/fcp"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/fcvi"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/flexcache"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/headroom"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf/plugins/nic"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/cmd/tools/rest"
	"github.com/netapp/harvest/v2/cmd/tools/rest/clirequestbuilder"
	collector2 "github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/set"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultBatchSize = 500
	arrayKeyToken    = "#"
	subLabelToken    = "."
	endpoint         = "api/private/cli"
	keyToken         = "?#"
)

type StatPerf struct {
	*rest2.Rest       // provides: AbstractCollector, Client, Object, Query, TemplateFn, TemplateType
	perfProp          *perfProp
	filter            string
	archivedMetrics   map[string]*rest2.Metric // Keeps metric definitions that are not found in the counter schema. These metrics may be available in future ONTAP versions.
	pollInstanceCalls int
	pollDataCalls     int
	recordsToSave     int      // Number of records to save when using the recorder
	instanceNames     *set.Set // required for polldata
	sortedCounters    []string
	batchSize         int
	arrayLabels       map[string][]string     // array_labels rules: counter -> lowercase include_equals values
	arrayFilters      map[string]*arrayFilter // built from arrayLabels when the counter catalog is loaded
}

type counter struct {
	name        string
	counterType string
	property    string
	denominator string
	description string
	labelCount  int
	labels      []string
}

// arrayFilter selects the elements of one array counter.
type arrayFilter struct {
	keep   *set.Set // labels to collect; nil collects every label
	export *set.Set // labels to export; nil exports every collected label
}

type perfProp struct {
	isCacheEmpty  bool
	counterInfo   map[string]*counter
	latencyIoReqd int
	qosLabels     map[string]string // qos_labels: api/storage/qos/workloads field -> exported label
	// skip FlexGroup constituent workloads (counters: refine: with_constituents: false)
	disableConstituents bool
}

func init() {
	plugin.RegisterModule(&StatPerf{})
}

func (s *StatPerf) HarvestModule() plugin.ModuleInfo {
	return plugin.ModuleInfo{
		ID:  "harvest.collector.statperf",
		New: func() plugin.Module { return new(StatPerf) },
	}
}

func (s *StatPerf) Init(a *collector.AbstractCollector) error {

	var err error

	s.Rest = &rest2.Rest{AbstractCollector: a}

	s.perfProp = &perfProp{}

	s.InitProp()

	s.perfProp.counterInfo = make(map[string]*counter)
	s.archivedMetrics = make(map[string]*rest2.Metric)
	s.instanceNames = set.New()

	if err := s.InitClient(); err != nil {
		return err
	}

	if s.Prop.TemplatePath, err = s.LoadTemplate(); err != nil {
		return err
	}

	s.InitVars(a.Params)

	if err := collector.Init(s); err != nil {
		return err
	}

	if err := s.InitCache(); err != nil {
		return err
	}

	s.filter = s.loadFilter()
	s.arrayLabels = s.loadArrayLabels()
	s.batchSize = s.LoadParam("batch_size", defaultBatchSize)

	if err := s.initQOS(); err != nil {
		return err
	}

	if err := s.InitMatrix(); err != nil {
		return err
	}

	s.recordsToSave = collector.RecordKeepLast(s.Params, s.Logger)

	s.Logger.Debug(
		"initialized cache",
		slog.Int("numMetrics", len(s.Prop.Metrics)),
		slog.String("timeout", s.Client.GetTimeout().String()),
	)

	return nil
}

// isWorkloadObject reports whether query is a QoS workload object. Its instances are joined with
// api/storage/qos/workloads, which supplies the svm, volume, and policy labels.
func isWorkloadObject(query string) bool {
	return query == collectors.ObjWorkloadQueue
}

func (s *StatPerf) initQOS() error {
	if !isWorkloadObject(s.Prop.Query) {
		return nil
	}
	qosLabels := s.Params.GetChildS("qos_labels")
	if qosLabels == nil {
		return errs.New(errs.ErrMissingParam, "qos_labels")
	}
	s.perfProp.qosLabels = make(map[string]string)
	for _, label := range qosLabels.GetAllChildContentS() {
		display := strings.ReplaceAll(label, "-", "_")
		before, after, found := strings.Cut(label, "=>")
		if found {
			label = strings.TrimSpace(before)
			display = strings.TrimSpace(after)
		}
		s.perfProp.qosLabels[label] = display
	}
	if counters := s.Params.GetChildS("counters"); counters != nil {
		if refine := counters.GetChildS("refine"); refine != nil {
			s.perfProp.disableConstituents = refine.GetChildContentS("with_constituents") == "false"
		}
	}
	return nil
}

func (s *StatPerf) loadFilter() string {

	counters := s.Params.GetChildS("counters")
	if counters != nil {
		if x := counters.GetChildS("filter"); x != nil {
			filter := strings.Join(x.GetAllChildContentS(), ",")
			return filter
		}
	}
	return ""
}

// loadArrayLabels reads the array_labels rules from the template:
//
//	array_labels:
//	  ldma_latency:
//	    include_equals:
//	      - WAFL_SPINNP_WRITE
//
// Values are trimmed and normalized the way the parser normalizes array labels, so a label can be
// written as ONTAP prints it (back-to-back CP) or as it is exported (back_to_back_cp).
func (s *StatPerf) loadArrayLabels() map[string][]string {
	arrayLabels := s.Params.GetChildS("array_labels")
	if arrayLabels == nil {
		return nil
	}
	rules := make(map[string][]string)
	for _, rule := range arrayLabels.GetChildren() {
		name := rule.GetNameS()
		var values []string
		if include := rule.GetChildS("include_equals"); include != nil {
			if len(include.GetChildren()) == 0 && include.GetContentS() != "" {
				s.Logger.Warn("array_labels include_equals must be a list, ignoring it", slog.String("counter", name))
				continue
			}
			for _, v := range include.GetAllChildContentS() {
				if v = strings.TrimSpace(v); v != "" {
					values = append(values, strings.ToLower(node.Normalize(v)))
				}
			}
		}
		if len(values) == 0 {
			s.Logger.Warn("array_labels rule has no include_equals values, ignoring it", slog.String("counter", name))
			continue
		}
		rules[name] = values
	}
	return rules
}

// exportedArrayLabel returns an array label as it is exported, metric.submetric. The parser stores
// two-part labels as submetric.metric.
func exportedArrayLabel(label string) string {
	if x := strings.Split(label, subLabelToken); len(x) == 2 {
		return x[1] + subLabelToken + x[0]
	}
	return label
}

func isHistogramCounter(c *counter) bool {
	// ONTAP does not have a `type` for histogram. Harvest tests the `desc` field to determine
	// if a counter is a histogram
	return strings.Contains(strings.ToLower(c.description), "histogram")
}

// buildArrayFilters turns array_labels rules into per-counter filters. counters is the counter
// catalog of the collected counters and their base counters; collected holds the counters listed
// under `counters:` in the template. Base counters keep every element the counters that divide
// by them need, so averages still work.
func buildArrayFilters(rules map[string][]string, counters map[string]*counter, collected map[string]string, logger *slog.Logger) map[string]*arrayFilter {
	if len(rules) == 0 {
		return nil
	}
	bases := make(map[string][]*counter)
	for _, c := range counters {
		if c.denominator != "" {
			bases[c.denominator] = append(bases[c.denominator], c)
		}
	}

	ruleLabels := make(map[string]*set.Set) // labels each valid rule keeps
	for name, values := range rules {
		c := counters[name]
		_, isCollected := collected[name]
		switch {
		case !isCollected && len(bases[name]) > 0:
			logger.Error("array_labels rule for a base counter that is not collected, ignoring it", slog.String("counter", name))
			continue
		case !isCollected || c == nil || c.counterType != "array":
			logger.Warn("array_labels rule for a counter that is not an array counter in the template, ignoring it", slog.String("counter", name))
			continue
		case isHistogramCounter(c):
			logger.Error("array_labels rule for a histogram counter, ignoring it", slog.String("counter", name))
			continue
		}
		byExported := make(map[string]string, len(c.labels))
		for _, label := range c.labels {
			byExported[exportedArrayLabel(label)] = label
		}
		keep := set.New()
		for _, v := range values {
			label, ok := byExported[v]
			if !ok {
				logger.Warn("array_labels value matches no label of the counter", slog.String("counter", name), slog.String("value", v))
				continue
			}
			keep.Add(label)
		}
		if keep.IsEmpty() {
			logger.Error("array_labels rule matches no labels of the counter, ignoring it", slog.String("counter", name))
			continue
		}
		ruleLabels[name] = keep
	}

	filters := make(map[string]*arrayFilter, len(ruleLabels))
	for name, keep := range ruleLabels {
		filters[name] = &arrayFilter{keep: keep}
	}
	for name, users := range bases {
		if c := counters[name]; c == nil || c.counterType != "array" {
			continue
		}
		own := ruleLabels[name]
		needed := set.New()
		keepAll := false
		for _, u := range users {
			keep, ok := ruleLabels[u.name]
			if !ok {
				keepAll = true
				break
			}
			needed.AddValues(keep.Values())
		}
		_, isCollected := collected[name]
		switch {
		case own == nil && isCollected:
			// a collected base without a rule keeps every element
		case own == nil && keepAll:
		case own == nil:
			filters[name] = &arrayFilter{keep: needed}
		case keepAll:
			filters[name] = &arrayFilter{export: own}
		default:
			needed.AddValues(own.Values())
			filters[name] = &arrayFilter{keep: needed, export: own}
		}
	}
	return filters
}

// apply drops the array elements whose label the filter doesn't keep.
func (f *arrayFilter) apply(labels, values []string) ([]string, []string) {
	if f == nil || f.keep == nil {
		return labels, values
	}
	keptLabels := make([]string, 0, f.keep.Size())
	keptValues := make([]string, 0, f.keep.Size())
	for i, label := range labels {
		if f.keep.Has(label) {
			keptLabels = append(keptLabels, label)
			keptValues = append(keptValues, values[i])
		}
	}
	return keptLabels, keptValues
}

func (f *arrayFilter) exports(label string) bool {
	return f == nil || f.export == nil || f.export.Has(label)
}

func (s *StatPerf) InitMatrix() error {
	s.perfProp.latencyIoReqd = s.LoadParam("latency_io_reqd", collectors.DefaultLatencyIOReqd)
	s.perfProp.isCacheEmpty = true
	collectors.SetupPerfMatrix(s.Matrix[s.Object], s.Metadata, s.Params, s.Remote.Name, s.Prop.Object)
	return nil
}

func GetCounterInstanceBaseSet() string {
	baseSetTemplate := `set -showseparator "%s" -showallfields true -rows 0 diagnostic -confirmations off;statistics settings modify -counter-display all;`
	return fmt.Sprintf(baseSetTemplate, collector2.StatPerfSeparator)
}

func getDataBaseSet() string {
	baseSetTemplate := `set -rows 0 diagnostic -showallfields false -confirmations off -units raw;statistics settings modify -counter-display all;`
	return baseSetTemplate
}

func (s *StatPerf) PollCounter() (map[string]*matrix.Matrix, error) {
	var (
		err     error
		records []gjson.Result
	)

	cliCommand, err := clirequestbuilder.New().
		BaseSet(GetCounterInstanceBaseSet()).
		Query("statistics catalog counter show").
		Object(s.Prop.Query).
		Fields([]string{"counter", "base-counter", "properties", "type", "is-deprecated", "replaced-by", "label", "description"}).
		Build()
	if err != nil {
		return nil, err
	}

	s.Logger.Debug("cli command", slog.String("cliCommand", string(cliCommand)))
	if cliCommand == nil {
		return nil, errs.New(errs.ErrConfig, "empty cliCommand")
	}

	apiT := time.Now()
	s.RequestMetadata.Reset()

	records, err = rest.FetchPost(s.Client, &s.RequestMetadata, "api/private/cli", cliCommand)
	if err != nil {
		return nil, counterErr(err)
	}

	err = s.pollCounter(records, time.Since(apiT))
	if err != nil {
		return nil, err
	}
	keySet := set.New()
	for key := range s.Prop.Counters {
		keySet.Add(key)
	}

	// Add any missing base counters that are not present in the template
	// but are required for calculating values. These metrics need to be requested.
	for key := range s.Prop.Metrics {
		keySet.Add(key)
	}

	s.sortedCounters = keySet.Values()
	slices.Sort(s.sortedCounters)
	return nil, nil
}

func (s *StatPerf) pollCounter(records []gjson.Result, apiD time.Duration) error {
	var (
		parseT time.Time
	)

	mat := s.Matrix[s.Object]

	parseT = time.Now()
	if len(records) == 0 {
		return errs.New(errs.ErrNoMetric, "no counters in response")
	}
	firstRecord := records[0] //nolint:gosec // G602 false positive: guarded by the len check above
	fr := firstRecord.ClonedString()
	if fr == "" {
		return errs.New(errs.ErrConfig, "no data found")
	}

	counters, err := s.ParseCounters(fr)
	if err != nil {
		return err
	}

	seenMetrics := make(map[string]bool)

	// populate denominator metric to prop metrics
	for _, c := range counters {

		name := c.Name
		dataType := c.Type

		if p := collectors.CounterOverride(s.Params, name); p != "" {
			dataType = p
		}

		// Check if the metric was previously archived and restore it
		if archivedMetric, found := s.archivedMetrics[name]; found {
			s.Prop.Metrics[name] = archivedMetric
			delete(s.archivedMetrics, name) // Remove from archive after restoring
			s.Logger.Info("Metric found in archive. Restore it", slog.String("key", name))
		}

		if mn, has := s.Prop.Metrics[name]; has {
			// handle deprecated counters
			if c.Deprecated == "true" {
				m := &rest2.Metric{Label: "", Name: c.ReplacedBy, MetricType: mn.MetricType, Exportable: mn.Exportable}
				s.Prop.Metrics[c.ReplacedBy] = m
				s.Prop.Counters[c.ReplacedBy] = c.ReplacedBy
				s.Logger.Info(
					"Added replacement for deprecated counter",
					slog.String("deprecated", name),
					slog.String("replacement", c.ReplacedBy),
				)
			}

			if strings.Contains(dataType, "string") {
				if _, ok := s.Prop.InstanceLabels[name]; !ok {
					s.Prop.InstanceLabels[name] = s.Prop.Counters[name]
				}
				// set exportable as false
				s.Prop.Metrics[name].Exportable = false
				continue
			}
			d := c.BaseCounter
			if d != "" && d != "-" {
				if _, has := s.Prop.Metrics[d]; !has {
					// export false
					m := &rest2.Metric{Label: "", Name: d, MetricType: "", Exportable: false}
					s.Prop.Metrics[d] = m
				}
			}
		}
	}

	for _, c := range counters {
		name := c.Name
		if _, has := s.Prop.Metrics[name]; has {
			seenMetrics[name] = true
			if _, ok := s.perfProp.counterInfo[name]; !ok {
				s.perfProp.counterInfo[name] = &counter{
					name:        name,
					counterType: NormalizeCounterValue(c.Type),
					property:    s.parseCounterProperty(name, c.Properties),
					denominator: NormalizeCounterValue(c.BaseCounter),
					description: c.Description,
					labelCount:  c.LabelCount,
				}
				if c.Label != "" {
					s.perfProp.counterInfo[name].labels = strings.Split(c.Label, ",")
				}
				if p := collectors.CounterOverride(s.Params, name); p != "" {
					s.perfProp.counterInfo[name].property = p
				}
			}
		}
	}

	for name, metric := range s.Prop.Metrics {
		if !seenMetrics[name] {
			s.archivedMetrics[name] = metric
			// Log the metric that is not present in counterSchema.
			s.Logger.Warn("Metric not found in counterSchema", slog.String("key", name))
			delete(s.Prop.Metrics, name)
		}
	}

	s.arrayFilters = buildArrayFilters(s.arrayLabels, s.perfProp.counterInfo, s.Prop.Counters, s.Logger)

	// Create an artificial metric to hold timestamp of each instance data.
	// The reason we don't keep a single timestamp for the whole data
	// is because we might get instances in different batches
	collectors.EnsureTimestampMetric(mat, s.Logger)

	// update metadata for collector logs
	counterInst := s.Metadata.MustGetInstance("counter")
	s.Metadata.MustSetValueInt64("api_time", counterInst, apiD.Microseconds())
	s.Metadata.MustSetValueInt64("parse_time", counterInst, time.Since(parseT).Microseconds())
	s.Metadata.MustSetValueUint64("metrics", counterInst, uint64(len(s.perfProp.counterInfo)))
	s.Metadata.MustSetValueUint64("bytesRx", counterInst, s.RequestMetadata.BytesRx.Load())
	s.Metadata.MustSetValueUint64("numCalls", counterInst, s.RequestMetadata.NumCalls.Load())

	return nil
}

func NormalizeCounterValue(input string) string {
	if input == "-" {
		return ""
	}
	return input
}

func (s *StatPerf) parseCounterProperty(name string, p string) string {
	var (
		property string
	)
	switch {
	case strings.Contains(p, "raw"):
		property = "raw"
	case strings.Contains(p, "delta"):
		property = "delta"
	case strings.Contains(p, "rate"):
		property = "rate"
	case strings.Contains(p, "average"):
		property = "average"
	case strings.Contains(p, "percent"):
		property = "percent"
	case strings.Contains(p, "string"):
		property = "string"
	default:
		s.Logger.Warn(
			"skip counter with unknown property",
			slog.String("name", name),
			slog.String("property", p),
		)
		return ""
	}
	return property
}

var retryRe = regexp.MustCompile(`retry request with less than (\d+)`)

func (s *StatPerf) PollData() (map[string]*matrix.Matrix, error) {
	var (
		apiD, parseD time.Duration
		metricCount  uint64
		startTime    time.Time
		numPartials  uint64
		prevMat      *matrix.Matrix
		curMat       *matrix.Matrix
		records      []gjson.Result
	)

	timestamp := s.Matrix[s.Object].GetMetric(collectors.TimestampMetricName)
	if timestamp == nil {
		// PollCounter creates the timestamp metric. Skip until it succeeds so the counter error stays the status.
		s.Logger.Warn("skip data poll, counters not loaded yet")
		return nil, nil
	}

	// Skip until PollInstance loads instances; standing by on data would stop PollInstance from running.
	if s.instanceNames.Size() == 0 {
		s.Logger.Warn("skip data poll, instances not loaded yet")
		return nil, nil
	}

	startTime = time.Now()
	s.RequestMetadata.Reset()

	s.pollDataCalls++
	if s.pollDataCalls >= s.recordsToSave {
		s.pollDataCalls = 0
	}

	var headers map[string]string

	poller, err := conf.PollerNamed(s.Options.Poller)
	if err != nil {
		slog.Error("failed to find poller", slogx.Err(err), slog.String("poller", s.Options.Poller))
	}

	if poller.IsRecording() {
		headers = map[string]string{
			"From": strconv.Itoa(s.pollDataCalls),
		}
	}

	prevMat = s.Matrix[s.Object]
	// clone matrix without numeric data
	curMat = prevMat.CloneForCollection()
	curMat.Reset()

	processBatch := func(perfRecords []gjson.Result) {
		if len(perfRecords) == 0 {
			return
		}

		// Process the current batch of records
		count, np, batchParseD := s.processPerfRecords(perfRecords, curMat, prevMat)
		numPartials += np
		metricCount += count
		parseD += batchParseD
		apiD -= batchParseD
	}

	allInstances := s.instanceNames.Slice()

	for i := 0; i < len(allInstances); i += s.batchSize {
		end := min(i+s.batchSize, len(allInstances))
		batchInstances := allInstances[i:end]
		// Build CLI command with the current batch of instances.
		cliCommand, err := clirequestbuilder.New().
			BaseSet(getDataBaseSet()).
			Query("statistics show -raw").
			Object(s.Prop.Query).
			Counters(s.sortedCounters).
			Instances(batchInstances).
			Filter(s.filter).
			Build()

		if err != nil {
			return nil, err
		}
		s.Logger.Debug("cli command", slog.String("cliCommand", string(cliCommand)), slog.Bool("batch", true))
		if cliCommand == nil {
			return nil, errs.New(errs.ErrConfig, "empty cliCommand")
		}

		// Fetch results (no pagination assumed) for current batch.
		records, err = rest.FetchPost(s.Client, &s.RequestMetadata, "api/private/cli", cliCommand, headers)
		if err != nil {
			errMsg := strings.ToLower(err.Error())

			// if ONTAP complains about batch size, use a smaller batch size
			if strings.Contains(errMsg, "retry request with less than") && s.batchSize > 100 {
				matches := retryRe.FindStringSubmatch(errMsg)
				if len(matches) == 2 {
					newBatchSize, err := strconv.Atoi(matches[1])
					if err != nil {
						s.Logger.Error("failed to parse batch size", slogx.Err(err), slog.String("errMsg", errMsg))
					} else {
						s.Logger.Warn(
							"batch size too large, reducing",
							slog.Int("currentBatchSize", s.batchSize),
							slog.Int("newBatchSize", newBatchSize),
						)
						s.batchSize = newBatchSize
					}
				} else {
					s.Logger.Error("failed to parse batch size from error message", slog.String("errMsg", errMsg))
				}
			}
			return nil, err
		}

		processBatch(records)
	}
	apiD += time.Since(startTime)

	dataInst := s.Metadata.MustGetInstance("data")
	s.Metadata.MustSetValueInt64("api_time", dataInst, apiD.Microseconds())
	s.Metadata.MustSetValueInt64("parse_time", dataInst, parseD.Microseconds())
	s.Metadata.MustSetValueUint64("metrics", dataInst, metricCount)
	s.Metadata.MustSetValueUint64("instances", dataInst, uint64(len(curMat.GetInstances())))
	s.Metadata.MustSetValueUint64("bytesRx", dataInst, s.RequestMetadata.BytesRx.Load())
	s.Metadata.MustSetValueUint64("numCalls", dataInst, s.RequestMetadata.NumCalls.Load())
	s.Metadata.MustSetValueUint64("numPartials", dataInst, numPartials)
	s.AddCollectCount(metricCount)

	return s.cookCounters(curMat, prevMat)
}

func (s *StatPerf) processPerfRecords(records []gjson.Result, curMat *matrix.Matrix, prevMat *matrix.Matrix) (uint64, uint64, time.Duration) {
	var (
		count        uint64
		parseD       time.Duration
		instanceKeys []string
		numPartials  uint64
		err          error
	)
	instanceKeys = s.Prop.InstanceKeys
	startTime := time.Now()
	firstRecord := records[0]
	fr := firstRecord.ClonedString()
	if fr == "" {
		return 0, 0, 0
	}

	perfRecords, err := s.parseData(fr)
	if err != nil {
		s.Logger.Error("failed to parse data", slogx.Err(err))
		return 0, 0, 0
	}

	timestampMetric := curMat.MustGetMetric(collectors.TimestampMetricName)
	perfRecords.ForEach(func(_, data gjson.Result) bool {
		var instanceKey string
		var instanceKeyValues []string
		var instance *matrix.Instance
		if len(instanceKeys) != 0 {
			// extract instance key(s)
			for _, k := range instanceKeys {
				v := data.Get(k).ClonedString()
				if v != "" {
					instanceKeyValues = append(instanceKeyValues, v)
				} else {
					s.Logger.Warn("missing key", slog.String("key", k))
				}
			}

			instanceKey = strings.Join(instanceKeyValues, keyToken)

			if instanceKey == "" {
				return true
			}
		}

		instance = curMat.GetInstance(instanceKey)
		if instance == nil {
			if isWorkloadObject(s.Prop.Query) {
				// Workload instances are created only by PollInstance, which labels them from their
				// QoS workload. Creating one here would export it without those labels.
				s.Logger.Debug("skip workload instance in PollData, defer to PollInstance",
					slog.String("instanceKey", instanceKey))
				return true
			}
			instance, err = curMat.NewInstance(instanceKey)
			if err != nil {
				s.Logger.Error("add instance", slogx.Err(err), slog.String("instanceKey", instanceKey))
				return true
			}
		}

		if data.Get("_aggregation").ClonedString() == "partial_aggregation" {
			if s.AllowPartialAggregation {
				// Partial aggregation detected but allowed processing - mark as complete and exportable
				instance.SetPartial(false)
				instance.SetExportable(true)
			} else {
				// Partial aggregation detected and not allowed processing - mark instance as partial and non-exportable
				instance.SetPartial(true)
				instance.SetExportable(false)
				numPartials++
			}
		} else {
			// Aggregation is complete - mark as complete and exportable
			instance.SetPartial(false)
			instance.SetExportable(true)
		}

		ts := data.Get("timestamp").ClonedString()

		data.ForEach(func(k, v gjson.Result) bool {
			var isHistogram bool
			var histogramMetric *matrix.Metric
			metricName := k.ClonedString()
			metricValue := v.ClonedString()
			if metricName == "_aggregation" || metricName == "timestamp" {
				return true
			}

			if counterInfo, exists := s.perfProp.counterInfo[metricName]; exists {
				if counterInfo.counterType == "array" {
					metric := s.Prop.Metrics[metricName]
					result := gjson.Parse(metricValue)

					var labels []string
					var values []string

					// Iterate over the keys and values
					result.ForEach(func(key, value gjson.Result) bool {
						labels = append(labels, key.ClonedString())
						values = append(values, value.ClonedString())
						return true // keep iterating
					})

					if len(labels) != len(values) {
						// warn & skip
						s.Logger.Warn(
							"labels don't match parsed values",
							slog.Any("labels", labels),
							slog.Any("value", values),
						)
						return true
					}

					filter := s.arrayFilters[metricName]
					labels, values = filter.apply(labels, values)
					if len(labels) == 0 {
						return true
					}

					isHistogram = isHistogramCounter(counterInfo)
					if isHistogram {
						key := metricName + ".bucket"
						histogramMetric, err = collectors.GetMetric(curMat, prevMat, key, metric.Label)
						if err != nil {
							s.Logger.Error(
								"unable to create histogram metric",
								slogx.Err(err),
								slog.String("key", key),
							)
							return true
						}
						histogramMetric.SetArray(true)
						histogramMetric.SetExportable(metric.Exportable)
						histogramMetric.SetBuckets(&labels)
					}

					for i, label := range labels {
						k := metricName + arrayKeyToken + label
						metr, ok := curMat.GetMetrics()[k]
						if !ok {
							if metr, err = collectors.GetMetric(curMat, prevMat, k, metric.Label); err != nil {
								s.Logger.Error(
									"NewMetricFloat64",
									slogx.Err(err),
									slog.String("name", k),
								)
								continue
							}
							if x := strings.Split(label, subLabelToken); len(x) == 2 {
								// order is reversed to keep it backward compatible with ZapiPerf and RestPerf
								metr.SetLabel("metric", x[1])
								metr.SetLabel("submetric", x[0])
							} else {
								metr.SetLabel("metric", label)
							}
							// differentiate between array and normal counter
							metr.SetArray(true)
							metr.SetExportable(metric.Exportable && filter.exports(label))
							if isHistogram {
								// Save the index of this label so the labels can be exported in order
								metr.SetLabel("comment", strconv.Itoa(i))
								// Save the bucket name so the flattened metrics can find their bucket when exported
								metr.SetLabel("bucket", metricName+".bucket")
								metr.SetHistogram(true)
							}
						}
						if err = metr.SetValueString(instance, values[i]); err != nil {
							s.Logger.Error(
								"Set value failed",
								slogx.Err(err),
								slog.String("name", metricName),
								slog.String("label", label),
								slog.String("value", values[i]),
							)
							continue
						}
						count++
					}
					return true
				}
			}

			if display, ok := s.Prop.InstanceLabels[metricName]; ok {
				instance.SetLabel(display, NormalizeCounterValue(metricValue))
				count++
			} else {
				if metric, ok := s.Prop.Metrics[metricName]; ok {
					metr, ok := curMat.GetMetrics()[metricName]
					if !ok {
						if metr, err = collectors.GetMetric(curMat, prevMat, metricName, metric.Label); err != nil {
							s.Logger.Error(
								"NewMetricFloat64",
								slogx.Err(err),
								slog.String("name", metricName),
							)
						}
					}
					metr.SetExportable(metric.Exportable)
					if err = metr.SetValueString(instance, metricValue); err != nil {
						s.Logger.Error(
							"Unable to set float key on metric",
							slogx.Err(err),
							slog.String("key", metric.Name),
							slog.String("metric", metric.Label),
							slog.String("metric", metric.Label),
							slog.String("value", metricValue),
						)
					}
					count++
				} else {
					s.Logger.Warn("Counter is missing or unable to parse", slog.String("counter", metricName))
				}
			}
			if err = timestampMetric.SetValueString(instance, ts); err != nil {
				s.Logger.Error("Failed to set timestamp", slogx.Err(err))
			}
			return true
		})
		return true
	})
	parseD = time.Since(startTime)
	return count, numPartials, parseD
}

func (s *StatPerf) counterLookup(metric *matrix.Metric, metricKey string) *counter {
	var c *counter
	if metric.IsArray() {
		name, _, _ := strings.Cut(metricKey, arrayKeyToken)
		c = s.perfProp.counterInfo[name]
	} else {
		c = s.perfProp.counterInfo[metricKey]
	}
	return c
}

// denominatorKey returns the matrix key of the base counter for key. When an array counter's
// base is also an array, each element is divided by the base element with the same label.
func denominatorKey(curMat *matrix.Matrix, metric *matrix.Metric, key string, c *counter) string {
	if c.denominator == "" || !metric.IsArray() {
		return c.denominator
	}
	if _, label, ok := strings.Cut(key, arrayKeyToken); ok {
		if elementKey := c.denominator + arrayKeyToken + label; curMat.GetMetric(elementKey) != nil {
			return elementKey
		}
	}
	return c.denominator
}

func (s *StatPerf) cookCounters(curMat *matrix.Matrix, prevMat *matrix.Matrix) (map[string]*matrix.Matrix, error) {
	var (
		err   error
		skips int
	)

	// skip calculating from delta if no data from previous poll
	if s.perfProp.isCacheEmpty {
		s.Logger.Debug("skip postprocessing until next poll (previous cache empty)")
		s.Matrix[s.Object] = curMat
		s.perfProp.isCacheEmpty = false
		return nil, nil
	}

	calcStart := time.Now()

	// cache raw data for next poll
	cachedData := curMat.Clone()

	orderedNonDenominatorMetrics := make([]*matrix.Metric, 0, len(curMat.GetMetrics()))
	orderedNonDenominatorKeys := make([]string, 0, len(orderedNonDenominatorMetrics))

	orderedDenominatorMetrics := make([]*matrix.Metric, 0, len(curMat.GetMetrics()))
	orderedDenominatorKeys := make([]string, 0, len(orderedDenominatorMetrics))

	for key, metric := range curMat.GetMetrics() {
		if metric.GetName() != collectors.TimestampMetricName && metric.Buckets() == nil {
			counter := s.counterLookup(metric, key)
			if counter != nil {
				if counter.denominator == "" {
					// does not require base counter
					orderedNonDenominatorMetrics = append(orderedNonDenominatorMetrics, metric)
					orderedNonDenominatorKeys = append(orderedNonDenominatorKeys, key)
				} else {
					// does require base counter
					orderedDenominatorMetrics = append(orderedDenominatorMetrics, metric)
					orderedDenominatorKeys = append(orderedDenominatorKeys, key)
				}
			} else {
				s.Logger.Warn("Counter is missing or unable to parse", slog.String("counter", metric.GetName()))
			}
		}
	}

	// order metrics, such that those requiring base counters are processed last
	orderedMetrics := orderedNonDenominatorMetrics
	orderedMetrics = append(orderedMetrics, orderedDenominatorMetrics...)
	orderedKeys := orderedNonDenominatorKeys
	orderedKeys = append(orderedKeys, orderedDenominatorKeys...)

	// Calculate timestamp delta first since many counters require it for postprocessing.
	// Timestamp has "raw" property, so it isn't post-processed automatically
	if _, err = curMat.Delta("timestamp", prevMat, cachedData, s.AllowPartialAggregation, s.Logger); err != nil {
		s.Logger.Error("(timestamp) calculate delta:", slogx.Err(err))
	}

	var base *matrix.Metric
	var totalSkips int

	for i, metric := range orderedMetrics {
		key := orderedKeys[i]
		counter := s.counterLookup(metric, key)
		if counter == nil {
			s.Logger.Error(
				"Missing counter:",
				slogx.Err(err),
				slog.String("counter", metric.GetName()),
			)
			continue
		}
		property := counter.property
		denominator := denominatorKey(curMat, metric, key, counter)
		// used in aggregator plugin
		metric.SetProperty(property)
		// used in volume.go plugin
		metric.SetComment(denominator)

		// raw/string - submit without post-processing
		if property == "raw" || property == "string" {
			continue
		}

		// all other properties - first calculate delta
		if skips, err = curMat.Delta(key, prevMat, cachedData, s.AllowPartialAggregation, s.Logger); err != nil {
			s.Logger.Error("Calculate delta:", slogx.Err(err), slog.String("key", key))
			continue
		}
		totalSkips += skips

		// DELTA - subtract previous value from current
		if property == "delta" {
			// already done
			continue
		}

		// RATE - delta, normalized by elapsed time
		if property == "rate" {
			// defer calculation, so we can first calculate averages/percents
			// Note: calculating rate before averages are averages/percentages are calculated
			// used to be a bug in Harvest 2.0 (Alpha, RC1, RC2) resulting in very high latency values
			continue
		}

		// For the next two properties we need base counters
		// We assume that delta of base counters is already calculated
		if base = curMat.GetMetric(denominator); base == nil {
			s.Logger.Warn(
				"Base counter missing",
				slog.String("key", key),
				slog.String("property", property),
				slog.String("denominator", denominator),
			)
			continue
		}

		// remaining properties: average and percent
		//
		// AVERAGE - delta, divided by base-counter delta
		//
		// PERCENT - average * 100
		// special case for latency counter: apply minimum number of iops as threshold
		if property == "average" || property == "percent" {

			if collectors.UsesLatencyThreshold(s.Prop.Query, metric.GetName(), denominator) {
				skips, err = curMat.DivideWithThreshold(key, denominator, s.perfProp.latencyIoReqd, cachedData, prevMat, collectors.TimestampMetricName, s.Logger)
			} else {
				skips, err = curMat.Divide(key, denominator)
			}

			if err != nil {
				s.Logger.Error("Division by base", slogx.Err(err), slog.String("key", key))
				continue
			}
			totalSkips += skips

			if property == "average" {
				continue
			}
		}

		if property == "percent" {
			if skips, err = curMat.MultiplyByScalar(key, 100); err != nil {
				s.Logger.Error("Multiply by scalar", slogx.Err(err), slog.String("key", key))
			} else {
				totalSkips += skips
			}
			continue
		}
		// If we reach here, then one of the earlier clauses should have executed `continue` statement
		s.Logger.Error(
			"Unknown property",
			slog.String("key", key),
			slog.String("property", property),
		)
	}

	// calculate rates (which we deferred to calculate averages/percents first)
	for i, metric := range orderedMetrics {
		key := orderedKeys[i]
		counter := s.counterLookup(metric, key)
		if counter != nil {
			property := counter.property
			if property == "rate" {
				if skips, err = curMat.Divide(orderedKeys[i], collectors.TimestampMetricName); err != nil {
					s.Logger.Error(
						"Calculate rate",
						slogx.Err(err),
						slog.Int("i", i),
						slog.String("metric", metric.GetName()),
						slog.String("key", key),
					)
					continue
				}
				totalSkips += skips
			}
		} else {
			s.Logger.Warn("Counter is missing or unable to parse", slog.String("counter", metric.GetName()))
			continue
		}
	}

	calcD := time.Since(calcStart)
	calcDataInst := s.Metadata.MustGetInstance("data")
	s.Metadata.MustSetValueUint64("instances", calcDataInst, uint64(len(curMat.GetInstances())))
	s.Metadata.MustSetValueInt64("calc_time", calcDataInst, calcD.Microseconds())
	s.Metadata.MustSetValueUint64("skips", calcDataInst, uint64(totalSkips))

	// store cache for next poll
	s.Matrix[s.Object] = cachedData

	newDataMap := make(map[string]*matrix.Matrix)
	newDataMap[s.Object] = curMat
	return newDataMap, nil
}

func (s *StatPerf) LoadPlugin(kind string, abc *plugin.AbstractPlugin) plugin.Plugin {
	switch kind {
	case "Disk":
		return disk.New(abc)
	case "Fcp":
		return fcp.New(abc)
	case "FCVI":
		return fcvi.New(abc)
	case "FlexCache":
		return flexcache.New(abc)
	case "Nic":
		return nic.New(abc)
	case "Headroom":
		return headroom.New(abc)
	default:
		s.Logger.Info("no StatPerf plugin found for %s", slog.String("kind", kind))
	}
	return nil
}

// counterErr maps 8585320 (object not on this ONTAP version) to object not available.
func counterErr(err error) error {
	if errs.IsRestErr(err, errs.TableNotFound) {
		return errs.New(errs.ErrObjectNotAvailable, err.Error())
	}
	return err
}

// instanceErr maps instance-poll errors that mean the object has nothing to collect on this cluster.
func (s *StatPerf) instanceErr(err error) error {
	switch {
	case errs.IsRestErr(err, errs.EntryNotExist):
		return errs.New(errs.ErrNoInstance, "no "+s.Object+" instances on cluster")
	case errs.IsRestErr(err, errs.CounterCollectionDisabled), errs.IsRestErr(err, errs.InstanceNameNotExist):
		// 8585355 means the hardware is absent, e.g., fcp_port without FC ports, like ZapiPerf's 13001.
		return errs.New(errs.ErrObjectNotAvailable, err.Error())
	}
	return err
}

// PollInstance updates instance cache
func (s *StatPerf) PollInstance() (map[string]*matrix.Matrix, error) {
	var (
		err     error
		records []gjson.Result
	)

	s.pollInstanceCalls++
	if s.pollInstanceCalls > s.recordsToSave/3 {
		s.pollInstanceCalls = 0
	}

	var headers map[string]string

	poller, err := conf.PollerNamed(s.Options.Poller)
	if err != nil {
		slog.Error("failed to find poller", slogx.Err(err), slog.String("poller", s.Options.Poller))
	}

	if poller.IsRecording() {
		headers = map[string]string{
			"From": strconv.Itoa(s.pollInstanceCalls),
		}
	}

	cliCommand, err := clirequestbuilder.New().
		BaseSet(GetCounterInstanceBaseSet()).
		Query("statistics catalog instance show").
		Object(s.Prop.Query).
		Fields([]string{"instance", "instanceUUID"}).
		Filter(s.filter).
		Build()
	if err != nil {
		return nil, err
	}

	s.Logger.Debug("cli command", slog.String("cliCommand", string(cliCommand)))
	if cliCommand == nil {
		return nil, errs.New(errs.ErrConfig, "empty cliCommand")
	}

	apiT := time.Now()
	s.RequestMetadata.Reset()
	records, err = rest.FetchPost(s.Client, &s.RequestMetadata, endpoint, cliCommand, headers)
	if err != nil {
		return nil, s.instanceErr(err)
	}

	var qosWorkloads map[string]gjson.Result
	if isWorkloadObject(s.Prop.Query) {
		if qosWorkloads, err = s.fetchQosWorkloads(headers); err != nil {
			return nil, err
		}
	}

	return s.pollInstance(s.Matrix[s.Object], records, qosWorkloads, time.Since(apiT))
}

// fetchQosWorkloads returns the volume-level QoS workloads keyed by uuid, which matches the
// instance UUID of workload perf objects.
func (s *StatPerf) fetchQosWorkloads(headers map[string]string) (map[string]gjson.Result, error) {
	records, err := rest.FetchAll(s.Client, &s.RequestMetadata, s.qosWorkloadsHref(), headers)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", collectors.QosWorkloadQuery, err)
	}
	return s.qosWorkloadsByUUID(records), nil
}

// qosWorkloadsHref lists volume-level QoS workloads of every class, or only of the classes in
// the template's workload_class list. pollInstance drops instances with no matching workload,
// so this filter also limits which instances StatPerf collects.
func (s *StatPerf) qosWorkloadsHref() string {
	// Request every field: ONTAP omits svm and volume when they are requested as svm.name or volume alone.
	return rest.NewHrefBuilder().
		APIPath(collectors.QosWorkloadQuery).
		Fields([]string{"*"}).
		Filter(collectors.WorkloadQueueFilter(s.Params)).
		MaxRecords(s.BatchSize).
		ReturnTimeout(s.Prop.ReturnTimeOut).
		Build()
}

// qosWorkloadsByUUID keys the QoS workload records by uuid, skipping FlexGroup constituents
// when with_constituents is false.
func (s *StatPerf) qosWorkloadsByUUID(records []gjson.Result) map[string]gjson.Result {
	workloads := make(map[string]gjson.Result, len(records))
	for _, r := range records {
		if s.perfProp.disableConstituents && collectors.ConstituentRegex.MatchString(r.Get("volume").ClonedString()) {
			continue
		}
		if uuid := r.Get("uuid").ClonedString(); uuid != "" {
			workloads[uuid] = r
		}
	}
	return workloads
}

func (s *StatPerf) setQosLabels(qos gjson.Result, instance *matrix.Instance) {
	for label, display := range s.perfProp.qosLabels {
		if value := qos.Get(label); value.Exists() {
			instance.SetLabel(display, value.ClonedString())
		}
	}
}

// pollInstance rebuilds the instance cache from the catalog records. When qosWorkloads is not nil,
// only instances with a matching QoS workload are kept, and they are labeled from it.
func (s *StatPerf) pollInstance(mat *matrix.Matrix, records []gjson.Result, qosWorkloads map[string]gjson.Result, apiD time.Duration) (map[string]*matrix.Matrix, error) {
	var (
		err                              error
		oldInstances                     *set.Set
		oldSize, newSize, removed, added int
		count                            int
	)

	// Assigned to s.instanceNames after parsing, so a parse error keeps the previous names.
	instanceNames := set.New()
	oldInstances = set.New()
	parseT := time.Now()
	for key := range mat.GetInstances() {
		oldInstances.Add(key)
	}
	oldSize = oldInstances.Size()

	instanceKeys := s.Prop.InstanceKeys
	if len(records) == 0 {
		return nil, errs.New(errs.ErrNoInstance, "no "+s.Object+" instances on cluster")
	}
	firstRecord := records[0] //nolint:gosec // G602 false positive: guarded by the len check above
	fr := firstRecord.ClonedString()
	if fr != "" {
		instances, err := s.parseInstances(firstRecord.ClonedString())
		if err != nil {
			return nil, err
		}
		for _, instance := range instances {
			var (
				instanceKey string
			)

			count++
			var qos gjson.Result
			if qosWorkloads != nil {
				var ok bool
				if qos, ok = qosWorkloads[instance.InstanceUUID]; !ok {
					continue
				}
			}
			instanceKey = s.BuildInstanceKey(instance, instanceKeys)
			if instanceKey == "" {
				s.Logger.Error("empty instance key")
				continue
			}
			inst := mat.GetInstance(instanceKey)
			if inst != nil {
				// instance already in cache
				oldInstances.Remove(instanceKey)
			} else if inst, err = mat.NewInstance(instanceKey); err != nil {
				s.Logger.Error("add instance", slogx.Err(err), slog.String("instanceKey", instanceKey))
				continue
			}
			instanceNames.Add(instance.Instance)
			if qosWorkloads != nil {
				s.setQosLabels(qos, inst)
			}
		}
	}
	s.instanceNames = instanceNames

	if count == 0 {
		return nil, errs.New(errs.ErrNoInstance, "no "+s.Object+" instances on cluster")
	}

	for key := range oldInstances.Iter() {
		mat.RemoveInstance(key)
		s.Logger.Debug("removed instance", slog.String("key", key))
	}

	removed = oldInstances.Size()
	newSize = len(mat.GetInstances())
	added = newSize - (oldSize - removed)

	s.Logger.Debug("instances", slog.Int("new", added), slog.Int("removed", removed), slog.Int("total", newSize))

	// update metadata for collector logs
	instanceInst := s.Metadata.MustGetInstance("instance")
	s.Metadata.MustSetValueInt64("api_time", instanceInst, apiD.Microseconds())
	s.Metadata.MustSetValueInt64("parse_time", instanceInst, time.Since(parseT).Microseconds())
	s.Metadata.MustSetValueUint64("instances", instanceInst, uint64(newSize))
	s.Metadata.MustSetValueUint64("bytesRx", instanceInst, s.RequestMetadata.BytesRx.Load())
	s.Metadata.MustSetValueUint64("numCalls", instanceInst, s.RequestMetadata.NumCalls.Load())

	if newSize == 0 {
		return nil, errs.New(errs.ErrNoInstance, "no "+s.Object+" instances on cluster")
	}

	return nil, err
}

func (s *StatPerf) BuildInstanceKey(inst InstanceInfo, instanceKeys []string) string {
	var keyParts []string

	for _, k := range instanceKeys {
		switch strings.ToLower(k) {
		case "instance_name":
			keyParts = append(keyParts, inst.Instance)
		case "instance_uuid":
			keyParts = append(keyParts, inst.InstanceUUID)
		default:
			s.Logger.Warn("Warning: unknown key", slog.String("key", k))
		}
	}
	return strings.Join(keyParts, keyToken)
}

// Interface guards
var (
	_ collector.Collector = (*StatPerf)(nil)
)
