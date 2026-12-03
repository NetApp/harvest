package generate

import (
	"github.com/netapp/harvest/v2/assert"
	"testing"
)

func Test_toMount(t *testing.T) {
	tests := []struct {
		name     string
		hostPath string
		want     string
	}{
		{name: "dot prefix", hostPath: "./abc/d", want: "./abc/d:/opt/harvest/abc/d"},
		{name: "absolute", hostPath: "/x/y/z", want: "/x/y/z:/x/y/z"},
		{name: "cwd", hostPath: "abc/d", want: "./abc/d:/opt/harvest/abc/d"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, toMount(tt.hostPath), tt.want)
		})
	}
}

func Test_dashboardSlug(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		{title: "ONTAP: Aggregate", want: "ontap3a-aggregate"},
		{title: "ONTAP: EMS Events", want: "ontap3a-ems-events"},
		{title: "ONTAP: StorageGrid FabricPool", want: "ontap3a-storagegrid-fabricpool"},
		{title: "ONTAP: File System Analytics (FSA)", want: "ontap3a-file-system-analytics-fsa"},
		{title: "ONTAP: Aggregate 7 mode", want: "ontap3a-aggregate-7-mode"},
		{title: "ONTAP: Disks & Shelves", want: "ontap3a-disks-and-shelves"},
		{title: "ONTAP: Datacenter & Cluster", want: "ontap3a-datacenter-and-cluster"},
		{title: "ONTAP: Foo - Bar", want: "ontap3a-foo-bar"},
		{title: "  ONTAP: Foo (Bar)  ", want: "ontap3a-foo-bar"},
	}
	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			assert.Equal(t, dashboardSlug(tt.title), tt.want)
		})
	}
}
