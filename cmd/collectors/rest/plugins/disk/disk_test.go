package disk

import (
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
)

func TestRunSetsSharedAndFailedLabels(t *testing.T) {
	tests := []struct {
		containerType string
		wantShared    string
		wantFailed    string
	}{
		{containerType: "shared", wantShared: "true", wantFailed: "false"},
		{containerType: "broken", wantShared: "false", wantFailed: "true"},
		{containerType: "aggregate", wantShared: "false", wantFailed: "false"},
		{containerType: "spare", wantShared: "false", wantFailed: "false"},
		{containerType: "", wantShared: "false", wantFailed: "false"},
	}

	d := New(plugin.New("Rest", options.New(), node.NewS("Disk"), nil, "disk", nil))
	data := matrix.New("Disk", "disk", "disk")
	for _, tt := range tests {
		instance, err := data.NewInstance("disk-" + tt.containerType)
		assert.Nil(t, err)
		instance.SetLabel("container_type", tt.containerType)
	}

	output, _, err := d.Run(map[string]*matrix.Matrix{"disk": data})
	assert.Nil(t, err)
	assert.Nil(t, output)

	for _, tt := range tests {
		t.Run("container_type="+tt.containerType, func(t *testing.T) {
			instance := data.GetInstance("disk-" + tt.containerType)
			assert.Equal(t, instance.GetLabel("shared"), tt.wantShared)
			assert.Equal(t, instance.GetLabel("failed"), tt.wantFailed)
		})
	}
}
