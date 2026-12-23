package snapshot

import (
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
)

func TestRunSetsOwnersFromTags(t *testing.T) {
	tests := []struct {
		name       string
		tags       string
		wantOwners string
	}{
		{name: "only owner tag", tags: "VOPL_owner=alice", wantOwners: "alice"},
		{name: "owner tag among others", tags: "env=prod,VOPL_owner=team-a,tier=gold", wantOwners: "team-a"},
		{name: "owner value with equals sign", tags: "VOPL_owner=a=b", wantOwners: "a=b"},
		{name: "owner tag without value", tags: "VOPL_owner", wantOwners: ""},
		{name: "no owner tag", tags: "env=prod,tier=gold", wantOwners: ""},
		{name: "no tags", tags: "", wantOwners: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(plugin.New("Rest", options.New(), node.NewS("Snapshot"), nil, "snapshot", nil))

			data := matrix.New("Snapshot", "snapshot", "snapshot")
			instance, err := data.NewInstance("snap1")
			assert.Nil(t, err)
			instance.SetLabel("tags", tt.tags)

			output, _, err := s.Run(map[string]*matrix.Matrix{"snapshot": data})
			assert.Nil(t, err)
			assert.Nil(t, output)

			assert.Equal(t, instance.GetLabel("owners"), tt.wantOwners)
		})
	}
}
