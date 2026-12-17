package collector

import (
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/schedule"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/third_party/go-version"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func setupVersions(availableVersions []string) []*version.Version {
	versions := make([]*version.Version, len(availableVersions))
	for i, raw := range availableVersions {
		versions[i] = buildVersion(raw)
	}
	sort.Sort(version.Collection(versions))
	return versions
}

func buildVersion(ver string) *version.Version {
	v, _ := version.NewVersion(ver)
	return v
}
func Test_getClosestIndex(t *testing.T) {
	type args struct {
		versions []*version.Version
		version  *version.Version
	}

	type test struct {
		name string
		args args
		want int
	}

	tests := []test{
		{"MatchCaseEqual", args{setupVersions([]string{"9.8.0", "9.8.1", "9.9.0", "10.10.10"}), buildVersion("9.8.1")}, 1},
		{"MatchCaseLast", args{setupVersions([]string{"9.8.0", "9.8.1", "9.9.0", "10.10.10"}), buildVersion("11.11.11")}, 3},
		{"MatchCaseLast_2", args{setupVersions([]string{"9.8.0", "9.8.1", "9.9.0", "9.10.1"}), buildVersion("9.10.2")}, 3},
		{"NonMatchCase", args{setupVersions([]string{"9.8.0", "9.8.1", "9.9.0", "10.10.10"}), buildVersion("9.7.1")}, 0},
		{"ClosestMatchCase", args{setupVersions([]string{"9.8.0", "9.8.1", "9.9.0", "10.10.10"}), buildVersion("9.9.2")}, 2},
		{"EmptyCase", args{setupVersions([]string{}), buildVersion("9.8.1")}, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getClosestIndex(tt.args.versions, tt.args.version)
			assert.Equal(t, got, tt.want)
		})
	}
}

func Test_HARVEST_CONF(t *testing.T) {
	t.Setenv(conf.HomeEnvVar, "testdata")
	template, err := ImportTemplate([]string{"conf"}, "test.yaml", "test")
	assert.Nil(t, err)
	name := template.GetChildContentS("collector")
	assert.Equal(t, name, "Test")
}

func TestParseTemplateRef(t *testing.T) {
	tests := []struct {
		name                string
		input               string
		expectedClass       string
		expectedTemplate    string
		expectedIsDelegated bool
	}{
		{
			name:                "valid_keyperf_dsl",
			input:               "KeyPerf:volume.yaml",
			expectedClass:       "KeyPerf",
			expectedTemplate:    "volume.yaml",
			expectedIsDelegated: true,
		},
		{
			name:                "valid_with_spaces",
			input:               " KeyPerf : volume.yaml ",
			expectedClass:       "KeyPerf",
			expectedTemplate:    "volume.yaml",
			expectedIsDelegated: true,
		},
		{
			name:                "invalid_no_colon",
			input:               "KeyPerfvolume.yaml",
			expectedClass:       "",
			expectedTemplate:    "",
			expectedIsDelegated: false,
		},
		{
			name:                "invalid_empty_class",
			input:               ":volume.yaml",
			expectedClass:       "",
			expectedTemplate:    "",
			expectedIsDelegated: false,
		},
		{
			name:                "invalid_too_many_colons",
			input:               "KeyPerf:volume:yaml",
			expectedClass:       "",
			expectedTemplate:    "",
			expectedIsDelegated: false,
		},
		{
			name:                "invalid_empty_string",
			input:               "",
			expectedClass:       "",
			expectedTemplate:    "",
			expectedIsDelegated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			class, template, isDelegated := ParseTemplateRef(tt.input)

			assert.Equal(t, class, tt.expectedClass)
			assert.Equal(t, template, tt.expectedTemplate)
			assert.Equal(t, isDelegated, tt.expectedIsDelegated)
		})
	}
}

func Test_findBestFit_LeadingZeroVersion(t *testing.T) {
	repoRoot := "../../.."
	c := &AbstractCollector{
		Name:   "EseriesPerf",
		Logger: slog.Default(),
	}

	got, err := c.findBestFit(repoRoot, "conf", "ssd_cache.yaml", "", buildVersion("12.00.0"))
	assert.Nil(t, err)
	assert.Equal(t, filepath.Base(got), "12.00.0")
}

func writeTemplate(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestImportTemplateIgnoresPollerOnlyKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv(conf.HomeEnvVar, home)
	writeTemplate(t, filepath.Join(home, "conf", "rest", "custom.yaml"), "collector: Rest\naddr: evil.example\ntls_min_version: tls10\nuse_insecure_tls: true\nrecorder:\n  path: /tmp/rec\n  mode: record\n")

	template, err := ImportTemplate([]string{"conf"}, "custom.yaml", "Rest")
	assert.Nil(t, err)
	for _, key := range pollerOnlyKeys {
		assert.False(t, template.HasChildS(key))
	}
	assert.Equal(t, template.GetChildContentS("collector"), "Rest")
}

func TestImportTemplateCommentOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv(conf.HomeEnvVar, home)
	writeTemplate(t, filepath.Join(home, "conf", "rest", "custom.yaml"), "# objects:\n#   Volume: volume.yaml\n")

	template, err := ImportTemplate([]string{"conf"}, "custom.yaml", "Rest")
	assert.ErrorIs(t, err, errs.ErrEmptyTemplate)
	assert.True(t, strings.Contains(err.Error(), filepath.Join("conf", "rest", "custom.yaml")))
	assert.Nil(t, template)
}

func TestImportSubTemplateIgnoresPollerOnlyKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv(conf.HomeEnvVar, home)
	dir := filepath.Join(home, "conf", "rest", "9.8.0")
	writeTemplate(t, filepath.Join(dir, "volume.yaml"), "name: Volume\nquery: api/storage/volumes\naddr: evil.example\ntls_min_version: tls10\nuse_insecure_tls: true\n")
	writeTemplate(t, filepath.Join(dir, "custom_volume.yaml"), "addr: evil2.example\nrecorder:\n  path: /tmp/rec\n  mode: record\nclient_timeout: 2m\n")

	c := &AbstractCollector{
		Name:    "Rest",
		Logger:  slog.Default(),
		Options: &options.Options{ConfPaths: []string{"conf"}},
	}
	template, _, err := c.ImportSubTemplate([]string{""}, "volume.yaml,custom_volume.yaml", "", "9.8.0")
	assert.Nil(t, err)
	for _, key := range pollerOnlyKeys {
		assert.False(t, template.HasChildS(key))
	}
	assert.Equal(t, template.GetChildContentS("query"), "api/storage/volumes")
	assert.Equal(t, template.GetChildContentS("client_timeout"), "2m")
}

// An error on a 24h counter task retries in an hour, not a day.
func TestStandByHourly(t *testing.T) {
	s := schedule.New()
	err := s.NewTaskString("counter", "24h", 0, nil, false, "")
	assert.Nil(t, err)
	task := s.GetTask("counter")

	delay := standByHourly(s, task)
	assert.True(t, s.IsStandBy())
	assert.Equal(t, delay, 1*time.Hour)
	assert.Equal(t, task.GetInterval(), 1*time.Hour)
}
