package collector

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/schedule"
	"github.com/netapp/harvest/v2/pkg/errs"
)

func newPollErrorCollector(t *testing.T) (*AbstractCollector, *schedule.Task) {
	t.Helper()
	s := schedule.New()
	err := s.NewTaskString("data", "3m", 0, nil, false, "")
	assert.Nil(t, err)
	c := &AbstractCollector{
		Name:     "Rest",
		Object:   "WebCluster",
		Logger:   slog.New(slog.DiscardHandler),
		Schedule: s,
	}
	return c, s.GetTask("data")
}

func newMultiTaskCollector(t *testing.T) *AbstractCollector {
	t.Helper()
	s := schedule.New()
	assert.Nil(t, s.NewTaskString("counter", "24h", 0, nil, false, ""))
	assert.Nil(t, s.NewTaskString("instance", "10m", 0, nil, false, ""))
	assert.Nil(t, s.NewTaskString("data", "1m", 0, nil, false, ""))
	return &AbstractCollector{
		Name:     "ZapiPerf",
		Object:   "Volume",
		Logger:   slog.New(slog.DiscardHandler),
		Schedule: s,
	}
}

// succeed mirrors the success branches of Start.
func succeed(c *AbstractCollector, task *schedule.Task) {
	if c.Schedule.IsStandBy() {
		c.Schedule.Recover()
	}
	c.taskSucceeded(task)
}

func TestFailedTaskStatus(t *testing.T) {
	errA := errors.New("System busy")
	errB := errors.New("Timeout: Operation")
	connErr := errs.New(errs.ErrConnection, "connection refused")

	t.Run("another task's success keeps the failure", func(t *testing.T) {
		c := newMultiTaskCollector(t)
		instance, data := c.Schedule.GetTask("instance"), c.Schedule.GetTask("data")

		c.handlePollError(instance, errA, time.Second, 1)
		succeed(c, data)
		assert.Equal(t, c.Status, uint8(2))
		assert.Equal(t, c.Message, errA.Error())

		succeed(c, instance)
		assert.Equal(t, c.Status, uint8(0))
	})

	t.Run("the task that failed last owns the status", func(t *testing.T) {
		c := newMultiTaskCollector(t)
		counter, instance := c.Schedule.GetTask("counter"), c.Schedule.GetTask("instance")

		c.handlePollError(counter, errA, time.Second, 1)
		c.handlePollError(instance, errB, time.Second, 1)
		succeed(c, counter)
		assert.Equal(t, c.Status, uint8(2))
		assert.Equal(t, c.Message, errB.Error())

		succeed(c, instance)
		assert.Equal(t, c.Status, uint8(0))
	})

	t.Run("connection standby recovers", func(t *testing.T) {
		c := newMultiTaskCollector(t)
		data := c.Schedule.GetTask("data")

		c.handlePollError(data, connErr, time.Second, 1)
		assert.Equal(t, c.Status, uint8(1))
		assert.True(t, c.Schedule.IsStandBy())

		succeed(c, data)
		assert.False(t, c.Schedule.IsStandBy())
		assert.Equal(t, c.Status, uint8(0))
	})

	t.Run("zero value collector", func(t *testing.T) {
		c, task := newPollErrorCollector(t)
		c.taskSucceeded(task)
		assert.Equal(t, c.Status, uint8(0))
		assert.Equal(t, c.Message, "")
	})
}

func TestFailedTaskRetry(t *testing.T) {
	c := newMultiTaskCollector(t)
	counter, data := c.Schedule.GetTask("counter"), c.Schedule.GetTask("data")
	pollErr := errors.New("System busy")
	dueWithin5m := func(task *schedule.Task) bool {
		return task.NextDue() <= 5*time.Minute && task.NextDue() > 4*time.Minute
	}

	// Start stands in for task.Run(), which resets the timer before each poll.
	counter.Start()
	c.handlePollError(counter, pollErr, time.Second, 1)
	assert.False(t, c.Schedule.IsStandBy())
	assert.Equal(t, counter.GetInterval(), 24*time.Hour)
	assert.True(t, dueWithin5m(counter))

	counter.Start()
	c.handlePollError(counter, pollErr, time.Second, 1)
	assert.True(t, dueWithin5m(counter))

	counter.Start()
	succeed(c, counter)
	assert.True(t, counter.NextDue() > 23*time.Hour)

	data.Start()
	c.handlePollError(data, pollErr, time.Second, 1)
	assert.Equal(t, data.GetInterval(), time.Minute)
	assert.True(t, data.NextDue() > 50*time.Second)

	// A standby error after a retry stands by for the normal interval.
	counter.Start()
	c.handlePollError(counter, pollErr, time.Second, 1)
	c.handlePollError(counter, errs.New(errs.ErrMetroClusterNotConfigured, "not configured"), time.Second, 1)
	assert.True(t, c.Schedule.IsStandBy())
	assert.Equal(t, counter.GetInterval(), 24*time.Hour)
}

// ErrNoMetric on the 24h counter task stands by for 1h.
func TestNoMetricOnCounterStandsByHourly(t *testing.T) {
	c := newMultiTaskCollector(t)
	counter := c.Schedule.GetTask("counter")

	c.handlePollError(counter, errs.New(errs.ErrNoMetric, "no counters"), time.Second, 1)
	assert.True(t, c.Schedule.IsStandBy())
	assert.Equal(t, counter.GetInterval(), time.Hour)
	assert.Equal(t, c.Status, uint8(1))
}

// An unknown error during a standby keeps the standby and retries in 5 minutes instead of the standby interval.
func TestUnknownErrorDuringStandby(t *testing.T) {
	tests := []struct {
		name       string
		standbyErr error
	}{
		{name: "connection error", standbyErr: errs.New(errs.ErrConnection, "connection refused")},
		{name: "permission denied", standbyErr: errs.New(errs.ErrPermissionDenied, "Insufficient privileges", errs.WithErrorNum(errs.ZAPIPermissionDenied))},
		{name: "no metrics", standbyErr: errs.New(errs.ErrNoMetric, "no counters")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newMultiTaskCollector(t)
			counter := c.Schedule.GetTask("counter")

			counter.Start()
			retryDelay := c.handlePollError(counter, tt.standbyErr, time.Second, 1)
			assert.True(t, c.Schedule.IsStandBy())

			counter.Start()
			got := c.handlePollError(counter, errors.New("System busy"), time.Second, retryDelay)

			assert.True(t, c.Schedule.IsStandBy())
			assert.True(t, c.Schedule.IsTaskStandBy(counter))
			assert.Equal(t, got, retryDelay)
			assert.Equal(t, c.Status, uint8(2))
			assert.Equal(t, counter.GetInterval(), 5*time.Minute)

			// Success ends the standby and restores the normal interval.
			succeed(c, counter)
			assert.False(t, c.Schedule.IsStandBy())
			assert.Equal(t, counter.GetInterval(), 24*time.Hour)
			assert.Equal(t, c.Status, uint8(0))
		})
	}
}

// restFetchErr wraps an ONTAP REST error the way the REST collector returns it from PollData:
// FetchAllStream adds "error making request" and handleError adds "failed to fetch data".
func restFetchErr(code errs.OntapRestCode) error {
	restErr := errs.NewRest().StatusCode(404).Message(code.Name).Code(code.Code).API("/api/cluster/web").Build()
	return fmt.Errorf("failed to fetch data: %w", fmt.Errorf("error making request %w", restErr))
}

func TestHandlePollErrorStatus(t *testing.T) {
	unknownRest := restFetchErr(errs.OntapRestCode{Name: "Unexpected argument", Code: 262179})

	tests := []struct {
		name         string
		err          error
		wantStatus   uint8
		wantMessage  string
		wantStandBy  bool
		wantInterval time.Duration
	}{
		{
			// An API that does not exist on the cluster's ONTAP version is expected, not a failure.
			name:         "REST API not found stands by for an hour",
			err:          restFetchErr(errs.APINotFound),
			wantStatus:   1,
			wantMessage:  errs.APINotFound.Name,
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "unknown REST error fails and keeps a 3m interval, shorter than the 5m retry",
			err:          unknownRest,
			wantStatus:   2,
			wantMessage:  unknownRest.Error(),
			wantInterval: 3 * time.Minute,
		},
		{
			name:         "object not available stands by for an hour",
			err:          errs.New(errs.ErrObjectNotAvailable, "Counter collection is disabled", errs.WithErrorNum(errs.ZAPIInternalError)),
			wantStatus:   1,
			wantMessage:  errs.ErrObjectNotAvailable.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "unrecognized rejection fails and keeps a 3m interval, shorter than the 5m retry",
			err:          errs.New(errs.ErrAPIRequestRejected, "Instance name was not set for given object.", errs.WithErrorNum(errs.ZAPIInternalError)),
			wantStatus:   2,
			wantMessage:  errs.ErrAPIRequestRejected.Error(),
			wantInterval: 3 * time.Minute,
		},
		{
			name:         "auth failed fails and stands by for 5 minutes",
			err:          errs.New(errs.ErrAuthFailed, "401 Unauthorized", errs.WithStatus(401)),
			wantStatus:   2,
			wantMessage:  errs.ErrAuthFailed.Error(),
			wantStandBy:  true,
			wantInterval: 5 * time.Minute,
		},
		{
			name:         "permission denied fails and stands by for an hour",
			err:          errs.New(errs.ErrPermissionDenied, "Insufficient privileges", errs.WithErrorNum(errs.ZAPIPermissionDenied)),
			wantStatus:   2,
			wantMessage:  errs.ErrPermissionDenied.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "MetroCluster not configured stands by",
			err:          errs.New(errs.ErrMetroClusterNotConfigured, "MetroCluster is not configured in cluster"),
			wantStatus:   1,
			wantMessage:  errs.ErrMetroClusterNotConfigured.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "permission denied wins over object not available",
			err:          errors.Join(errs.ErrPermissionDenied, errs.ErrObjectNotAvailable),
			wantStatus:   2,
			wantMessage:  errs.ErrPermissionDenied.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "no instances stands by for 5 minutes",
			err:          errs.New(errs.ErrNoInstance, "For nfsv3 object, no instances were found to match the given query.", errs.WithErrorNum(errs.ZAPINoInstances)),
			wantStatus:   1,
			wantMessage:  errs.ErrNoInstance.Error(),
			wantStandBy:  true,
			wantInterval: 5 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, task := newPollErrorCollector(t)

			retryDelay := c.handlePollError(task, tt.err, time.Second, 1)

			assert.Equal(t, retryDelay, 1)
			assert.Equal(t, c.Status, tt.wantStatus)
			assert.Equal(t, c.Message, tt.wantMessage)
			assert.Equal(t, c.Schedule.IsStandBy(), tt.wantStandBy)
			assert.Equal(t, task.GetInterval(), tt.wantInterval)
		})
	}
}
