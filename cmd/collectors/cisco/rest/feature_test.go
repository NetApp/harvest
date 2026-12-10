package rest

import (
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"testing"
)

func TestFeatureStatus(t *testing.T) {
	// Rows from `show feature | json` on an MDS 9132T running NX-OS 9.4(3b)
	const mds9132T = `{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
		{"cfcFeatureCtrlName2":"fport-channel-trunk","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"enabled"},
		{"cfcFeatureCtrlName2":"lldp","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"disabled"},
		{"cfcFeatureCtrlName2":"npv","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"disabled"},
		{"cfcFeatureCtrlName2":"nxapi","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"enabled"}
	]}}`

	tests := []struct {
		name        string
		json        string
		feature     string
		wantEnabled bool
		wantListed  bool
	}{
		{name: "MDS 9132T lldp disabled", json: mds9132T, feature: "lldp", wantEnabled: false, wantListed: true},
		{name: "MDS 9132T npv disabled", json: mds9132T, feature: "npv", wantEnabled: false, wantListed: true},
		{name: "MDS 9132T nxapi enabled", json: mds9132T, feature: "nxapi", wantEnabled: true, wantListed: true},
		{name: "feature not listed", json: mds9132T, feature: "cdp", wantEnabled: false, wantListed: false},
		{
			name: "MDS npv enabled",
			json: `{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
				{"cfcFeatureCtrlName2":"nxapi","cfcFeatureCtrlOpStatus2":"enabled"},
				{"cfcFeatureCtrlName2":"npv","cfcFeatureCtrlOpStatus2":"enabled"}
			]}}`,
			feature: "npv", wantEnabled: true, wantListed: true,
		},
		{
			name: "multiple instances with second enabled",
			json: `{"TABLE_cfcFeatureCtrl2Table":{"ROW_cfcFeatureCtrl2Table":[
				{"cfcFeatureCtrlName2":"npv","cfcFeatureCtrlInstanceNum2":0,"cfcFeatureCtrlOpStatus2":"disabled"},
				{"cfcFeatureCtrlName2":"npv","cfcFeatureCtrlInstanceNum2":1,"cfcFeatureCtrlOpStatus2":"enabled(not-running)"}
			]}}`,
			feature: "npv", wantEnabled: true, wantListed: true,
		},
		{
			name: "legacy table with a single row",
			json: `{"TABLE_cfcFeatureCtrlTable":{"ROW_cfcFeatureCtrlTable":{
				"cfcFeatureCtrlName":"lldp","cfcFeatureCtrlOpStatus":"enabled"
			}}}`,
			feature: "lldp", wantEnabled: true, wantListed: true,
		},
		{
			name:        "unrecognized table",
			json:        `{"TABLE_feature":{"ROW_feature":{"name":"lldp","state":"disabled"}}}`,
			feature:     "lldp",
			wantEnabled: false,
			wantListed:  false,
		},
		{name: "empty body", json: `{}`, feature: "lldp", wantEnabled: false, wantListed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enabled, listed := FeatureStatus(gjson.Parse(tt.json), tt.feature)
			assert.Equal(t, enabled, tt.wantEnabled)
			assert.Equal(t, listed, tt.wantListed)
		})
	}
}

func TestBodyKeys(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
	}{
		{name: "object", body: `{"neigh_hdr": "neigh_hdr", "neigh_count": "0"}`, want: []string{"neigh_count", "neigh_hdr"}},
		{name: "empty object", body: `{}`, want: nil},
		{name: "empty string", body: `""`, want: nil},
		{name: "missing", body: ``, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, BodyKeys(gjson.Parse(tt.body)), tt.want)
		})
	}
}
