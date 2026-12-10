package rest

import (
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"strings"
)

// FeatureStatus reports whether the body of `show feature` lists the named feature, e.g. "npv" or "lldp",
// as enabled, and whether the feature is listed at all.
// MDS uses TABLE_cfcFeatureCtrl2Table; Nexus and older MDS releases use TABLE_cfcFeatureCtrlTable.
// A feature with several instances is enabled when any instance is, including "enabled(not-running)".
// A feature that is not listed, e.g. because the body uses a table layout Harvest does not recognize,
// is neither enabled nor known to be disabled.
func FeatureStatus(body gjson.Result, feature string) (bool, bool) {
	var enabled, listed bool
	for _, table := range []struct{ rows, name, status string }{
		{"TABLE_cfcFeatureCtrl2Table.ROW_cfcFeatureCtrl2Table", "cfcFeatureCtrlName2", "cfcFeatureCtrlOpStatus2"},
		{"TABLE_cfcFeatureCtrlTable.ROW_cfcFeatureCtrlTable", "cfcFeatureCtrlName", "cfcFeatureCtrlOpStatus"},
	} {
		ForEachRow(body.Get(table.rows), func(row gjson.Result) bool {
			if !strings.EqualFold(row.Get(table.name).String(), feature) {
				return true
			}
			listed = true
			status := strings.ToLower(strings.TrimSpace(row.Get(table.status).String()))
			if strings.HasPrefix(status, "enabled") {
				enabled = true
				return false
			}
			return true
		})
		if enabled {
			return true, true
		}
	}
	return false, listed
}
