package cisco

import (
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/tree"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadTemplate_MDSAndNexus(t *testing.T) {
	confRoot := filepath.Join("..", "..", "..", "conf")

	baseDefault, err := tree.ImportYaml(filepath.Join(confRoot, "ciscorest", "default.yaml"))
	assert.Nil(t, err)
	// Nexus default.yaml must not include FCNeighbor
	assert.Nil(t, baseDefault.GetChildS("objects").GetChildS("FCNeighbor"))

	mdsDefault, err := tree.ImportYaml(filepath.Join(confRoot, "ciscorest", "mds", "default.yaml"))
	assert.Nil(t, err)
	merged := baseDefault.Copy()
	merged.Merge(mdsDefault, []string{""})
	assert.NotNil(t, merged.GetChildS("objects").GetChildS("FCNeighbor"))
	assert.NotNil(t, merged.GetChildS("objects").GetChildS("Interface"))

	opts := options.New(options.WithConfPath(confRoot))

	// MDS resolves FCNeighbor from mds/ and inherits Interface from nxos/
	for _, tc := range []struct {
		object   string
		wantPart string
	}{
		{"FCNeighbor", filepath.Join("ciscorest", "mds", "9.3.12", "fc_neighbor.yaml")},
		{"Interface", filepath.Join("ciscorest", "nxos", "9.3.12", "interface.yaml")},
	} {
		abc := collector.New("CiscoRest", tc.object, opts, merged.Copy(), nil, conf.Remote{Model: conf.MDS, Version: "9.4.5"})
		abc.Logger = slog.Default()
		c := &CiscoRest{AbstractCollector: abc}
		gotPath, err := c.LoadTemplate()
		assert.Nil(t, err)
		assert.True(t, strings.HasSuffix(gotPath, tc.wantPart))
	}

	// Nexus resolves Interface from nxos/
	abc := collector.New("CiscoRest", "Interface", opts, baseDefault.Copy(), nil, conf.Remote{Model: conf.NXOS, Version: "10.3.4"})
	abc.Logger = slog.Default()
	c := &CiscoRest{AbstractCollector: abc}
	gotPath, err := c.LoadTemplate()
	assert.Nil(t, err)
	assert.True(t, strings.HasSuffix(gotPath, filepath.Join("ciscorest", "nxos", "9.3.12", "interface.yaml")))
}
