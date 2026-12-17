package template

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors/cmperf"
	"github.com/netapp/harvest/v2/cmd/collectors/eseries"
	"github.com/netapp/harvest/v2/cmd/collectors/eseriesmel"
	"github.com/netapp/harvest/v2/cmd/collectors/eseriesperf"
	"github.com/netapp/harvest/v2/cmd/collectors/keyperf"
	"github.com/netapp/harvest/v2/cmd/collectors/rest"
	"github.com/netapp/harvest/v2/cmd/collectors/restperf"
	"github.com/netapp/harvest/v2/cmd/collectors/statperf"
	"github.com/netapp/harvest/v2/cmd/collectors/storagegrid"
	zapi "github.com/netapp/harvest/v2/cmd/collectors/zapi/collector"
	"github.com/netapp/harvest/v2/cmd/collectors/zapiperf"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
)

// pluginLoaders maps each conf/ directory to a minimal collector for constructing custom plugins.
var pluginLoaders = func() map[string]collector.Collector {
	ac := &collector.AbstractCollector{Logger: slog.New(slog.DiscardHandler)}
	return map[string]collector.Collector{
		"rest":        &rest.Rest{AbstractCollector: ac},
		"restperf":    &restperf.RestPerf{Rest: &rest.Rest{AbstractCollector: ac}},
		"keyperf":     &keyperf.KeyPerf{Rest: &rest.Rest{AbstractCollector: ac}},
		"statperf":    &statperf.StatPerf{Rest: &rest.Rest{AbstractCollector: ac}},
		"cmperf":      &cmperf.CmPerf{Rest: &rest.Rest{AbstractCollector: ac}},
		"zapi":        &zapi.Zapi{AbstractCollector: ac},
		"zapiperf":    &zapiperf.ZapiPerf{Zapi: &zapi.Zapi{AbstractCollector: ac}},
		"eseries":     &eseries.ESeries{AbstractCollector: ac},
		"eseriesperf": &eseriesperf.EseriesPerf{ESeries: &eseries.ESeries{AbstractCollector: ac}},
		"eseriesmel":  &eseriesmel.EseriesMel{AbstractCollector: ac},
		"storagegrid": &storagegrid.StorageGrid{AbstractCollector: ac},
	}
}()

// excludedConfDirs lists conf/ subdirectories not walked by ReadTemplate-based tests:
// ems uses an event-catalog schema, simple and unix only contain default.yaml, and
// aristarest and ciscorest use switch CLI templates without a counters section.
var excludedConfDirs = map[string]bool{
	"aristarest": true,
	"ciscorest":  true,
	"ems":        true,
	"simple":     true,
	"unix":       true,
}

func TestConfDirsCovered(t *testing.T) {
	entries, err := os.ReadDir(toConf)
	assert.Nil(t, err)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case pluginLoaders[name] == nil && !excludedConfDirs[name]:
			t.Errorf("conf/%s is neither in pluginLoaders nor excludedConfDirs", name)
		case pluginLoaders[name] != nil && excludedConfDirs[name]:
			t.Errorf("conf/%s is in both pluginLoaders and excludedConfDirs", name)
		}
	}
}

// TestCustomPluginsExist checks that every custom plugin in a template is known to its collector,
// including in templates skipped by TestExportLabelsExist. At runtime, an unknown plugin name only
// logs a warning.
func TestCustomPluginsExist(t *testing.T) {
	visitTemplates(t, func(path string, model Model) {
		loadCustomPlugins(t, path, model)
	}, allTemplatesButEms...)
}

// loadCustomPlugins instantiates model's custom plugins, failing the test if any are unknown.
func loadCustomPlugins(t *testing.T, path string, model Model) []plugin.Plugin {
	t.Helper()
	if len(model.customPlugins) == 0 {
		return nil
	}
	confDir := collectorPath(path)
	loader := pluginLoaders[confDir]
	if loader == nil {
		t.Errorf("no plugin loader for conf/%s, add it to pluginLoaders path=%s", confDir, shortPath(path))
		return nil
	}
	plugins := make([]plugin.Plugin, 0, len(model.customPlugins))
	for _, params := range model.customPlugins {
		name := params.GetNameS()
		p := loader.LoadPlugin(name, &plugin.AbstractPlugin{Params: params})
		if p == nil {
			t.Errorf("collector for conf/%s has no plugin named %s path=%s", confDir, name, shortPath(path))
			continue
		}
		plugins = append(plugins, p)
	}
	return plugins
}

// customPluginLabels returns all labels produced by model's custom plugins via source scanning and
// LabelProvider.
func customPluginLabels(t *testing.T, scanner *sourceScanner, path string, model Model) []string {
	t.Helper()
	var labels []string
	for _, p := range loadCustomPlugins(t, path, model) {
		scanned, err := scanner.pluginLabels(p)
		if err != nil {
			t.Errorf("failed to scan plugin=%T path=%s err=%v", p, shortPath(path), err)
		}
		labels = append(labels, scanned...)
		if lp, ok := p.(plugin.LabelProvider); ok {
			labels = append(labels, lp.NewLabels()...)
		}
	}
	return labels
}

func writeTestFile(t *testing.T, root, rel, src string) string {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestCustomPluginLabelsUseTemplate verifies that LabelProvider sees the plugin's YAML config in Params.
func TestCustomPluginLabelsUseTemplate(t *testing.T) {
	root := t.TempDir()
	scanner := newSourceScanner(repoRoot)

	for _, tc := range []struct {
		name    string
		plugins string
		want    string
		unwant  string
	}{
		{name: "default", plugins: "  - Volume\n", want: "style", unwant: "type"},
		{name: "historicalLabelsFalse", plugins: "  - Volume:\n      historicalLabels: false\n", want: "style", unwant: "type"},
		{name: "historicalLabelsTrue", plugins: "  - Volume:\n      historicalLabels: true\n", want: "type", unwant: "style"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestFile(t, root, "conf/restperf/9.12.0/volume.yaml", `
name: Volume
query: api/cluster/counter/tables/volume
object: volume
counters:
  - ^^name => volume
plugins:
`+tc.plugins)
			model, err := ReadTemplate(path)
			assert.Nil(t, err)
			labels := customPluginLabels(t, scanner, path, model)
			assert.True(t, slices.Contains(labels, tc.want))
			assert.False(t, slices.Contains(labels, tc.unwant))
		})
	}
}

func TestReadPlugins(t *testing.T) {
	model, err := unmarshalModel([]byte(`
name: Volume
query: api/storage/volumes
object: volume
counters:
  - ^^name => volume
  - ^state
  - size
  - size_used
plugins:
  - Aggregator:
      - node agg_label
  - LabelAgent:
      split:
        - volume ` + "`/`" + ` ,first_label
  - LabelAgent:
      split:
        - volume ` + "`/`" + ` ,second_label
  - MetricAgent:
      compute_metric:
        - size_available SUBTRACT size size_used
  - Max:
      - node<>node_vol_max
  - ChangeLog
  - Volume
  - Snapmirror:
      schedule:
        - data: 180s
`))
	assert.Nil(t, err)
	assert.Equal(t, model.pluginLabels, []string{"agg_label", "first_label", "second_label"})
	assert.Equal(t, len(model.PluginMetrics), 1)
	assert.Equal(t, model.PluginMetrics[0].Name, "size_available")
	assert.Equal(t, len(model.MultiplierMetrics), 2)

	customNames := make([]string, 0, len(model.customPlugins))
	for _, p := range model.customPlugins {
		customNames = append(customNames, p.GetNameS())
	}
	assert.Equal(t, customNames, []string{"Volume", "Snapmirror"})
}
