package zapi

import (
	"errors"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/pkg/errs"
)

func TestSensorErr(t *testing.T) {
	const sensors = "environment-sensors-get-iter"
	invalidOp := errs.New(errs.ErrAPIRequestRejected, "invalid operation", errs.WithErrorNum(errs.ZAPIInvalidOperation))

	tests := []struct {
		name  string
		query string
		err   error
		want  error
	}{
		{name: "sensors on a vsim", query: sensors, err: invalidOp, want: errs.ErrNoInstance},
		{name: "other query keeps rejection", query: "volume-get-iter", err: invalidOp, want: errs.ErrAPIRequestRejected},
		{name: "other errno keeps rejection", query: sensors, err: errs.New(errs.ErrAPIRequestRejected, "System busy", errs.WithErrorNum(errs.ZAPIInternalError)), want: errs.ErrAPIRequestRejected},
		{name: "connection error unchanged", query: sensors, err: errs.New(errs.ErrConnection, "refused"), want: errs.ErrConnection},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sensorErr(tt.query, tt.err)
			assert.ErrorIs(t, got, tt.want)
			if errors.Is(tt.want, errs.ErrNoInstance) {
				assert.False(t, errors.Is(got, errs.ErrAPIRequestRejected))
			}
		})
	}
}
