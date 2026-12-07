package version

import (
	"cmp"
	"errors"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	versionCommand = "show version"
	bannerCommand  = "show banner motd"
	versionQuery   = versionCommand + " ; " + bannerCommand

	chassis     = "Nexus9000 C9336C-FX2 Chassis"
	versionOK   = `{"input":"show version","code":"200","msg":"Success","body":{"host_name":"n9k-sw1","chassis_id":"` + chassis + `","nxos_ver_str":"10.3(4a)","bios_ver_str":"05.47","kern_uptm_days":1,"kern_uptm_hrs":2,"kern_uptm_mins":3,"kern_uptm_secs":4}}`
	versionFail = `{"input":"show version","code":"400","msg":"CLI execution error","clierror":"% Permission denied\n"}`
	bannerOK    = `{"input":"show banner motd","code":"200","msg":"Success","body":{"banner_msg":{"b_msg":"* Filename : NX9336C-FX2-RCF-1.13.txt\n* Version  : v1.13\n"}}}`
	bannerFail  = `{"input":"show banner motd","code":"400","msg":"CLI execution error","clierror":"% Invalid command at '^' marker.\n"}`

	// uptime of versionOK: 1d 2h 3m 4s
	wantUptime = 24*60*60 + 2*60*60 + 3*60 + 4
)

// fakeSwitch answers show version and show banner motd. Its settings are atomics because the test
// server handles requests on its own goroutines.
type fakeSwitch struct {
	t *testing.T

	version      atomic.Value // string: the output of show version, e.g. versionOK, or an HTML page
	banner       atomic.Value // string: the output of show banner motd
	bannerStatus atomic.Int32 // HTTP status of the banner reply; 0 means 200

	inputs atomic.Value // []string: the commands received, in order
}

func newFakeSwitch(t *testing.T, version, banner string) (*fakeSwitch, *httptest.Server) {
	t.Helper()
	s := &fakeSwitch{t: t}
	s.version.Store(version)
	s.banner.Store(banner)
	s.inputs.Store([]string{})
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *fakeSwitch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	assert.Nil(s.t, err)

	input := gjson.GetBytes(body, "ins_api.input").String()
	s.inputs.Store(append(s.inputs.Load().([]string), input))

	var raw string
	switch input {
	case versionCommand:
		raw = s.version.Load().(string)
	case bannerCommand:
		if status := s.bannerStatus.Load(); status != 0 {
			w.WriteHeader(int(status))
		}
		raw = s.banner.Load().(string)
	default:
		s.t.Errorf("unexpected command %q", input)
		return
	}

	if !strings.HasPrefix(raw, "<") && !strings.HasPrefix(raw, `{"ins_api"`) {
		raw = `{"ins_api":{"outputs":{"output":` + raw + `}}}`
	}
	_, _ = w.Write([]byte(raw))
}

func newTestVersion(t *testing.T, srv *httptest.Server, query string) *Version {
	t.Helper()

	addr := strings.TrimPrefix(srv.URL, "https://")
	parentParams := node.NewS("CiscoRest")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("username", "ro")
	parentParams.NewChildS("password", "pw")
	parentParams.NewChildS("use_insecure_tls", "true")
	parentParams.NewChildS("object", "cisco_switch")
	parentParams.NewChildS("query", query)

	creds := auth.NewCredentials(&conf.Poller{
		Addr:           addr,
		Username:       "ro",
		Password:       "pw",
		UseInsecureTLS: new(true),
	}, slog.New(slog.DiscardHandler))

	abc := plugin.New("CiscoRest", &options.Options{Poller: "n9k-test", IsTest: true},
		node.NewS("Version"), parentParams, "cisco_switch", creds)

	v, ok := New(abc).(*Version)
	assert.True(t, ok)
	assert.Nil(t, v.Init(conf.Remote{Model: conf.NXOS, Version: "10.3.4", Name: "n9k-sw1", Serial: chassis}))
	v.SLogger = slog.New(slog.DiscardHandler)
	return v
}

func newDataMap() map[string]*matrix.Matrix {
	return map[string]*matrix.Matrix{
		"cisco_switch": matrix.New("CiscoRest", "cisco_switch", "cisco_switch"),
	}
}

func TestRun_Version(t *testing.T) {
	const signIn = `<html><body>Please sign in</body></html>`
	both := []string{versionCommand, bannerCommand}

	tests := []struct {
		name         string
		query        string
		version      string // the output of show version, a full ins_api envelope, or an HTML page
		banner       string
		bannerStatus int32
		wantErr      bool
		wantRejected bool
		wantInvalid  bool
		wantRCF      bool
		wantInputs   []string
	}{
		{name: "both succeed", version: versionOK, banner: bannerOK, wantRCF: true, wantInputs: both},
		// The banner only supplies the RCF labels: the version is exported without them
		{name: "banner rejected with HTTP 200", version: versionOK, banner: bannerFail, wantInputs: both},
		{name: "banner rejected with HTTP 500", version: versionOK, banner: bannerFail,
			bannerStatus: http.StatusInternalServerError, wantInputs: both},
		{name: "banner invalid response", version: versionOK, banner: signIn, wantInputs: both},
		// A failed show version fails the poll, and the banner is not requested
		{name: "show version rejected", version: versionFail, banner: bannerOK, wantErr: true, wantRejected: true,
			wantInputs: []string{versionCommand}},
		{name: "show version session error",
			version:    `{"ins_api":{"outputs":{"output":{"code":"429","msg":"Max sessions reached."}}}}`,
			banner:     bannerOK,
			wantErr:    true,
			wantInputs: []string{versionCommand}},
		{name: "show version invalid response", version: signIn, banner: bannerOK, wantErr: true, wantInvalid: true,
			wantInputs: []string{versionCommand}},
		{name: "single-command query", query: versionCommand, version: versionOK, wantInputs: []string{versionCommand}},
		{name: "too many commands", query: versionQuery + " ; show clock", version: versionOK, banner: bannerOK, wantErr: true,
			wantInputs: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, srv := newFakeSwitch(t, tt.version, tt.banner)
			fake.bannerStatus.Store(tt.bannerStatus)
			v := newTestVersion(t, srv, cmp.Or(tt.query, versionQuery))

			matrices, metadata, err := v.Run(newDataMap())
			assert.Equal(t, fake.inputs.Load().([]string), tt.wantInputs)

			if tt.wantErr {
				assert.NotNil(t, err)
				assert.Equal(t, len(matrices), 0)
				assert.Equal(t, rest.IsCommandRejected(err), tt.wantRejected)
				assert.Equal(t, errors.Is(err, rest.ErrInvalidResponse), tt.wantInvalid)
				if len(tt.wantInputs) > 0 {
					// The failed request is counted
					assert.NotNil(t, metadata)
					assert.Equal(t, metadata.NumCalls.Load(), uint64(len(tt.wantInputs)))
				}
				return
			}

			if err != nil || len(matrices) != 1 {
				t.Fatalf("got %d matrices and error %v, want 1 matrix", len(matrices), err)
			}
			// Every request is counted, including a failed banner
			assert.Equal(t, metadata.NumCalls.Load(), uint64(len(tt.wantInputs)))
			assert.True(t, metadata.BytesRx.Load() > 0)
			instance := matrices[0].GetInstance(chassis)
			if instance == nil {
				t.Fatalf("no instance for %q", chassis)
			}
			assert.Equal(t, instance.GetLabel("hostname"), "n9k-sw1")
			assert.Equal(t, instance.GetLabel("osVersion"), "10.3(4a)")
			uptimeValue, ok := matrices[0].GetMetric(uptime).GetValueFloat64(instance)
			assert.True(t, ok)
			assert.Equal(t, uptimeValue, float64(wantUptime))

			wantFilename, wantRCFVersion := "", ""
			if tt.wantRCF {
				wantFilename, wantRCFVersion = "NX9336C-FX2-RCF-1.13.txt", "v1.13"
			}
			assert.Equal(t, instance.GetLabel("rcf_filename"), wantFilename)
			assert.Equal(t, instance.GetLabel("rcf_version"), wantRCFVersion)
		})
	}
}
