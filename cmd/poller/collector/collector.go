/*
Copyright NetApp Inc, 2021 All rights reserved

Package collector provides the Collector interface and
the AbstractCollector type which implements most basic
attributes.

A Harvest collector should normally "inherit" all these
attributes and implement only the PollData function.
The AbstractCollector will make sure that the collector
is properly initialized, metadata are updated and
data poll(s) and plugins run as scheduled. The collector
can also choose to override any of the attributes
implemented by AbstractCollector.
*/

package collector

import (
	"errors"
	"fmt"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"log/slog"
	"math"
	"math/rand"
	"reflect"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"

	"github.com/netapp/harvest/v2/cmd/poller/exporter"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/cmd/poller/schedule"
)

// Collector defines the attributes of a collector
// The poll functions (PollData, PollInstance, etc.)
// are not part of the interface and are linked dynamically
// All required functions are implemented by AbstractCollector
//
// Note that many of the functions required by the interface
// are only there to facilitate "inheritance" through AbstractCollector.
type Collector interface {
	Init(*AbstractCollector) error
	Start(*sync.WaitGroup, chan struct{}, *atomic.Int32)
	GetName() string
	GetObject() string
	GetLogger() *slog.Logger
	GetParams() *node.Node
	GetOptions() *options.Options
	GetCollectCount() uint64
	AddCollectCount(uint64)
	GetStatus() (uint8, string, string)
	SetStatus(uint8, string)
	SetSchedule(*schedule.Schedule)
	SetMatrix(map[string]*matrix.Matrix)
	SetMetadata(*matrix.Matrix)
	WantedExporters([]string) []string
	LinkExporter(exporter.Exporter)
	LoadPlugins(*node.Node, Collector, string) error
	LoadPlugin(string, *plugin.AbstractPlugin) plugin.Plugin
	CollectAutoSupport(p *Payload)
	GetRemote() conf.Remote
}

const (
	begin                = "zBegin"
	DefaultRecordsToSave = 60
)

// Status defines the possible states of a collector
var Status = [3]string{
	"up",
	"standby",
	"failed",
}

// AbstractCollector implements all required attributes of Collector.
// A "real" collector will "inherit" all these attributes and has
// the option to override them. The real collector should implement
// at least one poll function (usually PollData). AbstractCollector
// will link these functions to its Schedule and make sure that they
// are properly and timely executed.
type AbstractCollector struct {
	Name    string           // name of the collector, CamelCased
	Object  string           // object of the collector, describes what that collector is collecting
	Logger  *slog.Logger     // logger used for logging
	Status  uint8            // current state of th
	Message string           // reason if a collector is in failed state
	Options *options.Options // poller options
	Params  *node.Node       // collector parameters
	// note that this is a merge of poller parameters, collector conf and object conf ("subtemplate")
	Schedule     *schedule.Schedule         // schedule of the collector
	Matrix       map[string]*matrix.Matrix  // the data storage of the collector
	Metadata     *matrix.Matrix             // metadata of the collector, such as poll duration, collected data points etc.
	Exporters    []exporter.Exporter        // the exporters that the collector will emit data to
	Plugins      map[string][]plugin.Plugin // built-in or custom plugins
	collectCount uint64                     // count of collected data points
	// this is different from what the collector will have in its metadata, since this variable
	// holds count independent of the poll interval of the collector, used to give stats to Poller
	countMux *sync.Mutex       // used for atomic access to collectCount
	Auth     *auth.Credentials // used for authing the collector
	Remote   conf.Remote
	// statusTask is the task that set the current status; only its success clears it.
	// If two tasks fail, the later one owns it, so status can read running until the other retries (<= 5m).
	statusTask string
}

func New(name, object string, o *options.Options, params *node.Node, credentials *auth.Credentials, remote conf.Remote) *AbstractCollector {
	return &AbstractCollector{
		Name:     name,
		Object:   object,
		Options:  o,
		Logger:   slog.Default().With(slog.String("collector", name+":"+object)),
		Params:   params,
		countMux: &sync.Mutex{},
		Auth:     credentials,
		Remote:   remote,
	}
}

// Init initializes a collector and does the trick of "inheritance",
// hence a function and not a method.
// A collector can choose to call this function
// inside its Init method, or leave it to be called
// by the poller during dynamic load.
//
// The important thing done here is to look what tasks are defined
// in the "schedule" parameter of the collector and create a pointer
// to the corresponding method of the collector. Example, parameter is:
//
// schedule:
//
//	data: 10s
//	instance: 20s
//
// then we expect that the collector has methods PollData and PollInstance
// that need to be invoked every 10 and 20 seconds respectively.
// Names of the polls are arbitrary, only "data" is a special case, since
// plugins are executed after the data poll (this might change).
func Init(c Collector) error {

	params := c.GetParams()
	opts := c.GetOptions()
	name := c.GetName()
	object := c.GetObject()
	logger := c.GetLogger()
	var jitterR time.Duration

	// Initialize schedule and tasks (polls)
	tasks := params.GetChildS("schedule")
	if tasks == nil || len(tasks.GetChildren()) == 0 {
		return errs.New(errs.ErrMissingParam, "schedule")
	}

	jitterS := params.GetChildContentS("jitter")
	if jitterS != "" {
		jitter, err := time.ParseDuration(jitterS)
		if err != nil {
			return errs.New(errs.ErrInvalidParam, "jitter ("+jitterS+"): "+err.Error())
		}
		if jitter > 0 {
			jitterR = time.Duration(rand.Int63n(int64(jitter))) //nolint:gosec
		}
	}

	s := schedule.New()

	// Each task will be mapped to a collector method
	// Example: "data" will be aligned to method PollData()
	caser := cases.Title(language.Und)
	for _, task := range tasks.GetChildren() {

		methodName := "Poll" + caser.String(task.GetNameS())

		if m := reflect.ValueOf(c).MethodByName(methodName); m.IsValid() {
			if foo, ok := reflect.TypeAssert[func() (map[string]*matrix.Matrix, error)](m); ok {
				logger.Debug(
					"",
					slog.String("task", task.GetNameS()),
					slog.String("jitter", jitterR.String()),
					slog.String("schedule", task.GetContentS()),
				)
				if err := s.NewTaskString(task.GetNameS(), task.GetContentS(), jitterR, foo, true, "Collector_"+c.GetName()+"_"+c.GetObject()); err != nil {
					return errs.New(errs.ErrInvalidParam, "schedule ("+task.GetNameS()+"): "+err.Error())
				}
			} else {
				return errs.New(errs.ErrImplement, methodName+" has not signature 'func() (*matrix.Matrix, error)'")
			}
		} else {
			return errs.New(errs.ErrImplement, methodName)
		}
	}
	c.SetSchedule(s)

	// Initialize Matrix, the container of collected data
	mx := matrix.New(name, object, object)
	if exportOptions := params.GetChildS("export_options"); exportOptions != nil {
		mx.SetExportOptions(exportOptions)
	}
	mx.SetGlobalLabel("datacenter", params.GetChildContentS("datacenter"))

	// Add user-defined global labels
	if gl := params.GetChildS("global_labels"); gl != nil {
		for _, c := range gl.GetChildren() {
			mx.SetGlobalLabel(c.GetNameS(), c.GetContentS())
		}
	}

	// Some data should not be exported and is only used for plugins
	if params.GetChildContentS("export_data") == "false" {
		mx.SetExportable(false)
	}

	var m = make(map[string]*matrix.Matrix)

	m[mx.Object] = mx

	c.SetMatrix(m)

	// Initialize Plugins
	if plugins := params.GetChildS("plugins"); plugins != nil {
		if err := c.LoadPlugins(plugins, c, c.GetObject()); err != nil {
			return err
		}
	}

	// Initialize metadata
	md := matrix.New(name, "metadata_collector", "metadata_collector"+"_"+object)

	md.SetGlobalLabel("hostname", opts.Hostname)
	md.SetGlobalLabel("version", opts.Version)
	md.SetGlobalLabel("poller", opts.Poller)
	md.SetGlobalLabel("collector", name)
	md.SetGlobalLabel("object", object)
	md.SetGlobalLabel("datacenter", params.GetChildContentS("datacenter"))

	if params.HasChildS("labels") {
		for _, l := range params.GetChildS("labels").GetChildren() {
			md.SetGlobalLabel(l.GetNameS(), l.GetContentS())
		}
	}

	_, _ = md.NewMetricInt64("poll_time")
	_, _ = md.NewMetricInt64("task_time")
	_, _ = md.NewMetricInt64("api_time")
	_, _ = md.NewMetricInt64("parse_time")
	_, _ = md.NewMetricInt64("calc_time")
	_, _ = md.NewMetricInt64("plugin_time")
	_, _ = md.NewMetricUint64("metrics")
	_, _ = md.NewMetricUint64("instances")
	_, _ = md.NewMetricUint64("bytesRx")
	_, _ = md.NewMetricUint64("numCalls")
	_, _ = md.NewMetricUint64("pluginInstances")

	// Used by collector logging but not exported
	loggingOnly := []string{begin, "export_time"}
	for _, mName := range loggingOnly {
		metric, _ := md.NewMetricUint64(mName)
		metric.SetExportable(false)
	}

	// add tasks of the collector as metadata instances
	for _, task := range s.GetTasks() {
		instance, _ := md.NewInstance(task.Name)
		instance.SetLabel("task", task.Name)
		t := task.GetInterval().Seconds()
		instance.SetLabel("interval", strconv.FormatFloat(t, 'f', 4, 32))
	}

	c.SetMetadata(md)
	c.SetStatus(0, "initialized")

	return nil
}

// @TODO unsafe to read concurrently

func (c *AbstractCollector) GetMetadata() *matrix.Matrix {
	return c.Metadata
}

func (c *AbstractCollector) GetRemote() conf.Remote {
	return c.Remote
}

// Start will run the collector in an infinite loop
func (c *AbstractCollector) Start(
	wg *sync.WaitGroup, // lifecycle: wait for completion
	semaphore chan struct{}, // concurrency: limit active collectors
	activeCollectors *atomic.Int32, // monitoring: track active collector count
) {
	defer wg.Done()
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Sprintf("%+v\n", r)
			c.Logger.Error(
				"Collector panicked",
				slog.String("err", err),
				slog.String("stack", string(debug.Stack())),
			)
		}
	}()

	var (
		exportStart time.Time
	)

	// keep track of connection errors
	// to increment time before retry
	// @TODO add to metadata
	retryDelay := 1
	c.SetStatus(0, "running")

	for {

		// We can't reset metadata here because autosupport metadata is reset
		// https://github.com/NetApp/harvest-private/issues/114 for details

		if semaphore != nil {
			// Acquire semaphore before running all scheduled tasks - limits collector concurrency
			semaphore <- struct{}{}
		}

		// Track concurrent collector execution after acquiring semaphore
		activeCollectors.Add(1)

		results := make([]*matrix.Matrix, 0)

		// run all scheduled tasks
		for _, task := range c.Schedule.GetTasks() {
			if !task.IsDue() {
				continue
			}

			if c.Schedule.IsStandBy() && !c.Schedule.IsTaskStandBy(task) {
				c.Logger.Info(
					"skip, schedule is in standby",
					slog.String("task", task.Name),
				)
				continue
			}

			var (
				start, pluginStart   time.Time
				taskTime, pluginTime time.Duration
			)

			// reset task metadata
			c.Metadata.ResetInstance(task.Name)

			start = time.Now()
			data, err := task.Run()
			taskTime = time.Since(start)

			// poll returned error, try to understand what to do
			switch {
			case err != nil:
				retryDelay = c.handlePollError(task, err, taskTime, retryDelay)
				continue
			case c.Schedule.IsStandBy():
				c.Schedule.Recover()
				retryDelay = 1
				c.taskSucceeded(task)
				c.Logger.Info("recovered from standby mode, back to normal schedule",
					slog.String("task", task.Name),
				)
			default:
				c.taskSucceeded(task)
			}

			if data != nil {

				for _, value := range data {
					results = append(results, value)
				}

				// run plugins after data poll
				if task.Name == "data" {

					pluginStart = time.Now()
					dataTaskInst := c.Metadata.MustGetInstance(task.Name)

					var totals pluginTotals

					for _, v := range c.Plugins {
						for _, plg := range v {
							plg.SetRemote(c.Remote)
							pluginData, pluginMetadata, err := plg.Run(data)

							// Add the totals before the code examines err. A plugin can do API
							// calls and then fail. The metadata must show these API calls.
							totals.add(pluginMetadata)

							if err != nil {
								c.Logger.Error("plugin failed", slogx.Err(err), slog.String("plugin", plg.GetName()))
								continue
							}
							if pluginData != nil {
								results = append(results, pluginData...)
							}
						}
					}

					totals.write(c.Metadata, dataTaskInst)

					pluginTime = time.Since(pluginStart)
					c.Metadata.MustSetValueInt64("plugin_time", dataTaskInst, pluginTime.Microseconds())
				}
			}

			// update task metadata
			taskInst := c.Metadata.MustGetInstance(task.Name)
			c.Metadata.MustSetValueInt64("poll_time", taskInst, task.GetDuration().Microseconds())
			c.Metadata.MustSetValueInt64("task_time", taskInst, taskTime.Microseconds())
			c.Metadata.MustSetValueInt64(begin, taskInst, start.UnixMilli())

			// Log non-data tasks immediately. Data task is logged after export
			if task.Name != "data" {
				c.logMetadata(task.Name, exporter.Stats{})
			}
		}

		// Collector execution complete (all tasks done)
		activeCollectors.Add(-1)
		if semaphore != nil {
			// Release semaphore after all scheduled tasks complete
			<-semaphore
		}
		// pass results to exporters

		exportStart = time.Now()
		exporterStats := exporter.Stats{}

		for _, e := range c.Exporters {
			if code, status, reason := e.GetStatus(); code != 0 {
				c.Logger.Warn(
					"skip export",
					slog.String("exporter", e.GetName()),
					slog.String("status", status),
					slog.String("reason", reason),
					slog.Int("code", int(code)),
				)
				continue
			}

			// Export metadata first
			if _, err := e.Export(c.Metadata); err != nil {
				c.Logger.Warn(
					"Unable to export metadata",
					slogx.Err(err),
					slog.String("exporter", e.GetName()),
				)
			}

			// Continue if metadata failed, since it might be specific to metadata
			for _, data := range results {
				if !data.IsExportable() {
					continue
				}
				stats, err := e.Export(data)
				if err != nil {
					c.Logger.Error(
						"export data",
						slogx.Err(err),
						slog.String("exporter", e.GetName()),
					)
					break
				}
				exporterStats.InstancesExported += stats.InstancesExported
				exporterStats.MetricsExported += stats.MetricsExported
				exporterStats.RenderedBytes += stats.RenderedBytes
			}
		}

		// Only pollData adds results
		if len(results) > 0 {
			c.Metadata.MustSetValueInt64("export_time", c.Metadata.MustGetInstance("data"), time.Since(exportStart).Microseconds())
			c.logMetadata("data", exporterStats)
		}

		if nd := c.Schedule.NextDue(); nd > 0 {
			c.Schedule.Sleep()
			// log if lagging by more than 500 ms
			// < is used since larger durations are more negative
		} else if nd.Milliseconds() <= -500 && !c.Schedule.IsStandBy() {
			c.Logger.Warn(
				"lagging behind schedule",
				slog.String("lag", (-nd).String()),
			)
		}
	}
}

func (c *AbstractCollector) logMetadata(taskName string, stats exporter.Stats) {
	metrics := c.Metadata.GetMetrics()
	inst := c.Metadata.GetInstance(taskName)
	if inst == nil {
		return
	}

	// lookup a time metric and convert it from microseconds to milliseconds
	// rename the metric from name_time to nameMs
	timeToMilli := func(field string) slog.Attr {
		metric := metrics[field]
		keyMs := field[0:len(field)-5] + "Ms"
		if metric == nil {
			return slog.Attr{}
		}
		metricValue, _ := metric.GetValueFloat64(inst)
		v := int64(math.Round(metricValue / 1000))
		return slog.Int64(keyMs, v)
	}

	// lookup a metric and convert it to an int64
	int64Field := func(field string) slog.Attr {
		metric := metrics[field]
		if metric == nil {
			return slog.Attr{}
		}
		metricValue, _ := metric.GetValueInt64(inst)
		return slog.Int64(field, metricValue)
	}

	switch taskName {
	case "data":
		c.Logger.Info(
			"Collected",
			slog.String("task", "data"),
			timeToMilli("api_time"),
			int64Field("bytesRx"),
			timeToMilli("calc_time"),
			timeToMilli("export_time"),
			int64Field("instances"),
			slog.Uint64("instancesExported", stats.InstancesExported),
			int64Field("metrics"),
			slog.Uint64("metricsExported", stats.MetricsExported),
			int64Field("numCalls"),
			int64Field("numPartials"),
			timeToMilli("parse_time"),
			int64Field("pluginInstances"),
			timeToMilli("plugin_time"),
			timeToMilli("poll_time"),
			slog.Uint64("renderedBytes", stats.RenderedBytes),
			int64Field("skips"),
			int64Field("zBegin"),
		)
	case "instance":
		c.Logger.Info(
			"Collected",
			slog.String("task", "instance"),
			timeToMilli("api_time"),
			int64Field("bytesRx"),
			int64Field("instances"),
			int64Field("numCalls"),
			timeToMilli("poll_time"),
			int64Field("zBegin"),
		)
	case "counter":
		c.Logger.Info(
			"Collected",
			slog.String("task", "counter"),
			timeToMilli("api_time"),
			int64Field("bytesRx"),
			int64Field("metrics"),
			int64Field("numCalls"),
			timeToMilli("poll_time"),
			int64Field("zBegin"),
		)
	}
}

// GetName returns name of the collector
func (c *AbstractCollector) GetName() string {
	return c.Name
}

// GetLogger returns logger of the collector
func (c *AbstractCollector) GetLogger() *slog.Logger {
	return c.Logger
}

// GetObject returns object of the collector
func (c *AbstractCollector) GetObject() string {
	return c.Object
}

// GetCollectCount retrieves and resets count of collected data
// this and next method are only to report the poller
// how much data we have collected (independent of poll interval)
func (c *AbstractCollector) GetCollectCount() uint64 {
	c.countMux.Lock()
	count := c.collectCount
	c.collectCount = 0
	c.countMux.Unlock()
	return count
}

// AddCollectCount adds n to collectCount atomically
func (c *AbstractCollector) AddCollectCount(n uint64) {
	c.countMux.Lock()
	c.collectCount += n
	c.countMux.Unlock()
}

// GetStatus returns current state of the collector
func (c *AbstractCollector) GetStatus() (uint8, string, string) {
	return c.Status, Status[c.Status], c.Message
}

// handlePollError decides how to reschedule a task whose poll failed and sets the collector status.
// It returns the updated retry delay, in seconds, used when the target is unreachable.
func (c *AbstractCollector) handlePollError(task *schedule.Task, err error, taskTime time.Duration, retryDelay int) int {
	c.statusTask = task.Name
	if !c.Schedule.IsStandBy() {
		c.Logger.Debug(
			"handling error during poll",
			slogx.Err(err),
			slog.String("task", task.Name),
		)
	}
	switch {
	// target system is unreachable
	// enter standby mode and retry with some delay that will be increased if we fail again
	case errors.Is(err, errs.ErrConnection):
		if retryDelay < 1024 {
			retryDelay *= 4
		}
		if !c.Schedule.IsStandBy() {
			c.Logger.Warn("target unreachable, entering standby mode and retry",
				slog.String("task", task.Name),
				slog.Int("retryDelaySecs", retryDelay),
			)
		}
		c.Logger.Debug(
			"target unreachable, entering standby mode and retry",
			slogx.Err(err),
			slog.String("task", task.Name),
			slog.Int("retryDelaySecs", retryDelay),
		)
		c.Schedule.SetStandByMode(task, time.Duration(retryDelay)*time.Second)
		c.SetStatus(1, errs.ErrConnection.Error())

	case errs.IsRestErr(err, errs.CMReject):
		// Try again in 30 to 60 seconds
		retryAfter := 30 + rand.Int63n(30) //nolint:gosec
		c.Schedule.SetStandByMode(task, time.Duration(retryAfter)*time.Second)
		c.SetStatus(1, err.Error())
		c.Logger.Warn(
			"CM reject, entering standby mode and retry",
			slog.String("task", task.Name),
			slog.Int64("retryAfterSecs", retryAfter),
		)
	// there are no instances to collect
	case errors.Is(err, errs.ErrNoInstance):
		c.Schedule.SetStandByModeMax(task, 5*time.Minute)
		c.SetStatus(1, errs.ErrNoInstance.Error())
		c.Logger.Info("no instances, entering standby", slog.String("task", task.Name))
	// no metrics available
	case errors.Is(err, errs.ErrNoMetric):
		c.SetStatus(1, errs.ErrNoMetric.Error())
		c.Schedule.SetStandByModeMax(task, 1*time.Hour)
		c.Logger.Info(
			"no metrics of object on system, entering standby mode",
			slog.String("task", task.Name),
			slog.String("object", c.Object),
		)
	// Metro cluster is not configured, this is similar to no instance except with a larger delay.
	// Logged at info on every retry: the collector counts as down in the poller's status, and
	// without this line a log that starts after the first attempt never says which collector it is.
	case errors.Is(err, errs.ErrMetroClusterNotConfigured):
		c.Schedule.SetStandByModeMax(task, 1*time.Hour)
		c.SetStatus(1, errs.ErrMetroClusterNotConfigured.Error())
		c.Logger.Info("MetroCluster is not configured, entering standby", slog.String("task", task.Name))

	// The API does not exist on this ONTAP version, e.g., a template that falls back to an older cluster.
	// This is not a collector failure, so stand by instead of entering the failed state.
	case errs.IsRestErr(err, errs.APINotFound):
		standByHourly(c.Schedule, task)
		c.SetStatus(1, errs.APINotFound.Name)
		c.Logger.Info("API not found, entering standby", slogx.Err(err), slog.String("task", task.Name))

	case errors.Is(err, errs.ErrMetroClusterCheckInProgress):
		// MCC checks in ONTAP run automatically every 15 minutes.
		// While the check is running, check status can't be collected via CLI or API.
		// When this happens, reschedule the collector to run and suppress error logging since this is not
		// an error. See https://github.com/NetApp/harvest/issues/4197 for details
		c.Schedule.SetStandByModeMax(task, 10*time.Minute)
		c.SetStatus(1, errs.ErrMetroClusterCheckInProgress.Error())

	// Credentials were rejected, e.g., the password changed. Retrying at the normal poll interval
	// produces many failed logins so back off and retry every 5 minutes.
	// Reported as failed because the user must fix the credentials.
	case errors.Is(err, errs.ErrAuthFailed):
		c.Schedule.SetStandByMode(task, 5*time.Minute)
		c.SetStatus(2, errs.ErrAuthFailed.Error())
		c.Logger.Error(
			"auth failed, entering standby mode. Check the credentials for this poller",
			slogx.Err(err),
			slog.String("task", task.Name),
		)

	// Missing ONTAP role or privilege. The user must fix the role, so report failed.
	case errors.Is(err, errs.ErrPermissionDenied):
		standbyDelay := standByHourly(c.Schedule, task)
		c.SetStatus(2, errs.ErrPermissionDenied.Error())
		c.Logger.Error(
			"permission denied, entering standby mode. Check the role for this poller",
			slogx.Err(err),
			slog.String("task", task.Name),
			slog.Int("retryDelaySecs", int(standbyDelay.Seconds())),
		)

	// Object not used on this cluster, e.g., fcvi without MetroCluster FC. Nothing to fix, so stand by.
	case errors.Is(err, errs.ErrObjectNotAvailable):
		standByHourly(c.Schedule, task)
		c.SetStatus(1, errs.ErrObjectNotAvailable.Error())
		c.Logger.Info("object not available on cluster, entering standby", slogx.Err(err), slog.String("task", task.Name))

	// Unknown error: report failed and retry in 5 minutes. Standby, if any, continues until this task succeeds.
	default:
		attrs := append([]any{
			slogx.Err(err),
			slog.String("task", task.Name),
			slog.Int64("elapsedMs", taskTime.Milliseconds()),
		}, pollErrorAttrs(err)...)
		c.Logger.Error("poll failed", attrs...)

		errMsg := err.Error()
		if herr, ok := errors.AsType[errs.HarvestError](err); ok && herr.Inner != nil {
			errMsg = herr.Inner.Error()
		}

		c.SetStatus(2, errMsg)
		if c.Schedule.IsStandBy() {
			// Retry in 5 minutes instead of the standby interval (e.g., 4s or 24h).
			c.Schedule.SetStandByMode(task, 5*time.Minute)
		} else {
			task.RetryIn(5 * time.Minute)
		}
	}
	return retryDelay
}

// taskSucceeded sets the collector to running if this task set the current status.
func (c *AbstractCollector) taskSucceeded(task *schedule.Task) {
	if c.statusTask == task.Name {
		c.SetStatus(0, "running")
	}
}

// SetStatus sets the current state of the collector to one
// of the values defined by CollectorStatus
func (c *AbstractCollector) SetStatus(status uint8, msg string) {
	if status >= uint8(len(Status)) {
		panic("invalid status code " + strconv.FormatUint(uint64(status), 10))
	}
	c.Status = status
	c.Message = msg
}

// GetParams returns the parameters of the collector
func (c *AbstractCollector) GetParams() *node.Node {
	return c.Params
}

// LoadParam reads the collector parameter name and parses it as T, falling back
// to def when the parameter is absent or malformed.
//
// A malformed value is logged at Warn and does not fail the poll -- the default
// is used instead.
func (c *AbstractCollector) LoadParam[T node.ParamType](name string, def T) T {
	return node.LoadParam(c.Params, c.Logger, name, def)
}

// GetOptions returns the poller options passed to the collector
func (c *AbstractCollector) GetOptions() *options.Options {
	return c.Options
}

// SetSchedule set Schedule s as a field of the collector
func (c *AbstractCollector) SetSchedule(s *schedule.Schedule) {
	c.Schedule = s
}

// SetMatrix set Matrix m as a field of the collector
func (c *AbstractCollector) SetMatrix(m map[string]*matrix.Matrix) {
	c.Matrix = m
}

// SetMetadata set the metadata Matrix m as a field of the collector
func (c *AbstractCollector) SetMetadata(m *matrix.Matrix) {
	c.Metadata = m
}

// WantedExporters returns the list of exporters the receiver will export data to
func (c *AbstractCollector) WantedExporters(exporters []string) []string {
	return conf.GetUniqueExporters(exporters)
}

// LinkExporter appends exporter e to the receiver's list of exporters
func (c *AbstractCollector) LinkExporter(e exporter.Exporter) {
	// @TODO: add lock if we want to add exporters while collector is running
	c.Exporters = append(c.Exporters, e)
}

func (c *AbstractCollector) LoadPlugin(_ string, _ *plugin.AbstractPlugin) plugin.Plugin {
	return nil
}

// LoadPlugins loads built-in plugins or dynamically loads custom plugins
// and adds them to the collector
func (c *AbstractCollector) LoadPlugins(params *node.Node, collector Collector, key string) error {

	var p plugin.Plugin
	var abc *plugin.AbstractPlugin
	plugins := make([]plugin.Plugin, 0, len(params.GetChildren()))
	c.Plugins = make(map[string][]plugin.Plugin)

	for _, x := range params.GetChildren() {

		name := x.GetNameS()
		if name == "" {
			name = x.GetContentS() // some plugins are defined as list elements others as dicts
			x.SetNameS(name)
		}

		abc = plugin.New(c.Name, c.Options, x, c.Params, c.Object, c.Auth)

		// case 1: available as built-in plugin
		if p = GetBuiltinPlugin(name, abc); p != nil {
			c.Logger.Debug("loaded built-in plugin", slog.String("name", name))
			// case 2: available as dynamic plugin
		} else {
			p = collector.LoadPlugin(name, abc)
			c.Logger.Debug("loaded plugin", slog.String("name", name))
		}
		if p == nil {
			continue
		}

		if err := p.Init(c.Remote); err != nil {
			slog.Error("init plugin", slogx.Err(err), slog.String("name", name))
			return err
		}
		plugins = append(plugins, p)
	}
	c.Plugins[key] = plugins
	c.Logger.Debug("initialized plugins", slog.Int("count", len(c.Plugins)))
	return nil
}

// CollectAutoSupport allows a Collector to add autosupport information
func (c *AbstractCollector) CollectAutoSupport(_ *Payload) {
}
