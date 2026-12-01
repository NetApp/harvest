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

// restFetchErr wraps an ONTAP REST error the way the REST collector returns it from PollData:
// FetchAllStream adds "error making request" and handleError adds "failed to fetch data".
func restFetchErr(code errs.OntapRestCode) error {
	restErr := errs.NewRest().StatusCode(404).Message(code.Name).Code(code.Code).API("/api/cluster/web").Build()
	return fmt.Errorf("failed to fetch data: %w", fmt.Errorf("error making request %w", restErr))
}

// An API that does not exist on the cluster's ONTAP version is expected, not a failure.
// The task stands by for an hour instead of entering the failed state.
func TestHandlePollErrorAPINotFoundStandsBy(t *testing.T) {
	c, task := newPollErrorCollector(t)

	retryDelay := c.handlePollError(task, restFetchErr(errs.APINotFound), time.Second, 1)

	assert.Equal(t, retryDelay, 1)
	assert.True(t, c.Schedule.IsStandBy())
	assert.Equal(t, task.GetInterval(), 1*time.Hour)
	assert.Equal(t, c.Status, uint8(1))
	assert.Equal(t, c.Message, errs.APINotFound.Name)
}

// Contrast with APINotFound: a REST error the collector does not recognize marks the collector failed
// and leaves the schedule alone.
func TestHandlePollErrorUnknownRestErrorFails(t *testing.T) {
	c, task := newPollErrorCollector(t)

	unknown := errs.OntapRestCode{Name: "Unexpected argument", Code: 262179}
	retryDelay := c.handlePollError(task, restFetchErr(unknown), time.Second, 1)

	assert.Equal(t, retryDelay, 1)
	assert.False(t, c.Schedule.IsStandBy())
	assert.Equal(t, task.GetInterval(), 3*time.Minute)
	assert.Equal(t, c.Status, uint8(2))
}

func TestHandlePollErrorStatus(t *testing.T) {
	metroCluster := errs.New(errs.ErrMetroClusterNotConfigured, "MetroCluster is not configured in cluster")

	tests := []struct {
		name         string
		err          error
		wantStatus   uint8
		wantMessage  string
		wantStandBy  bool
		wantInterval time.Duration
	}{
		{
			name:         "object not available stands by for an hour",
			err:          errs.New(errs.ErrObjectNotAvailable, "Counter collection is disabled", errs.WithErrorNum(errs.ZAPIInternalError)),
			wantStatus:   1,
			wantMessage:  errs.ErrObjectNotAvailable.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "unrecognized rejection fails at the normal interval",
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
			err:          metroCluster,
			wantStatus:   1,
			wantMessage:  errs.ErrMetroClusterNotConfigured.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "MetroCluster joined with a rejection takes the MetroCluster case",
			err:          errors.Join(errs.ErrAPIRequestRejected, metroCluster),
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
			// Guards against ErrPermissionDenied moving below a case that matches ErrAPIRequestRejected.
			name:         "permission denied wins over API request rejected",
			err:          errors.Join(errs.ErrPermissionDenied, errs.ErrAPIRequestRejected),
			wantStatus:   2,
			wantMessage:  errs.ErrPermissionDenied.Error(),
			wantStandBy:  true,
			wantInterval: time.Hour,
		},
		{
			name:         "ZAPI errno 61110 stands by as no instances",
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
