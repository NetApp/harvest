package cdp

import (
	"bytes"
	"github.com/google/go-cmp/cmp"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func TestNewCDPModel(t *testing.T) {
	tests := []struct {
		name    string
		want    Model
		wantErr bool
	}{
		{
			name: "1",
			want: Model{
				Capabilities:       []string{"Supports-STP-Dispute", "router", "switch"},
				RemoteName:         "lamb-mc1-nbg3(FLM12345678)",
				LocalInterfaceMAC:  "de:ad:be:ef:d5:f0",
				RemotePlatform:     "N9K-C9336C-FX2",
				LocalPort:          "mgmt0",
				RemoteInterfaceMAC: "de:ad:be:ef:d5:f0",
				TTL:                179,
				RemoteVersion:      "Cisco Nexus Operating System (NX-OS) Software, Version 10.2(4)",
				RemotePort:         "mgmt0",
			},
		},
		{
			name: "2",
			want: Model{
				Capabilities:       []string{"host"},
				RemoteName:         "na2a-mc1-nbg3",
				LocalInterfaceMAC:  "de:ad:be:ef:d5:f8",
				RemotePlatform:     "AFF-A800",
				LocalPort:          "Ethernet1/1",
				RemoteInterfaceMAC: "10:17:43:78:7e:90",
				TTL:                157,
				RemoteVersion:      "NetApp Release 9.13.1P9: Fri Apr 19 13:13:02 EDT 2024",
				RemotePort:         "e1a",
			},
		},
	}

	// Read the file from the testdata directory
	filename := "testdata/cdp.json"
	data, err := os.ReadFile(filename)
	assert.Nil(t, err)

	result := gjson.ParseBytes(data)
	jsons := result.Get("TABLE_cdp_neighbor_detail_info.ROW_cdp_neighbor_detail_info").Array()

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewCDPModel(jsons[i])
			assert.Equal(t, cmp.Diff(tt.want, got), "")
		})
	}
}

func TestNewCDPModel_MDS(t *testing.T) {
	data, err := os.ReadFile("testdata/cdp-mds.json")
	assert.Nil(t, err)

	// MDS names the local port "interface" instead of "intf_id" and reports no interface MACs
	row := gjson.ParseBytes(data).Get("TABLE_cdp_neighbor_detail_info.ROW_cdp_neighbor_detail_info")
	want := Model{
		Capabilities:   []string{"IGMP_cnd_filtering", "switch"},
		RemoteName:     "access-sw-02.example.com",
		RemotePlatform: "cisco C9300L-48P-4X",
		LocalPort:      "mgmt0",
		TTL:            143,
		RemoteVersion: "Cisco IOS Software [IOSXE], Catalyst L3 Switch Software (CAT9K_IOSXE), Version 17.18.4, RELEASE SOFTWARE (fc1)\n" +
			"Technical Support: http://www.cisco.com/techsupport\n" +
			"Copyright (c) 1986-2026 by Cisco Systems, Inc.\n" +
			"Compiled Sat 18-Jul-26 17:25 by mcpre",
		RemotePort: "GigabitEthernet1/0/3",
	}

	got := NewCDPModel(row)
	assert.Equal(t, cmp.Diff(want, got), "")

	// Also verify parseCDP when ROW_cdp_neighbor_detail_info is a single JSON object (cli_show)
	c := &CDP{
		AbstractPlugin: &plugin.AbstractPlugin{SLogger: slog.Default()},
		client:         &rest.Client{},
	}
	mat := matrix.New("cdp", "cdp", "cdp")
	_, err = mat.GetOrCreateMetric(labels)
	assert.Nil(t, err)

	wrapped := gjson.Parse(`{"output": {"body": ` + string(data) + `}}`)
	c.parseCDP(wrapped, mat)
	assert.Equal(t, len(mat.GetInstances()), 1)
	inst := mat.GetInstance("access-sw-02.example.com-GigabitEthernet1/0/3-mgmt0")
	assert.NotNil(t, inst)
	assert.Equal(t, inst.GetLabel("local_port"), "mgmt0")
}

func TestParseCDP_NoNeighbors(t *testing.T) {
	// NX-API answers a successful command with no neighbors in several shapes; none is an error
	tests := []struct {
		name   string
		output string
	}{
		{name: "body absent", output: `{"output": {"input": "show cdp neighbors detail", "code": "200", "msg": "Success"}}`},
		{name: "empty string body", output: `{"output": {"input": "show cdp neighbors detail", "code": "200", "msg": "Success", "body": ""}}`},
		{name: "empty object body", output: `{"output": {"input": "show cdp neighbors detail", "code": "200", "msg": "Success", "body": {}}}`},
		{name: "null body", output: `{"output": {"input": "show cdp neighbors detail", "code": "200", "msg": "Success", "body": null}}`},
		{name: "count only", output: `{"output": {"input": "show cdp neighbors detail", "code": "200", "msg": "Success", "body": {"neigh_count": "0"}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			p := New(&plugin.AbstractPlugin{SLogger: logger}).(*CDP)

			mat := matrix.New("cisco_cdp_neighbor", "cisco_cdp_neighbor", "cisco_cdp_neighbor")
			_, err := mat.GetOrCreateMetric(labels)
			assert.Nil(t, err)

			p.parseCDP(gjson.Parse(tt.output), mat)

			assert.Equal(t, len(mat.GetInstances()), 0)
			assert.True(t, strings.Contains(logs.String(), "level=DEBUG msg=\"No CDP neighbors\""))
			assert.False(t, strings.Contains(logs.String(), "level=WARN"))
		})
	}
}
