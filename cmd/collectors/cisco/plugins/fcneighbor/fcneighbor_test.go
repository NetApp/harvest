package fcneighbor

import (
	"bytes"
	"github.com/google/go-cmp/cmp"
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
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func readTestdata(t *testing.T, name string) gjson.Result {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	assert.Nil(t, err)
	return gjson.ParseBytes(data)
}

func TestNewModels(t *testing.T) {
	flogi := readTestdata(t, "MDS-9148V_9.4.5-show_flogi_database.json")
	fcns := readTestdata(t, "MDS-9148V_9.4.5-show_fcns_database_detail.json")

	want := []Model{
		{
			LocalPort: "fc1/1", VSAN: "10", FCID: "0x410000",
			RemotePortWWN: "10:00:70:b7:de:ad:00:01", RemoteNodeWWN: "20:00:70:b7:de:ad:00:01",
			RemoteAlias: "host-vm001-HBA1", RemotePortType: "N",
			RemotePortName: "Emulex PPN-10:00:70:b7:de:ad:00:01",
			RemoteNodeName: "Emulex LPe36002-M64 FV14.4.393.25 DV900.14.4.390.22 HN:host-vm001.example.com OS:VMware ESXi 9.0.2",
			RemoteFC4Types: []string{"NVMe", "scsi-fcp"}, RemoteRole: "initiator",
		},
		{
			// The ONTAP physical target port: FCNS names the node and port but lists no FC-4 types
			LocalPort: "fc1/4", VSAN: "10", FCID: "0x4100a0",
			RemotePortWWN: "50:0a:09:81:de:ad:00:08", RemoteNodeWWN: "50:0a:09:80:de:ad:00:08",
			RemoteVendor: "NetApp", RemotePortType: "N",
			RemotePortName: "NetApp FC Target Adapter (2800) cluster1-01:6a",
			RemoteNodeName: "NetApp AFF-A70 (cluster1-01/cluster1-02)",
		},
		{
			// An ONTAP FC LIF logged in with NPIV on the same switch port: FCNS names the SVM and LIF
			// and carries "NetApp" in permanent_vendor while vendor is null.
			// Its single FC-4 row is an object, not an array.
			LocalPort: "fc1/4", VSAN: "10", FCID: "0x4100a1",
			RemotePortWWN: "20:00:d0:39:de:ad:00:09", RemoteNodeWWN: "20:02:d0:39:de:ad:00:09",
			RemoteAlias: "n1_FCP0", RemoteVendor: "NetApp", RemotePortType: "N",
			RemotePortName: "NetApp FC Target Port (2800) svm1_fc:n1_FCP0",
			RemoteNodeName: "NetApp Vserver svm1_fc",
			RemoteFC4Types: []string{"scsi-fcp"}, RemoteRole: "target",
		},
	}

	got := NewModels(flogi, fcns)
	assert.Equal(t, len(got), 6)

	for i, w := range want {
		t.Run(w.LocalPort+"-"+w.RemotePortWWN, func(t *testing.T) {
			assert.Equal(t, cmp.Diff(w, got[i]), "")
		})
	}

	// NVMe LIF: "target,disc" is a comma-separated feature list and permanent_vendor is "NetApp"
	nvme := got[5]
	assert.Equal(t, nvme.RemoteVendor, "NetApp")
	assert.Equal(t, nvme.RemotePortName, "NetApp FC Target Port (LPe35000) svm2_nvme:lif_svm2_nvme_56")
	assert.Equal(t, nvme.RemoteFC4Types, []string{"NVMe", "fc-av"})
	assert.Equal(t, nvme.RemoteRole, "target")
}

func TestNewModels_NoNameServerEntry(t *testing.T) {
	// A login with no FCNS entry keeps its FLOGI details
	flogi := gjson.Parse(`{"TABLE_flogi_entry": {"ROW_flogi_entry": {"interface": "fc1/9", "vsan": 20, "fcid": "0x010000",
		"port_name": "10:00:00:00:de:ad:00:01", "node_name": "20:00:00:00:de:ad:00:01"}}}`)

	got := NewModels(flogi, gjson.Result{})
	want := []Model{{
		LocalPort: "fc1/9", VSAN: "20", FCID: "0x010000",
		RemotePortWWN: "10:00:00:00:de:ad:00:01", RemoteNodeWWN: "20:00:00:00:de:ad:00:01",
	}}
	assert.Equal(t, cmp.Diff(want, got), "")
}

func TestNewModels_FCNSAliasFallbackAndDualRole(t *testing.T) {
	flogi := gjson.Parse(`{"TABLE_flogi_entry": {"ROW_flogi_entry": {
		"interface": "fc1/2", "vsan": "10", "fcid": "0x410020",
		"port_name": "10:00:00:00:de:ad:00:02", "node_name": "20:00:00:00:de:ad:00:02"
	}}}`)
	fcns := gjson.Parse(`{"TABLE_fcns_vsan": {"ROW_fcns_vsan": {
		"vsan_id": "10",
		"TABLE_fcns_database": {"ROW_fcns_database": {
			"pwwn": "10:00:00:00:de:ad:00:02",
			"vendor": "QLogic",
			"port_type": "N",
			"device_alias": "dual-role-port",
			"symbolic_port_name": "QLE2772 port 1",
			"symbolic_node_name": "host-02",
			"TABLE_fc4_types_fc4_features": {"ROW_fc4_types_fc4_features": [
				{"fc4_types": "scsi-fcp", "fc4_features": "init, target"},
				{"fc4_types": "scsi-fcp", "fc4_features": "init"}
			]}
		}}
	}}}`)

	got := NewModels(flogi, fcns)
	want := []Model{{
		LocalPort:      "fc1/2",
		VSAN:           "10",
		FCID:           "0x410020",
		RemotePortWWN:  "10:00:00:00:de:ad:00:02",
		RemoteNodeWWN:  "20:00:00:00:de:ad:00:02",
		RemoteAlias:    "dual-role-port",
		RemoteVendor:   "QLogic",
		RemotePortType: "N",
		RemotePortName: "QLE2772 port 1",
		RemoteNodeName: "host-02",
		RemoteFC4Types: []string{"scsi-fcp"},
		RemoteRole:     "initiator,target",
	}}
	assert.Equal(t, cmp.Diff(want, got), "")
}

func TestParseNeighbors(t *testing.T) {
	flogi := readTestdata(t, "MDS-9148V_9.4.5-show_flogi_database.json")
	fcns := readTestdata(t, "MDS-9148V_9.4.5-show_fcns_database_detail.json")

	client := &rest.Client{}
	assert.Nil(t, client.Init(1, conf.Remote{
		Model:   conf.MDS,
		Version: "9.4.5",
		Name:    "mds-sw1",
		Serial:  "MDS 9148V 48X64G FC (1 RU) Chassis",
	}))

	f := &FCNeighbor{
		AbstractPlugin: &plugin.AbstractPlugin{SLogger: slog.Default()},
		client:         client,
	}
	mat := matrix.New("cisco_fc_neighbor", "cisco_fc_neighbor", "cisco_fc_neighbor")
	assert.Nil(t, mat.NewMetricsFloat64(labels))

	f.parseNeighbors(NewModels(flogi, fcns), mat)
	assert.Equal(t, len(mat.GetInstances()), 6)

	inst := mat.GetInstance("fc1/1-10-10:00:70:b7:de:ad:00:01")
	assert.NotNil(t, inst)
	assert.Equal(t, inst.GetLabel("local_platform"), "MDS 9148V 48X64G FC (1 RU) Chassis")
	assert.Equal(t, inst.GetLabel("local_port"), "fc1/1")
	assert.Equal(t, inst.GetLabel("vsan"), "10")
	assert.Equal(t, inst.GetLabel("fcid"), "0x410000")
	assert.Equal(t, inst.GetLabel("remote_port_wwn"), "10:00:70:b7:de:ad:00:01")
	assert.Equal(t, inst.GetLabel("remote_node_wwn"), "20:00:70:b7:de:ad:00:01")
	assert.Equal(t, inst.GetLabel("remote_alias"), "host-vm001-HBA1")
	assert.Equal(t, inst.GetLabel("remote_vendor"), "")
	assert.Equal(t, inst.GetLabel("remote_port_type"), "N")
	assert.Equal(t, inst.GetLabel("remote_port_name"), "Emulex PPN-10:00:70:b7:de:ad:00:01")
	assert.Equal(t, inst.GetLabel("remote_node_name"), "Emulex LPe36002-M64 FV14.4.393.25 DV900.14.4.390.22 HN:host-vm001.example.com OS:VMware ESXi 9.0.2")
	assert.Equal(t, inst.GetLabel("remote_fc4_types"), "NVMe,scsi-fcp")
	assert.Equal(t, inst.GetLabel("remote_role"), "initiator")

	val, ok := mat.MustGetMetric(labels).GetValueFloat64(inst)
	assert.True(t, ok)
	assert.Equal(t, val, 1.0)
}

func TestParseNameServer_KeepsOnlyLogins(t *testing.T) {
	flogi := readTestdata(t, "MDS-9148V_9.4.5-show_flogi_database.json")
	fcns := readTestdata(t, "MDS-9148V_9.4.5-show_fcns_database_detail.json")

	logins := newLogins(flogi)
	nameServer := parseNameServer(fcns, logins[:2])

	// Only the logins asked for are cached, not every device FCNS lists
	assert.Equal(t, len(nameServer), 2)
	for _, m := range logins[:2] {
		assert.True(t, nameServer[m.key()].found)
	}
	_, ok := nameServer[logins[2].key()]
	assert.False(t, ok)
}

func TestRun_NonMDS(t *testing.T) {
	client := &rest.Client{}
	assert.Nil(t, client.Init(1, conf.Remote{
		Model:   conf.NXOS,
		Version: "10.3.4",
		Name:    "n9k-sw1",
		Serial:  "Nexus9000 C9336C-FX2 Chassis",
	}))

	f := &FCNeighbor{
		AbstractPlugin: &plugin.AbstractPlugin{SLogger: slog.Default()},
		client:         client,
	}

	matrices, metadata, err := f.Run(nil)
	assert.Nil(t, err)
	assert.Nil(t, metadata)
	assert.Equal(t, len(matrices), 0)
}

// fakeMDS answers the NX-API commands FCNeighbor sends. Its settings are atomics because the
// test server handles requests on its own goroutines.
type fakeMDS struct {
	t *testing.T

	flogiBody atomic.Value // string: the body of show flogi database
	flogiRaw  atomic.Value // string: when not empty, the whole HTTP 200 response to show flogi database
	fcnsBody  atomic.Value // string: the body of show fcns database detail

	rejectFLOGI       atomic.Bool  // reject show flogi database with code 400, as NPV mode does
	rejectFLOGIStatus atomic.Int32 // HTTP status of that rejection; 0 means 200
	npv               atomic.Bool  // show feature lists npv as enabled
	failFCNS          atomic.Bool  // fail show fcns database detail with code 500
	failFeature       atomic.Bool  // fail show feature with HTTP 500 and no NX-API body

	requests  atomic.Int32
	fcnsCalls atomic.Int32
}

func newFakeMDS(t *testing.T, flogi, fcns string) (*fakeMDS, *httptest.Server) {
	t.Helper()
	m := &fakeMDS{t: t}
	m.flogiBody.Store(flogi)
	m.flogiRaw.Store("")
	m.fcnsBody.Store(fcns)
	srv := httptest.NewTLSServer(m)
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *fakeMDS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	body, err := io.ReadAll(r.Body)
	assert.Nil(m.t, err)

	w.Header().Set("Content-Type", "application/json")
	switch input := gjson.GetBytes(body, "ins_api.input").String(); input {
	case "show flogi database":
		if m.rejectFLOGI.Load() {
			if status := m.rejectFLOGIStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
			}
			_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"400",
				"msg":"CLI execution error","clierror":"Syntax error while parsing 'show flogi database'\n"}}}}`))
			return
		}
		if raw := m.flogiRaw.Load().(string); raw != "" {
			_, _ = w.Write([]byte(raw))
			return
		}
		_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"200","msg":"Success","body":` +
			m.flogiBody.Load().(string) + `}}}}`))
	case nameServerCommand:
		m.fcnsCalls.Add(1)
		if m.failFCNS.Load() {
			_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show fcns database detail","code":"500","msg":"Internal error"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{"input":"show fcns database detail","code":"200","msg":"Success","body":` +
			m.fcnsBody.Load().(string) + `}}}}`))
	case "show feature":
		if m.failFeature.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<html>oops</html>`))
			return
		}
		status := "disabled"
		if m.npv.Load() {
			status = "enabled"
		}
		_, _ = w.Write([]byte(`{"ins_api":{"outputs":{"output":{
			"input":"show feature","code":"200","msg":"Success",
			"body":{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
				{"cfcFeatureCtrlName2":"nxapi","cfcFeatureCtrlOpStatus2":"enabled"},
				{"cfcFeatureCtrlName2":"npv","cfcFeatureCtrlOpStatus2":"` + status + `"}
			]}}
		}}}}`))
	default:
		m.t.Errorf("unexpected command %q", input)
	}
}

// newTestFCNeighbor returns an FCNeighbor that polls srv. schedule is the plugin's FCNS refresh
// schedule, e.g. "9m"; empty uses the default. The data poll is the default 3m.
func newTestFCNeighbor(t *testing.T, srv *httptest.Server, schedule string) *FCNeighbor {
	t.Helper()

	addr := strings.TrimPrefix(srv.URL, "https://")
	parentParams := node.NewS("CiscoRest")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("username", "ro")
	parentParams.NewChildS("password", "pw")
	parentParams.NewChildS("use_insecure_tls", "true")
	parentParams.NewChildS("object", "cisco_fc_neighbor")
	parentParams.NewChildS("query", "show flogi database")

	params := node.NewS("FCNeighbor")
	if schedule != "" {
		params.NewChildS("schedule", "").NewChildS("data", schedule)
	}

	creds := auth.NewCredentials(&conf.Poller{
		Addr:           addr,
		Username:       "ro",
		Password:       "pw",
		UseInsecureTLS: new(true),
	}, slog.New(slog.DiscardHandler))

	abc := plugin.New(
		"CiscoRest",
		&options.Options{Poller: "mds-test", IsTest: true},
		params,
		parentParams,
		"cisco_fc_neighbor",
		creds,
	)

	f, ok := New(abc).(*FCNeighbor)
	assert.True(t, ok)
	assert.Nil(t, f.Init(conf.Remote{
		Model:   conf.MDS,
		Version: "9.4.5",
		Name:    "mds-sw1",
		Serial:  "MDS 9148V 48X64G FC (1 RU) Chassis",
	}))
	f.SLogger = slog.New(slog.DiscardHandler)
	return f
}

func newDataMap() map[string]*matrix.Matrix {
	parentMat := matrix.New("CiscoRest", "cisco_fc_neighbor", "cisco_fc_neighbor")
	parentMat.SetGlobalLabel("switch", "mds-sw1")
	return map[string]*matrix.Matrix{"cisco_fc_neighbor": parentMat}
}

func TestRun_NPVModeSkipsAndRecovers(t *testing.T) {
	flogiData, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show_flogi_database.json")
	assert.Nil(t, err)
	fcnsData, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show_fcns_database_detail.json")
	assert.Nil(t, err)

	mds, srv := newFakeMDS(t, string(flogiData), string(fcnsData))
	mds.rejectFLOGI.Store(true)
	mds.npv.Store(true)

	f := newTestFCNeighbor(t, srv, "")
	clock := useFakeClock(f)
	dataMap := newDataMap()

	// First poll in NPV mode: detects NPV via show feature and skips without error. It returns an
	// empty matrix, so the exporter stops serving neighbors from before the switch entered NPV mode.
	matrices, metadata, runErr := f.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 0)
	assert.NotNil(t, metadata)
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.Equal(t, mds.requests.Load(), int32(2))

	// Subsequent poll inside the 1-hour backoff makes zero network calls and returns no error.
	clock.advance(3 * time.Minute)
	matrices, metadata, runErr = f.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Nil(t, metadata)
	assert.Equal(t, len(matrices), 0)
	assert.Equal(t, mds.requests.Load(), int32(2))

	// After the backoff window elapses and the switch is in fabric-switch mode, collection resumes
	// with FLOGI and the first FCNS refresh.
	mds.rejectFLOGI.Store(false)
	mds.npv.Store(false)
	clock.advance(npvRetryInterval)
	matrices, metadata, runErr = f.Run(dataMap)
	assert.Nil(t, runErr)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 6)
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.Equal(t, mds.requests.Load(), int32(4))
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))
}

func TestRun_FLOGIRejectedInNPVMode(t *testing.T) {
	// NX-API reports the rejected command with HTTP 200 or with HTTP 500; both must back off
	for _, status := range []int32{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(int(status)), func(t *testing.T) {
			mds, srv := newFakeMDS(t, `{}`, `{}`)
			mds.rejectFLOGI.Store(true)
			mds.rejectFLOGIStatus.Store(status)
			mds.npv.Store(true)

			f := newTestFCNeighbor(t, srv, "")
			matrices, metadata, err := f.Run(newDataMap())
			assert.Nil(t, err)
			assert.Equal(t, len(matrices), 1)
			assert.Equal(t, len(matrices[0].GetInstances()), 0)
			assert.NotNil(t, metadata)
			assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
			assert.True(t, f.skipUntil.After(time.Now()))
			assert.Equal(t, mds.fcnsCalls.Load(), int32(0))
		})
	}
}

func TestRun_FLOGIRejectedWhenNotNPVReturnsError(t *testing.T) {
	mds, srv := newFakeMDS(t, `{}`, `{}`)
	mds.rejectFLOGI.Store(true)

	f := newTestFCNeighbor(t, srv, "")
	matrices, metadata, err := f.Run(newDataMap())
	assert.NotNil(t, err)
	assert.Equal(t, len(matrices), 0)
	assert.NotNil(t, metadata)
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.True(t, f.skipUntil.IsZero())
}

const (
	wwnHost   = "10:00:00:00:de:ad:00:01"
	wwnTarget = "50:0a:09:81:de:ad:00:02"
	wwnNoFCNS = "10:00:00:00:de:ad:00:03"

	loginHost   = `{"interface":"fc1/1","vsan":10,"fcid":"0x410000","port_name":"` + wwnHost + `","node_name":"20:00:00:00:de:ad:00:01"}`
	loginTarget = `{"interface":"fc1/4","vsan":10,"fcid":"0x4100a0","port_name":"` + wwnTarget + `","node_name":"50:0a:09:80:de:ad:00:02"}`
	loginNoFCNS = `{"interface":"fc1/9","vsan":10,"fcid":"0x410100","port_name":"` + wwnNoFCNS + `","node_name":"20:00:00:00:de:ad:00:03"}`

	smallFCNS = `{"TABLE_fcns_vsan":{"ROW_fcns_vsan":[
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"` + wwnHost + `","vendor":"Emulex","port_type":"N"}}},
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"` + wwnTarget + `","vendor":"NetApp","port_type":"N"}}},
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"10:00:00:00:de:ad:00:99","vendor":"QLogic","port_type":"N"}}}
	]}}`
)

func flogiWith(logins ...string) string {
	return `{"TABLE_flogi_entry":{"ROW_flogi_entry":[` + strings.Join(logins, ",") + `]}}`
}

func vendorOf(t *testing.T, mat *matrix.Matrix, port, pwwn string) string {
	t.Helper()
	inst := mat.GetInstance(port + "-10-" + pwwn)
	assert.NotNil(t, inst)
	return inst.GetLabel("remote_vendor")
}

// fakeClock drives FCNeighbor's clock so tests control how much time passes between polls.
type fakeClock struct{ now time.Time }

func useFakeClock(f *FCNeighbor) *fakeClock {
	c := &fakeClock{now: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)}
	f.now = func() time.Time { return c.now }
	return c
}

func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func TestRun_NameServerRefreshedOnSchedule(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), smallFCNS)

	// A 9m FCNS schedule with the default 3m data poll refreshes FCNS every third poll
	f := newTestFCNeighbor(t, srv, "9m")
	assert.Equal(t, f.refreshInterval, 9*time.Minute)
	clock := useFakeClock(f)
	dataMap := newDataMap()

	wantFCNSCalls := []int32{1, 1, 1, 2, 2, 2, 3}
	for poll, want := range wantFCNSCalls {
		if poll > 0 {
			// Polls drift a little; one that lands just before the 9m mark still refreshes
			clock.advance(3*time.Minute - time.Second)
		}
		matrices, metadata, err := f.Run(dataMap)
		assert.Nil(t, err)
		assert.Equal(t, mds.fcnsCalls.Load(), want)

		// Polls that use the cache make only the FLOGI call but still carry the FCNS details
		wantCalls := uint64(1)
		if poll%3 == 0 {
			wantCalls = 2
		}
		assert.Equal(t, metadata.NumCalls.Load(), wantCalls)
		assert.Equal(t, len(matrices[0].GetInstances()), 2)
		assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")
		assert.Equal(t, vendorOf(t, matrices[0], "fc1/4", wwnTarget), "NetApp")
	}
}

func TestRun_NameServerExpiresAfterNPVBackoff(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost), smallFCNS)
	f := newTestFCNeighbor(t, srv, "") // default 30m schedule
	clock := useFakeClock(f)
	dataMap := newDataMap()

	_, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))

	// Two polls later the switch enters NPV mode: the plugin backs off for an hour
	clock.advance(6 * time.Minute)
	mds.rejectFLOGI.Store(true)
	mds.npv.Store(true)
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)

	// It leaves NPV mode with the same logins. The cache is over an hour old, so the first poll
	// after the back-off refreshes FCNS instead of using it for another 30 minutes.
	mds.rejectFLOGI.Store(false)
	mds.npv.Store(false)
	clock.advance(npvRetryInterval)
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
}

func TestRun_NameServerExpiresAfterFailedPolls(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost), smallFCNS)
	f := newTestFCNeighbor(t, srv, "")
	clock := useFakeClock(f)
	dataMap := newDataMap()

	_, _, err := f.Run(dataMap)
	assert.Nil(t, err)

	// FLOGI fails for 40 minutes (rejected, and the switch is not in NPV mode)
	mds.rejectFLOGI.Store(true)
	for range 13 {
		clock.advance(3 * time.Minute)
		_, _, err = f.Run(dataMap)
		assert.NotNil(t, err)
	}
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))

	// FLOGI recovers with the same logins: 42 minutes have passed, so the cache has expired
	mds.rejectFLOGI.Store(false)
	clock.advance(3 * time.Minute)
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))

	// The next poll uses the fresh cache
	clock.advance(3 * time.Minute)
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
}

func TestRun_NewLoginRefreshesNameServer(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost), smallFCNS)
	f := newTestFCNeighbor(t, srv, "")
	clock := useFakeClock(f)
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))
	assert.Equal(t, len(matrices[0].GetInstances()), 1)

	// A device logs in before the next scheduled refresh: FCNS is refreshed now, not in 30 minutes
	mds.flogiBody.Store(flogiWith(loginHost, loginTarget))
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/4", wwnTarget), "NetApp")

	// The same logins again: the cache is used
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))

	// A login FCNS does not list forces a refresh, and is retried on every poll for missingRetryWindow
	// in case it has not registered yet
	mds.flogiBody.Store(flogiWith(loginHost, loginTarget, loginNoFCNS))
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(3))
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/9", wwnNoFCNS), "")

	for range 3 { // 3m, 6m, 9m after it logged in
		clock.advance(3 * time.Minute)
		_, _, err = f.Run(dataMap)
		assert.Nil(t, err)
	}
	assert.Equal(t, mds.fcnsCalls.Load(), int32(6))

	// After the window, a device that never registers is cached as absent instead of causing a
	// fabric-wide query every poll
	for range 3 {
		clock.advance(3 * time.Minute)
		_, _, err = f.Run(dataMap)
		assert.Nil(t, err)
	}
	assert.Equal(t, mds.fcnsCalls.Load(), int32(6))

	// A logged-out device leaves the export at once, without waiting for an FCNS refresh
	mds.flogiBody.Store(flogiWith(loginHost))
	clock.advance(3 * time.Minute)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices[0].GetInstances()), 1)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(6))
}

func TestRun_LateFCNSRegistrationIsPickedUpNextPoll(t *testing.T) {
	// The host logs in a moment before it registers with the name server
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), `{"TABLE_fcns_vsan":{"ROW_fcns_vsan":[
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"`+wwnTarget+`","vendor":"NetApp","port_type":"N"}}}
	]}}`)
	f := newTestFCNeighbor(t, srv, "") // default 30m schedule
	clock := useFakeClock(f)
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "")

	// By the next poll it has registered: its vendor, names, and role are picked up now,
	// not at the 30-minute refresh
	mds.fcnsBody.Store(fcnsWithHost("host-a port 1", "init"))
	clock.advance(3 * time.Minute)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")
	portName, role := hostLabels(t, matrices[0], "0x410000")
	assert.Equal(t, portName, "host-a port 1")
	assert.Equal(t, role, "initiator")

	// Once every login is found, the cache is used again
	clock.advance(3 * time.Minute)
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
}

func TestRun_NPVTransitionClearsNeighbors(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), smallFCNS)
	f := newTestFCNeighbor(t, srv, "")
	clock := useFakeClock(f)
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices[0].GetInstances()), 2)

	// The switch enters NPV mode: the poll that confirms it returns the same matrix, now empty,
	// so the exporter's cached neighbors are replaced instead of served until they expire
	mds.rejectFLOGI.Store(true)
	mds.npv.Store(true)
	clock.advance(3 * time.Minute)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, matrices[0], f.matrix)
	assert.Equal(t, len(matrices[0].GetInstances()), 0)

	// During the back-off no request is made and nothing new is returned
	clock.advance(3 * time.Minute)
	matrices, metadata, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Nil(t, metadata)
	assert.Equal(t, len(matrices), 0)
}

func TestRun_NameServerFailureAtStartupExportsLogins(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), smallFCNS)
	mds.failFCNS.Store(true)

	f := newTestFCNeighbor(t, srv, "") // default 30m schedule
	var logs bytes.Buffer
	f.SLogger = slog.New(slog.NewTextHandler(&logs, nil))
	dataMap := newDataMap()

	// FCNS only enriches the logins: FLOGI succeeded, so the logins are exported without their
	// vendor and names, and the FCNS failure is logged on its own instead of failing the poll
	matrices, metadata, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 2)
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "")
	inst := matrices[0].GetInstance("fc1/4-10-" + wwnTarget)
	assert.Equal(t, inst.GetLabel("remote_node_wwn"), "50:0a:09:80:de:ad:00:02")
	assert.Equal(t, inst.GetLabel("fcid"), "0x4100a0")
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2)) // FLOGI and the failed FCNS request
	assert.Nil(t, f.nameServer)
	assert.True(t, strings.Contains(logs.String(), "Failed to fetch the fabric name server"))
	assert.True(t, strings.Contains(logs.String(), nameServerCommand))

	// The refresh is retried on the next poll, not after the 30m schedule
	mds.failFCNS.Store(false)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/4", wwnTarget), "NetApp")
}

func TestRun_NameServerFailureUsesCachedDetails(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost), smallFCNS)

	// A 3m FCNS schedule refreshes on every poll
	f := newTestFCNeighbor(t, srv, "3m")
	clock := useFakeClock(f)
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")

	// Once details are cached, a failed refresh keeps exporting them and retries on the next poll
	mds.failFCNS.Store(true)
	for range 2 {
		clock.advance(3 * time.Minute)
		matrices, _, err = f.Run(dataMap)
		assert.Nil(t, err)
		assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")
	}
	assert.Equal(t, mds.fcnsCalls.Load(), int32(3))
}

func TestRun_RepeatedNameServerFailuresBackOff(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost), smallFCNS)
	mds.failFCNS.Store(true)

	f := newTestFCNeighbor(t, srv, "") // default 30m schedule, 3m data poll
	clock := useFakeClock(f)
	dataMap := newDataMap()

	// The first failure is retried on the next poll. After that the wait doubles from 6m and is
	// capped at the 30m schedule, so a failing name server is not queried on every poll.
	wantCalls := map[time.Duration]bool{
		0:                true,
		3 * time.Minute:  true, // retry after one failure
		9 * time.Minute:  true, // 6m after the second failure
		21 * time.Minute: true, // 12m after the third
		45 * time.Minute: true, // 24m after the fourth
		75 * time.Minute: true, // capped at the 30m schedule
	}

	var calls int32
	for elapsed := time.Duration(0); elapsed <= 78*time.Minute; elapsed += 3 * time.Minute {
		if elapsed == 30*time.Minute {
			// A new login while backing off does not cut the back-off short
			mds.flogiBody.Store(flogiWith(loginHost, loginTarget))
		}
		if elapsed == 60*time.Minute {
			mds.failFCNS.Store(false)
		}

		matrices, _, err := f.Run(dataMap)
		assert.Nil(t, err)

		if wantCalls[elapsed] {
			calls++
		}
		if got := mds.fcnsCalls.Load(); got != calls {
			t.Fatalf("at %s: FCNS calls = %d, want %d", elapsed, got, calls)
		}

		// FLOGI is exported on every poll, with or without FCNS details
		wantLogins := 1
		if elapsed >= 30*time.Minute {
			wantLogins = 2
		}
		assert.Equal(t, len(matrices[0].GetInstances()), wantLogins)
		if elapsed >= 75*time.Minute {
			assert.Equal(t, vendorOf(t, matrices[0], "fc1/4", wwnTarget), "NetApp")
		}

		clock.advance(3 * time.Minute)
	}

	// The success at 75m reset the back-off: the next failure is retried on the next poll again
	assert.Equal(t, f.failedRefreshes, 0)
	assert.True(t, f.retryAfter.IsZero())
}

func TestRun_NoLoginsSkipsNameServer(t *testing.T) {
	// A switch with only ISLs has no FLOGI logins: the fabric-wide FCNS query has nothing to look up
	mds, srv := newFakeMDS(t, `{}`, smallFCNS)
	f := newTestFCNeighbor(t, srv, "3m") // refresh on every poll once there are logins
	dataMap := newDataMap()

	for range 3 {
		matrices, metadata, err := f.Run(dataMap)
		assert.Nil(t, err)
		assert.Equal(t, len(matrices[0].GetInstances()), 0)
		assert.Equal(t, metadata.NumCalls.Load(), uint64(1))
	}
	assert.Equal(t, mds.fcnsCalls.Load(), int32(0))

	// The first login triggers the refresh
	mds.flogiBody.Store(flogiWith(loginHost))
	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))
	assert.Equal(t, vendorOf(t, matrices[0], "fc1/1", wwnHost), "Emulex")
}

func TestRun_InvalidResponseKeepsLastLogins(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), smallFCNS)
	f := newTestFCNeighbor(t, srv, "")
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices[0].GetInstances()), 2)

	// HTTP 200 responses that are not NX-API replies, e.g. a proxy's login page. Each must fail the
	// poll instead of returning an empty matrix, which would replace the exporter's last good logins.
	for _, raw := range []string{
		`<html><body>Please sign in</body></html>`,
		`{"status":"ok"}`,
		`{"ins_api":{"outputs":{}}}`,
	} {
		mds.flogiRaw.Store(raw)
		matrices, _, err = f.Run(dataMap)
		assert.NotNil(t, err)
		assert.ErrorIs(t, err, rest.ErrInvalidResponse)
		assert.Equal(t, len(matrices), 0)
	}

	// A valid reply with no logins still clears them
	mds.flogiRaw.Store(`{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"200","msg":"Success","body":""}}}}`)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices), 1)
	assert.Equal(t, len(matrices[0].GetInstances()), 0)
}

func TestRun_FailedFeatureProbeIsCounted(t *testing.T) {
	mds, srv := newFakeMDS(t, `{}`, `{}`)
	mds.rejectFLOGI.Store(true)
	mds.failFeature.Store(true)

	f := newTestFCNeighbor(t, srv, "")
	_, metadata, err := f.Run(newDataMap())
	assert.NotNil(t, err)
	assert.NotNil(t, metadata)
	// Both requests were made: the rejected FLOGI and the failed show feature
	assert.Equal(t, metadata.NumCalls.Load(), uint64(2))
	assert.True(t, f.skipUntil.IsZero())
}

// fcnsWithHost returns an FCNS body whose host entry has the given symbolic port name and FC-4 features.
func fcnsWithHost(portName, features string) string {
	return `{"TABLE_fcns_vsan":{"ROW_fcns_vsan":[
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"` + wwnHost + `","vendor":"Emulex","port_type":"N",
			"symbolic_port_name":"` + portName + `",
			"TABLE_fc4_types_fc4_features":{"ROW_fc4_types_fc4_features":{"fc4_types":"scsi-fcp","fc4_features":"` + features + `"}}}}},
		{"vsan_id":"10","TABLE_fcns_database":{"ROW_fcns_database":{"pwwn":"` + wwnTarget + `","vendor":"NetApp","port_type":"N"}}}
	]}}`
}

func hostLabels(t *testing.T, mat *matrix.Matrix, fcid string) (string, string) {
	t.Helper()
	inst := mat.GetInstance("fc1/1-10-" + wwnHost)
	assert.NotNil(t, inst)
	assert.Equal(t, inst.GetLabel("fcid"), fcid)
	return inst.GetLabel("remote_port_name"), inst.GetLabel("remote_role")
}

func TestRun_ReloginRefreshesChangedDetails(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), fcnsWithHost("host-a port 1", "init"))
	f := newTestFCNeighbor(t, srv, "") // default 30m schedule: no scheduled refresh during the test
	dataMap := newDataMap()

	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))
	portName, role := hostLabels(t, matrices[0], "0x410000")
	assert.Equal(t, portName, "host-a port 1")
	assert.Equal(t, role, "initiator")

	// The host logs out. Its cached FCNS details stay, but nothing needs a refresh.
	mds.flogiBody.Store(flogiWith(loginTarget))
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, len(matrices[0].GetInstances()), 1)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(1))

	// It logs back in with the same WWN and VSAN, after registering new FCNS details.
	// The re-login refreshes FCNS now instead of exporting the cached names and role.
	mds.fcnsBody.Store(fcnsWithHost("host-b port 1", "init, target"))
	mds.flogiBody.Store(flogiWith(loginHost, loginTarget))
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	portName, role = hostLabels(t, matrices[0], "0x410000")
	assert.Equal(t, portName, "host-b port 1")
	assert.Equal(t, role, "initiator,target")

	// The same logins again use the cache
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
}

func TestRun_FCIDChangeRefreshesDetails(t *testing.T) {
	// A device that logs out and back in between two polls is still in FLOGI, but with a new FCID
	mds, srv := newFakeMDS(t, flogiWith(loginHost), fcnsWithHost("host-a port 1", "init"))
	f := newTestFCNeighbor(t, srv, "")
	dataMap := newDataMap()

	_, _, err := f.Run(dataMap)
	assert.Nil(t, err)

	mds.fcnsBody.Store(fcnsWithHost("host-b port 1", "init"))
	mds.flogiBody.Store(flogiWith(strings.Replace(loginHost, "0x410000", "0x410001", 1)))
	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	portName, _ := hostLabels(t, matrices[0], "0x410001")
	assert.Equal(t, portName, "host-b port 1")
}

func TestRun_FailedReloginRefreshIsRetried(t *testing.T) {
	mds, srv := newFakeMDS(t, flogiWith(loginHost, loginTarget), fcnsWithHost("host-a port 1", "init"))
	f := newTestFCNeighbor(t, srv, "")
	dataMap := newDataMap()

	_, _, err := f.Run(dataMap)
	assert.Nil(t, err)

	mds.flogiBody.Store(flogiWith(loginTarget))
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)

	// The re-login's refresh fails: the cached details are exported for now
	mds.fcnsBody.Store(fcnsWithHost("host-b port 1", "init"))
	mds.failFCNS.Store(true)
	mds.flogiBody.Store(flogiWith(loginHost, loginTarget))
	matrices, _, err := f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(2))
	portName, _ := hostLabels(t, matrices[0], "0x410000")
	assert.Equal(t, portName, "host-a port 1")

	// The next poll retries even though FLOGI no longer shows a new login
	mds.failFCNS.Store(false)
	matrices, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(3))
	portName, _ = hostLabels(t, matrices[0], "0x410000")
	assert.Equal(t, portName, "host-b port 1")

	// Once it succeeds, the cache is used again
	_, _, err = f.Run(dataMap)
	assert.Nil(t, err)
	assert.Equal(t, mds.fcnsCalls.Load(), int32(3))
}

func TestParseNameServer_DoesNotAliasInput(t *testing.T) {
	flogi := []byte(flogiWith(loginHost))
	fcns := []byte(fcnsWithHost("host-a port 1", "init"))

	models := newLogins(gjson.ParseBytesNoCopy(flogi))
	ns := parseNameServer(gjson.ParseBytesNoCopy(fcns), models)

	vsanPtr := &fcns[bytes.Index(fcns, []byte(`"10"`))+1]
	wwnPtr := &fcns[bytes.Index(fcns, []byte(wwnHost))]
	for k, v := range ns {
		assert.False(t, unsafe.StringData(k.vsan) == vsanPtr)
		assert.False(t, unsafe.StringData(k.pwwn) == wwnPtr)
		assert.True(t, v.found)
	}
}
