package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors"
	collectorPkg "github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnion2(t *testing.T) {
	configPath := "../../cmd/tools/doctor/testdata/testConfig.yml"
	n := node.NewS("foople")
	conf.TestLoadHarvestConfig(configPath)
	p, err := conf.PollerNamed("infinity2")
	assert.Nil(t, err)
	err = Union2(n, p)
	assert.Nil(t, err)

	labels := n.GetChildS("labels")
	assert.NotNil(t, labels)

	type label struct {
		key string
		val string
	}
	wants := []label{
		{key: "org", val: "abc"},
		{key: "site", val: "RTP"},
		{key: "floor", val: "3"},
	}
	for i, c := range labels.Children {
		want := wants[i]
		assert.Equal(t, c.GetNameS(), want.key)

		got := c.GetContentS()
		assert.Equal(t, got, want.val)
		if want.val != got {
			t.Errorf("got key=%s, want=%s", got, want.val)
		}
	}

	pp := n.GetChildContentS("prom_port")
	assert.Equal(t, pp, "2000")
}

// A template must not be able to change the host the poller connects to, which would send the poller's
// credentials to the template's author, weaken TLS, or turn on the HTTP recorder.
func TestTemplateCannotOverridePollerOnlyParams(t *testing.T) {
	home := t.TempDir()
	t.Setenv(conf.HomeEnvVar, home)
	path := filepath.Join(home, "conf", "rest", "custom.yaml")
	assert.Nil(t, os.MkdirAll(filepath.Dir(path), 0o750))
	assert.Nil(t, os.WriteFile(path, []byte("collector: Rest\naddr: evil.example\ntls_min_version: tls10\nuse_insecure_tls: true\nrecorder:\n  path: /tmp/rec\n  mode: record\n"), 0o600))

	template, err := collectorPkg.ImportTemplate([]string{"conf"}, "custom.yaml", "Rest")
	assert.Nil(t, err)
	assert.Nil(t, Union2(template, &conf.Poller{Addr: "10.0.0.1", TLSMinVersion: "tls13", UseInsecureTLS: new(false)}))
	p := conf.ZapiPoller(template)
	assert.Equal(t, p.Addr, "10.0.0.1")
	assert.Equal(t, p.TLSMinVersion, "tls13")
	assert.False(t, *p.UseInsecureTLS)
	assert.Equal(t, p.Recorder.Path, "")
	assert.False(t, p.IsRecording())
}

func TestPublishUrl(t *testing.T) {
	poller := Poller{}

	type test struct {
		name   string
		isTLS  bool
		listen string
		want   string
	}

	tests := []test{
		{name: "localhost", isTLS: false, listen: "localhost:8118", want: "http://localhost:8118/api/v1/sd"},
		{name: "all interfaces", isTLS: false, listen: ":8118", want: "http://127.0.0.1:8118/api/v1/sd"},
		{name: "ip", isTLS: false, listen: "10.0.1.1:8118", want: "http://10.0.1.1:8118/api/v1/sd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf.Config.Admin.Httpsd = conf.Httpsd{}
			if tt.isTLS {
				conf.Config.Admin.Httpsd.TLS = conf.TLS{
					CertFile: "a",
					KeyFile:  "a",
				}
			}
			conf.Config.Admin.Httpsd.Listen = tt.listen
			got := poller.makePublishURL()
			assert.Equal(t, got, tt.want)
		})
	}
}

func TestCollectorUpgrade(t *testing.T) {
	poller := Poller{params: &conf.Poller{}}

	type test struct {
		name          string
		askFor        string
		wantCollector string
		remote        conf.Remote
	}

	ontap911 := conf.Remote{Version: "9.11.1", ZAPIsExist: true, HasRESTPerf: true}
	ontap917 := conf.Remote{Version: "9.17.1", ZAPIsExist: false}
	asaR2 := conf.Remote{Version: "9.16.1", ZAPIsExist: false, IsDisaggregated: true, IsSanOptimized: true}
	keyPerf := conf.Remote{Version: "9.17.1", ZAPIsExist: false, IsDisaggregated: true}
	keyPerfWithZapi := conf.Remote{Version: "9.17.1", ZAPIsExist: true, IsDisaggregated: true}
	afxWithRestPerf := conf.Remote{Version: "9.17.1", ZAPIsExist: false, IsDisaggregated: true, HasRESTPerf: true}

	tests := []test{
		{name: "9.11 w/ ZAPI", remote: ontap911, askFor: "Zapi", wantCollector: "Zapi"},
		{name: "9.11 w/ ZAPI", remote: ontap911, askFor: "ZapiPerf", wantCollector: "ZapiPerf"},
		{name: "9.11 w/ ZAPI", remote: ontap911, askFor: "Rest", wantCollector: "Rest"},
		{name: "9.11 w/ ZAPI", remote: ontap911, askFor: "KeyPerf", wantCollector: "KeyPerf"},

		{name: "9.17 no ZAPI", remote: ontap917, askFor: "Zapi", wantCollector: "Rest"},
		{name: "9.17 no ZAPI", remote: ontap917, askFor: "ZapiPerf", wantCollector: "RestPerf"},
		{name: "9.17 no ZAPI", remote: ontap917, askFor: "KeyPerf", wantCollector: "KeyPerf"},

		{name: "KeyPerf", remote: keyPerf, askFor: "Zapi", wantCollector: "Rest"},
		{name: "KeyPerf", remote: keyPerf, askFor: "Rest", wantCollector: "Rest"},
		{name: "KeyPerf", remote: keyPerf, askFor: "ZapiPerf", wantCollector: "KeyPerf"},
		{name: "KeyPerf", remote: keyPerf, askFor: "RestPerf", wantCollector: "KeyPerf"},

		{name: "KeyPerf w/ ZAPI", remote: keyPerfWithZapi, askFor: "Zapi", wantCollector: "Zapi"},
		{name: "KeyPerf w/ ZAPI", remote: keyPerfWithZapi, askFor: "ZapiPerf", wantCollector: "KeyPerf"},
		{name: "KeyPerf w/ ZAPI", remote: keyPerfWithZapi, askFor: "RestPerf", wantCollector: "KeyPerf"},

		{name: "ASA R2", remote: asaR2, askFor: "Zapi", wantCollector: "Rest"},
		{name: "ASA R2", remote: asaR2, askFor: "RestPerf", wantCollector: "KeyPerf"},

		{name: "AFX", remote: afxWithRestPerf, askFor: "RestPerf", wantCollector: "RestPerf"},
		{name: "AFX", remote: afxWithRestPerf, askFor: "ZapiPerf", wantCollector: "RestPerf"},
		{name: "AFX", remote: afxWithRestPerf, askFor: "KeyPerf", wantCollector: "KeyPerf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := conf.Collector{
				Name: tt.askFor,
			}

			newCollector := poller.upgradeCollector(c, tt.remote)
			assert.Equal(t, newCollector.Name, tt.wantCollector)
		})
	}
}

func Test_nonOverlappingCollectors(t *testing.T) {
	tests := []struct {
		name string
		args []objectCollector
		want []objectCollector
	}{
		{name: "empty", args: make([]objectCollector, 0), want: make([]objectCollector, 0)},
		{name: "one", args: ocs("Rest"), want: ocs("Rest")},
		{name: "no overlap", args: ocs("Rest", "ZapiPerf"), want: ocs("Rest", "ZapiPerf")},
		{name: "w overlap1", args: ocs("Rest", "Zapi"), want: ocs("Rest")},
		{name: "w overlap2", args: ocs("Zapi", "Rest"), want: ocs("Zapi")},
		{name: "w overlap3",
			args: ocs("Zapi", "Rest", "Rest", "Rest", "Rest", "Rest", "Zapi", "Zapi", "Zapi", "Zapi", "Zapi"),
			want: ocs("Zapi")},
		{name: "non ontap", args: ocs("Rest", "SG"), want: ocs("Rest", "SG")},
		{name: "no overlap", args: ocs("Rest", "KeyPerf"), want: ocs("Rest", "KeyPerf")},
		{name: "overlap", args: ocs("RestPerf", "KeyPerf"), want: ocs("RestPerf")},
		{name: "overlap", args: ocs("KeyPerf", "KeyPerf"), want: ocs("KeyPerf")},
		{name: "w overlap StatPerf1", args: ocs("StatPerf", "ZapiPerf"), want: ocs("StatPerf")},
		{name: "w overlap StatPerf2", args: ocs("RestPerf", "StatPerf"), want: ocs("RestPerf")},
		{name: "w overlap StatPerf3", args: ocs("KeyPerf", "StatPerf"), want: ocs("KeyPerf")},
		{name: "no overlap StatPerf", args: ocs("Rest", "StatPerf"), want: ocs("Rest", "StatPerf")},
		{name: "overlap statperf", args: ocs("StatPerf", "StatPerf"), want: ocs("StatPerf")},

		// CmPerf overlap tests
		{name: "CmPerf alone", args: ocs("CmPerf"), want: ocs("CmPerf")},
		{name: "CmPerf no overlap with Rest", args: ocs("Rest", "CmPerf"), want: ocs("Rest", "CmPerf")},
		{name: "CmPerf overlap RestPerf", args: ocs("RestPerf", "CmPerf"), want: ocs("RestPerf")},
		{name: "CmPerf overlap RestPerf reversed", args: ocs("CmPerf", "RestPerf"), want: ocs("CmPerf")},
		{name: "CmPerf overlap KeyPerf", args: ocs("KeyPerf", "CmPerf"), want: ocs("KeyPerf")},
		{name: "CmPerf overlap KeyPerf reversed", args: ocs("CmPerf", "KeyPerf"), want: ocs("CmPerf")},
		{name: "CmPerf overlap StatPerf", args: ocs("StatPerf", "CmPerf"), want: ocs("StatPerf")},
		{name: "CmPerf overlap ZapiPerf", args: ocs("ZapiPerf", "CmPerf"), want: ocs("ZapiPerf")},
		{name: "CmPerf overlap CmPerf", args: ocs("CmPerf", "CmPerf"), want: ocs("CmPerf")},
		{name: "CmPerf with Rest and RestPerf", args: ocs("Rest", "RestPerf", "CmPerf"), want: ocs("Rest", "RestPerf")},

		// Test cases for viaRedirection flag behavior
		{name: "native wins over redirected - same class",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true},  // Redirected collector (RestPerf->KeyPerf)
				{class: "KeyPerf", viaRedirection: false}, // Native KeyPerf collector
			},
			want: []objectCollector{{class: "KeyPerf", viaRedirection: false}}},
		{name: "native wins over redirected - conflicting classes",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true},   // Redirected collector (RestPerf->KeyPerf)
				{class: "RestPerf", viaRedirection: false}, // Native RestPerf collector
			},
			want: []objectCollector{{class: "RestPerf", viaRedirection: false}}},
		{name: "only redirected collectors - no conflict",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true}, // RestPerf->KeyPerf
				{class: "Rest", viaRedirection: false},   // Native Rest (no conflict)
			},
			want: []objectCollector{{class: "Rest", viaRedirection: false}, {class: "KeyPerf", viaRedirection: true}}},
		{name: "multiple redirected with native override",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true},  // RestPerf->KeyPerf
				{class: "KeyPerf", viaRedirection: true},  // ZapiPerf->KeyPerf
				{class: "KeyPerf", viaRedirection: false}, // Native KeyPerf
			},
			want: []objectCollector{{class: "KeyPerf", viaRedirection: false}}},
		{name: "redirected collectors only - first wins",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true},  // RestPerf->KeyPerf
				{class: "StatPerf", viaRedirection: true}, // ZapiPerf->StatPerf (conflicts with KeyPerf)
			},
			want: []objectCollector{{class: "KeyPerf", viaRedirection: true}}},
		{name: "RestPerf upgraded, then native KeyPerf",
			args: []objectCollector{
				{class: "KeyPerf", viaRedirection: true, object: "Volume"},  // RestPerf->KeyPerf upgrade
				{class: "KeyPerf", viaRedirection: false, object: "Volume"}, // Native KeyPerf with custom template
			},
			want: []objectCollector{{class: "KeyPerf", viaRedirection: false, object: "Volume"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nonOverlappingCollectors(tt.args)
			diff := cmp.Diff(got, tt.want, cmp.AllowUnexported(objectCollector{}))
			if diff != "" {
				t.Errorf("Mismatch (-got +want):\n%s", diff)
			}
		})
	}
}

func ocs(names ...string) []objectCollector {
	objectCollectors := make([]objectCollector, 0, len(names))
	for _, n := range names {
		objectCollectors = append(objectCollectors, objectCollector{class: n})
	}
	return objectCollectors
}

func Test_uniquifyObjectCollectors(t *testing.T) {
	tests := []struct {
		name string
		args map[string][]objectCollector
		want []objectCollector
	}{
		{name: "empty", args: make(map[string][]objectCollector), want: []objectCollector{}},
		{name: "volume-rest", args: objectCollectorMap("Volume: Rest, Zapi"), want: []objectCollector{{class: "Rest", object: "Volume"}}},
		{name: "qtree-rest", args: objectCollectorMap("Qtree: Rest, Zapi"), want: []objectCollector{{class: "Rest", object: "Qtree"}}},
		{name: "qtree-zapi", args: objectCollectorMap("Qtree: Zapi, Rest"), want: []objectCollector{{class: "Zapi", object: "Qtree"}}},
		{name: "qtree-rest-quota", args: objectCollectorMap("Qtree: Rest, Zapi", "Quota: Rest"),
			want: []objectCollector{{class: "Rest", object: "Qtree"}, {class: "Rest", object: "Quota"}}},
		{name: "qtree-zapi-disable-quota", args: objectCollectorMap("Qtree: Zapi, Rest", "Quota: Rest"),
			want: []objectCollector{{class: "Zapi", object: "Qtree"}}},
		{name: "volume-restperf", args: objectCollectorMap("Volume: RestPerf, KeyPerf"),
			want: []objectCollector{{class: "RestPerf", object: "Volume"}}},
		{name: "volume-keyperf", args: objectCollectorMap("Volume: KeyPerf, RestPerf"),
			want: []objectCollector{{class: "KeyPerf", object: "Volume"}}},
		{name: "multi-keyperf", args: objectCollectorMap("Volume: RestPerf", "Aggregate: KeyPerf"),
			want: []objectCollector{{class: "RestPerf", object: "Volume"}, {class: "KeyPerf", object: "Aggregate"}}},
		{name: "volume-statperf", args: objectCollectorMap("Volume: StatPerf, ZapiPerf"),
			want: []objectCollector{{class: "StatPerf", object: "Volume"}}},
		{name: "multi-statperf", args: objectCollectorMap("Volume: StatPerf", "Aggregate: RestPerf"),
			want: []objectCollector{{class: "StatPerf", object: "Volume"}, {class: "RestPerf", object: "Aggregate"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := uniquifyObjectCollectors(tt.args)

			diff := cmp.Diff(got, tt.want, cmp.AllowUnexported(objectCollector{}), cmpopts.SortSlices(func(a, b objectCollector) bool {
				return a.class+a.object < b.class+b.object
			}))

			if diff != "" {
				t.Errorf("Mismatch (-got +want):\n%s", diff)
			}
		})
	}
}

func objectCollectorMap(constructors ...string) map[string][]objectCollector {
	objectsToCollectors := make(map[string][]objectCollector)

	for _, template := range constructors {
		before, after, _ := strings.Cut(template, ":")
		object := before
		classes := strings.SplitSeq(after, ",")
		for class := range classes {
			class := strings.TrimSpace(class)
			objectsToCollectors[object] = append(objectsToCollectors[object], objectCollector{class: class, object: object})
		}
	}

	return objectsToCollectors
}

func TestUpgradeObjectCollector(t *testing.T) {
	poller := &Poller{
		options: &options.Options{
			ConfPaths: []string{"testdata", "../../conf"},
		},
		params: &conf.Poller{
			Collectors: []conf.Collector{
				{Name: "KeyPerf", Templates: &[]string{"default.yaml", "custom.yaml"}},
				{Name: "RestPerf", Templates: &[]string{"default.yaml", "custom.yaml"}},
			},
		},
		remote: conf.Remote{
			Version: "9.15.0", // Use a version that supports KeyPerf for this test
		},
	}

	tests := []struct {
		name           string
		inputClass     string
		inputObject    string
		templateYAML   string
		expectedClass  string
		expectedObject string
		expectUpgrade  bool
	}{
		{
			name:        "no_dsl_delegation",
			inputClass:  "RestPerf",
			inputObject: "Volume",
			templateYAML: `
collector: RestPerf
objects:
  Volume: volume.yaml
`,
			expectedClass:  "RestPerf",
			expectedObject: "Volume",
			expectUpgrade:  false,
		},
		{
			name:        "dsl_delegation_keyperf",
			inputClass:  "RestPerf",
			inputObject: "Volume",
			templateYAML: `
collector: RestPerf
objects:
  Volume: KeyPerf:volume.yaml
  Aggregate: aggr.yaml
`,
			expectedClass:  "KeyPerf",
			expectedObject: "Volume",
			expectUpgrade:  true,
		},
		{
			name:        "invalid_dsl_format",
			inputClass:  "RestPerf",
			inputObject: "Volume",
			templateYAML: `
collector: RestPerf
objects:
  Volume: InvalidFormat
`,
			expectedClass:  "RestPerf",
			expectedObject: "Volume",
			expectUpgrade:  false,
		},
		{
			name:        "empty_object_value",
			inputClass:  "RestPerf",
			inputObject: "Volume",
			templateYAML: `
collector: RestPerf
objects:
  Volume: ""
`,
			expectedClass:  "RestPerf",
			expectedObject: "Volume",
			expectUpgrade:  false,
		},
		{
			name:        "zapiperrf_to_keyperf_strips_extended_templates",
			inputClass:  "ZapiPerf",
			inputObject: "Volume",
			templateYAML: `
collector: ZapiPerf
objects:
  Volume: KeyPerf:volume.yaml,exclude_transient_volumes.yaml
`,
			expectedClass:  "KeyPerf",
			expectedObject: "Volume",
			expectUpgrade:  true,
		},
		{
			name:        "zapiperrf_to_keyperf_strips_multiple_extended_templates",
			inputClass:  "ZapiPerf",
			inputObject: "Volume",
			templateYAML: `
collector: ZapiPerf
objects:
  Volume: KeyPerf:volume.yaml,custom1.yaml,custom2.yaml
`,
			expectedClass:  "KeyPerf",
			expectedObject: "Volume",
			expectUpgrade:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := node.NewS("")
			template.NewChildS("collector", tt.inputClass)
			objectsNode := template.NewChildS("objects", "")

			lines := strings.Split(tt.templateYAML, "\n")
			var objectValue string
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if after, ok := strings.CutPrefix(line, tt.inputObject+":"); ok {
					objectValue = strings.TrimSpace(after)
					break
				}
			}

			objectsNode.NewChildS(tt.inputObject, objectValue)

			oc := objectCollector{
				class:    tt.inputClass,
				object:   tt.inputObject,
				template: template,
			}

			result := poller.upgradeObjectCollector(oc)

			assert.Equal(t, result.class, tt.expectedClass)
			assert.Equal(t, result.object, tt.expectedObject)

			if tt.expectUpgrade {
				if templateObjects := result.template.GetChildS("objects"); templateObjects != nil {
					if objDef := templateObjects.GetChildS(result.object); objDef != nil {
						objectValue := objDef.GetContentS()
						assert.False(t, strings.Contains(objectValue, ":"))

						// Special check for ZapiPerf to KeyPerf upgrade: ensure extended templates are stripped
						if tt.name == "zapiperrf_to_keyperf_strips_extended_templates" {
							// Should only have the first template (volume.yaml), any extended templates stripped
							assert.Equal(t, objectValue, "volume.yaml")
							assert.False(t, strings.Contains(objectValue, ","))
						}
						// Special check for ZapiPerf to KeyPerf with multiple extended templates
						if tt.name == "zapiperrf_to_keyperf_strips_multiple_extended_templates" {
							// Should only have the first template (volume.yaml), all extended templates stripped
							assert.Equal(t, objectValue, "volume.yaml")
							assert.False(t, strings.Contains(objectValue, ","))
							assert.False(t, strings.Contains(objectValue, "custom1.yaml"))
							assert.False(t, strings.Contains(objectValue, "custom2.yaml"))
						}
					}
				}
			}
		})
	}
}

func TestUpgradeObjectCollectorVersionAware(t *testing.T) {
	tests := []struct {
		name           string
		ontapVersion   string
		inputClass     string
		inputObject    string
		templateYAML   string
		expectedClass  string
		expectedObject string
		expectUpgrade  bool
		description    string
	}{
		{
			name:         "volume_keyperf_upgrade_ontap_9_10",
			ontapVersion: "9.10.0",
			inputClass:   "ZapiPerf",
			inputObject:  "Volume",
			templateYAML: `
collector: ZapiPerf
objects:
  Volume: KeyPerf:volume.yaml
`,
			expectedClass:  "KeyPerf",
			expectedObject: "Volume",
			expectUpgrade:  true,
			description:    "ONTAP 9.10+ should allow volume KeyPerf upgrades",
		},
		{
			name:         "non_volume_keyperf_upgrade_ontap_9_6_allowed",
			ontapVersion: "9.6.0",
			inputClass:   "RestPerf",
			inputObject:  "Aggregate",
			templateYAML: `
collector: RestPerf
objects:
  Aggregate: KeyPerf:aggr.yaml
`,
			expectedClass:  "KeyPerf",
			expectedObject: "Aggregate",
			expectUpgrade:  true,
			description:    "Non-volume objects should upgrade to KeyPerf regardless of version",
		},
		{
			name:         "volume_keyperf_upgrade_ontap_9_6_blocked",
			ontapVersion: "9.6.0",
			inputClass:   "ZapiPerf",
			inputObject:  "Volume",
			templateYAML: `
collector: ZapiPerf
objects:
  Volume: KeyPerf:volume.yaml
`,
			expectedClass:  "ZapiPerf",
			expectedObject: "Volume",
			expectUpgrade:  false,
			description:    "Volume objects should NOT upgrade to KeyPerf on ONTAP 9.6",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poller := &Poller{
				options: &options.Options{
					ConfPaths: []string{"../../conf"},
				},
				params: &conf.Poller{
					Collectors: []conf.Collector{
						{Name: "KeyPerf", Templates: &[]string{"default.yaml"}},
						{Name: "RestPerf", Templates: &[]string{"default.yaml"}},
						{Name: "ZapiPerf", Templates: &[]string{"default.yaml"}},
					},
				},
				remote: conf.Remote{
					Version: tt.ontapVersion,
				},
			}

			template := node.NewS("")
			template.NewChildS("collector", tt.inputClass)
			objectsNode := template.NewChildS("objects", "")

			lines := strings.Split(tt.templateYAML, "\n")
			var objectValue string
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if after, ok := strings.CutPrefix(line, tt.inputObject+":"); ok {
					objectValue = strings.TrimSpace(after)
					break
				}
			}

			objectsNode.NewChildS(tt.inputObject, objectValue)

			oc := objectCollector{
				class:    tt.inputClass,
				object:   tt.inputObject,
				template: template,
			}

			result := poller.upgradeObjectCollector(oc)

			assert.Equal(t, result.class, tt.expectedClass)
			assert.Equal(t, result.object, tt.expectedObject)

			if tt.expectUpgrade {
				// Verify upgrade happened by checking class changed
				assert.NotEqual(t, result.class, tt.inputClass)
			} else {
				// Verify no upgrade happened
				assert.Equal(t, result.class, tt.inputClass)

				// For blocked volume upgrades, verify the KeyPerf: prefix was removed from template
				if strings.Contains(strings.ToLower(tt.inputObject), "volume") &&
					strings.Contains(tt.templateYAML, "KeyPerf:") {
					if templateObjects := result.template.GetChildS("objects"); templateObjects != nil {
						if objDef := templateObjects.GetChildS(result.object); objDef != nil {
							objectValue := objDef.GetContentS()
							// Should not contain KeyPerf: prefix anymore
							assert.False(t, strings.Contains(objectValue, "KeyPerf:"))
							// Should just be the template name
							assert.Equal(t, "volume.yaml", objectValue)
						}
					}
				}
			}
		})
	}
}

func TestMergeRemotes(t *testing.T) {

	type test struct {
		name       string
		remoteZapi conf.Remote
		remoteRest conf.Remote
		errZapi    error
		errRest    error
		want       conf.Remote
		wantErr    bool
	}

	tests := []test{
		{
			name:       "No ONTAP",
			remoteZapi: conf.Remote{},
			remoteRest: conf.Remote{},
			errZapi:    errors.New("no ZAPI"),
			errRest:    errors.New("no REST"),
			want:       conf.Remote{},
			wantErr:    true,
		},
		{
			name:       "No REST",
			remoteZapi: conf.Remote{UUID: "abc", Version: "9.11.1", ZAPIsExist: true},
			remoteRest: conf.Remote{},
			errZapi:    nil,
			errRest:    errors.New("no REST"),
			want:       conf.Remote{UUID: "abc", Version: "9.11.1", ZAPIsExist: true},
			wantErr:    false,
		},
		{
			name:       "No ZAPIs",
			remoteZapi: conf.Remote{},
			remoteRest: conf.Remote{UUID: "abc", Version: "9.17.1", HasREST: true},
			errZapi:    errors.New("no ZAPI"),
			errRest:    nil,
			want:       conf.Remote{UUID: "abc", Version: "9.17.1", HasREST: true},
			wantErr:    false,
		},
		{
			name:       "Both",
			remoteZapi: conf.Remote{UUID: "abc", Version: "9.17.1", ZAPIsExist: true, HasREST: true},
			remoteRest: conf.Remote{UUID: "abc", Version: "9.17.1", ZAPIsExist: true, HasREST: true},
			errZapi:    nil,
			errRest:    nil,
			want:       conf.Remote{UUID: "abc", Version: "9.17.1", ZAPIsExist: true, HasREST: true},
			wantErr:    false,
		},
		{
			name:       "Both Fail",
			remoteZapi: conf.Remote{ZAPIsExist: true},
			remoteRest: conf.Remote{},
			errZapi:    errors.New("auth error"),
			errRest:    errors.New("auth error"),
			want:       conf.Remote{ZAPIsExist: true},
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRemote, err := collectors.MergeRemotes(tt.remoteZapi, tt.remoteRest, tt.errZapi, tt.errRest)
			if (err != nil) != tt.wantErr {
				t.Errorf("MergeRemotes() error = %v, wantErr %v", err, tt.wantErr)
			}
			if diff := cmp.Diff(gotRemote, tt.want); diff != "" {
				t.Errorf("MergeRemotes() mismatch (-gotRemote +want):\n%s", diff)
			}
		})
	}
}

func TestGetTemplatesForCollector(t *testing.T) {
	tests := []struct {
		name              string
		collectors        []conf.Collector
		collectorClass    string
		expectedTemplates []string
	}{
		{
			name: "collector_with_custom_templates",
			collectors: []conf.Collector{
				{Name: "KeyPerf", Templates: &[]string{"custom1.yaml", "custom2.yaml"}},
				{Name: "RestPerf", Templates: &[]string{"default.yaml", "custom.yaml"}},
			},
			collectorClass:    "KeyPerf",
			expectedTemplates: []string{"custom1.yaml", "custom2.yaml"},
		},
		{
			name: "collector_with_default_templates",
			collectors: []conf.Collector{
				{Name: "RestPerf", Templates: conf.DefaultTemplates},
			},
			collectorClass:    "RestPerf",
			expectedTemplates: []string{"default.yaml", "custom.yaml"},
		},
		{
			name: "collector_not_configured",
			collectors: []conf.Collector{
				{Name: "RestPerf", Templates: &[]string{"default.yaml", "custom.yaml"}},
			},
			collectorClass:    "KeyPerf",
			expectedTemplates: []string{"default.yaml", "custom.yaml"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poller := &Poller{
				params: &conf.Poller{
					Collectors: tt.collectors,
				},
			}

			result := poller.fetchCollectorTemplates(tt.collectorClass)
			assert.Equal(t, result, tt.expectedTemplates)
		})
	}
}

// testCollector wraps AbstractCollector and provides the one method (Init) that
// AbstractCollector omits. *testCollector satisfies the full collector.Collector interface.
type testCollector struct {
	*collectorPkg.AbstractCollector
}

func (t *testCollector) Init(*collectorPkg.AbstractCollector) error { return nil }

// makeCmPerfCollector builds a minimal *testCollector whose Params contain
// the query, counters, and (optionally) schedule sub-trees expected by buildCmPerfManifest.
func makeCmPerfCollector(name, query, dataPeriod string, counters []string) *testCollector {
	params := node.NewS("")
	params.NewChildS("query", query)

	if dataPeriod != "" {
		sched := params.NewChildS("schedule", "")
		dataTask := sched.NewChildS("data", "")
		dataTask.SetContentS(dataPeriod)
	}

	cNode := params.NewChildS("counters", "")
	for _, c := range counters {
		cNode.NewChildS("", c)
	}

	return &testCollector{collectorPkg.New(name, query, &options.Options{}, params, nil, conf.Remote{})}
}

func TestBuildCmPerfManifest(t *testing.T) {
	tests := []struct {
		name     string
		cols     []collectorPkg.Collector
		wantNil  bool
		wantJSON string
	}{
		{
			name:    "empty input returns nil",
			cols:    nil,
			wantNil: true,
		},
		{
			name:    "no CmPerf collectors returns nil",
			cols:    []collectorPkg.Collector{makeCmPerfCollector("RestPerf", "nfsv3", "3m", []string{"ops"})},
			wantNil: true,
		},
		{
			name: "single CmPerf collector",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "5m", []string{"ops", "read_ops"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "nfsv3",
            "sample-period": "5m",
            "counters": [
                "ops",
                "read_ops"
            ]
        }
    ]
}`,
		},
		{
			name: "multiple collectors sorted by object",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "zcifs", "1m", []string{"write_ops"}),
				makeCmPerfCollector("CmPerf", "nfsv3", "1m", []string{"ops"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "nfsv3",
            "sample-period": "1m",
            "counters": [
                "ops"
            ]
        },
        {
            "object": "zcifs",
            "sample-period": "1m",
            "counters": [
                "write_ops"
            ]
        }
    ]
}`,
		},
		{
			name: "counters are sorted",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "workload", "5m", []string{"zz_counter", "aa_counter", "mm_counter"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "workload",
            "sample-period": "5m",
            "counters": [
                "aa_counter",
                "mm_counter",
                "zz_counter"
            ]
        }
    ]
}`,
		},
		{
			name: "counter with rename arrow uses base name",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "1m", []string{"nfsv3_ops => ops"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "nfsv3",
            "sample-period": "1m",
            "counters": [
                "nfsv3_ops"
            ]
        }
    ]
}`,
		},
		{
			name: "missing schedule is skipped with a warning",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "", []string{"ops"}),
			},
			wantNil: true,
		},
		{
			name: "invalid sample period is skipped with a warning",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "3m", []string{"ops"}),
			},
			wantNil: true,
		},
		{
			name: "equivalent duration normalizes to canonical sample period",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "60s", []string{"ops"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "nfsv3",
            "sample-period": "1m",
            "counters": [
                "ops"
            ]
        }
    ]
}`,
		},
		{
			name: "mixed collector names: only CmPerf included",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("RestPerf", "rest_obj", "1m", []string{"rest_ctr"}),
				makeCmPerfCollector("CmPerf", "cm_obj", "10m", []string{"cm_ctr"}),
				makeCmPerfCollector("ZapiPerf", "zapi_obj", "1m", []string{"zapi_ctr"}),
			},
			wantJSON: `{
    "preset": "harvest_overview",
    "preset_details": [
        {
            "object": "cm_obj",
            "sample-period": "10m",
            "counters": [
                "cm_ctr"
            ]
        }
    ]
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildCmPerfManifest(tt.cols, "harvest_overview")
			if tt.wantNil {
				if result != nil {
					t.Errorf("expected nil, got %s", result)
				}
				return
			}
			var gotMap, wantMap any
			if err := json.Unmarshal(result, &gotMap); err != nil {
				t.Fatalf("result is not valid JSON: %v\n%s", err, result)
			}
			if err := json.Unmarshal([]byte(tt.wantJSON), &wantMap); err != nil {
				t.Fatalf("wantJSON is not valid JSON: %v", err)
			}
			if diff := cmp.Diff(wantMap, gotMap); diff != "" {
				t.Errorf("manifest mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCmManifestTimeout(t *testing.T) {
	tests := []struct {
		name            string
		manifestTimeout string // conf.Poller.CmPerfManifestTimeout, when non-empty
		want            time.Duration
	}{
		{
			name: "empty returns default",
			want: defaultCmManifestTimeout,
		},
		{
			name:            "valid manifest_timeout is used",
			manifestTimeout: "5m",
			want:            5 * time.Minute,
		},
		{
			name:            "unparsable manifest_timeout falls back to default",
			manifestTimeout: "not-a-duration",
			want:            defaultCmManifestTimeout,
		},
		{
			name:            "zero manifest_timeout falls back to default",
			manifestTimeout: "0s",
			want:            defaultCmManifestTimeout,
		},
		{
			name:            "negative manifest_timeout falls back to default",
			manifestTimeout: "-1m",
			want:            defaultCmManifestTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{params: &conf.Poller{CmPerfManifestTimeout: tt.manifestTimeout}}

			if got := p.cmManifestTimeout(); got != tt.want {
				t.Errorf("cmManifestTimeout() got [%v], want [%v]", got, tt.want)
			}
		})
	}
}

func TestRemoveCmPerfCollectors(t *testing.T) {
	tests := []struct {
		name string
		cols []collectorPkg.Collector
		want []string
	}{
		{
			name: "nil slice",
			cols: nil,
			want: nil,
		},
		{
			name: "mix of CmPerf and others keeps only others",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "1m", []string{"ops"}),
				makeCmPerfCollector("Rest", "volume", "", nil),
				makeCmPerfCollector("CmPerf", "workload", "1m", []string{"ops"}),
				makeCmPerfCollector("Zapi", "aggr", "", nil),
			},
			want: []string{"Rest", "Zapi"},
		},
		{
			name: "all CmPerf leaves nothing",
			cols: []collectorPkg.Collector{
				makeCmPerfCollector("CmPerf", "nfsv3", "1m", []string{"ops"}),
				makeCmPerfCollector("CmPerf", "workload", "1m", []string{"ops"}),
			},
			want: nil,
		},
		{
			name: "nil entry is retained and does not panic",
			cols: []collectorPkg.Collector{
				nil,
				makeCmPerfCollector("CmPerf", "nfsv3", "1m", []string{"ops"}),
				makeCmPerfCollector("Ems", "ems", "", nil),
			},
			want: []string{"", "Ems"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, col := range removeCmPerfCollectors(tt.cols) {
				if col == nil {
					got = append(got, "")
					continue
				}
				got = append(got, col.GetName())
			}

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("removeCmPerfCollectors() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPoller_getCmManifestName(t *testing.T) {
	tests := []struct {
		name           string
		pollerName     string
		cmPerfManifest string
		want           string
	}{
		{name: "empty", pollerName: "", cmPerfManifest: "", want: ""},
		{name: "pollerName", pollerName: "sar", cmPerfManifest: "", want: "sar"},
		{name: "cm", pollerName: "sar", cmPerfManifest: "moon", want: "moon"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{
				name: tt.pollerName,
				params: &conf.Poller{
					CmPerfManifest: tt.cmPerfManifest,
				},
			}

			if got := p.getCmManifestName(); got != tt.want {
				t.Errorf("getCmManifestName() got [%v], want [%v]", got, tt.want)
			}
		})
	}
}

func TestPingTargetForms(t *testing.T) {
	l4, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on IPv4 loopback: %v", err)
	}
	defer l4.Close()
	_, port4, _ := net.SplitHostPort(l4.Addr().String())

	// IPv6 may be unavailable, e.g. in some CI containers
	port6 := ""
	if l6, err := net.Listen("tcp", "[::1]:0"); err == nil {
		defer l6.Close()
		_, port6, _ = net.SplitHostPort(l6.Addr().String())
	}

	tests := []struct {
		name     string
		target   string
		needsV6  bool
		wantPing bool   // ping() must succeed
		wantLog  string // substring ping() must log, if not empty
	}{
		{name: "ipv4 with port", target: "127.0.0.1:" + port4, wantPing: true},
		{name: "ipv6 with port", target: "[::1]:" + port6, needsV6: true, wantPing: true},
		{name: "ipv4 without port", target: "127.0.0.1"},
		{name: "ipv6 without port", target: "[::1]"},
		{name: "bare ipv6 without port", target: "::1"},
		{name: "invalid port", target: "127.0.0.1:abc", wantLog: "invalid port in target"},
		{name: "empty brackets", target: "[]", wantLog: "empty host in target"},
		{name: "empty brackets with port", target: "[]:443", wantLog: "empty host in target"},
		{name: "empty host with port", target: ":443", wantLog: "empty host in target"},
	}

	orig := logger
	t.Cleanup(func() { logger = orig })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.needsV6 && port6 == "" {
				t.Skip("IPv6 loopback is not available")
			}

			var buf bytes.Buffer
			logger = slog.New(slog.NewTextHandler(&buf, nil))

			p := &Poller{
				target:     tt.target,
				params:     &conf.Poller{},
				collectors: []collectorPkg.Collector{makeCmPerfCollector("Rest", "", "", nil)},
			}
			_, ok := p.ping()
			logged := buf.String()

			if tt.wantPing {
				assert.True(t, ok)
			}
			if tt.wantLog != "" {
				assert.False(t, ok)
				assert.True(t, strings.Contains(logged, tt.wantLog))
			}
			// A doubly bracketed address or a missing port means the dial address was built incorrectly
			assert.False(t, strings.Contains(logged, "[["))
			assert.False(t, strings.Contains(logged, "missing port"))
		})
	}
}

func TestAppendModelTemplates(t *testing.T) {
	customTemplates := []string{"my_custom.yaml"}
	defaultCopy := []string{"default.yaml", "custom.yaml"}

	input := []conf.Collector{
		{Name: "CiscoRest", Templates: conf.DefaultTemplates},
		{Name: "Rest", Templates: &defaultCopy},
		{Name: "RestPerf", Templates: &customTemplates},
		{Name: "Simple", Templates: nil},
	}

	gotMDS := appendModelTemplates(input, conf.MDS)
	wantMDS := []conf.Collector{
		{Name: "CiscoRest", Templates: &[]string{"default.yaml", "custom.yaml", "mds/default.yaml", "mds/custom.yaml"}},
		{Name: "Rest", Templates: &[]string{"default.yaml", "custom.yaml", "mds/default.yaml", "mds/custom.yaml"}},
		{Name: "RestPerf", Templates: &[]string{"my_custom.yaml"}},
		{Name: "Simple", Templates: nil},
	}
	assert.Equal(t, cmp.Diff(wantMDS, gotMDS), "")

	gotASAr2 := appendModelTemplates(input[:1], conf.ASAr2)
	wantASAr2 := []conf.Collector{
		{Name: "CiscoRest", Templates: &[]string{"default.yaml", "custom.yaml", "asar2/default.yaml", "asar2/custom.yaml"}},
	}
	assert.Equal(t, cmp.Diff(wantASAr2, gotASAr2), "")

	// Must not mutate shared conf.DefaultTemplates or the caller's input slice
	assert.Equal(t, *conf.DefaultTemplates, []string{"default.yaml", "custom.yaml"})
	assert.Equal(t, *input[0].Templates, []string{"default.yaml", "custom.yaml"})
	assert.Equal(t, defaultCopy, []string{"default.yaml", "custom.yaml"})

	// Empty / nil input
	assert.Equal(t, len(appendModelTemplates(nil, conf.MDS)), 0)
}
