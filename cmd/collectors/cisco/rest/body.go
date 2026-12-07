package rest

import (
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"slices"
	"strings"
)

// BodyKeys returns the sorted top-level keys of an NX-API command body, or nil when the body is
// missing, empty, or not an object. It is meant for logs: when a body lacks the expected table,
// its keys show whether the switch had nothing to report or changed its output format.
func BodyKeys(body gjson.Result) []string {
	if !body.IsObject() {
		return nil
	}
	var keys []string
	for key := range body.Keys() {
		keys = append(keys, key.ClonedString())
	}
	slices.Sort(keys)
	return keys
}

// ForEachRow calls fn for each row in an NX-API ROW_ or TABLE_ value, handling both
// JSON arrays and single-row objects without allocating a slice.
func ForEachRow(rows gjson.Result, fn func(gjson.Result) bool) {
	if rows.Type == gjson.Null {
		return
	}
	if rows.IsArray() {
		rows.ForEach(func(_, v gjson.Result) bool {
			return fn(v)
		})
		return
	}
	fn(rows)
}

// SplitCommands splits an NX-API query such as "show environment ; show environment fan detail" into its commands.
func SplitCommands(query string) []string {
	var commands []string
	for command := range strings.SplitSeq(query, ";") {
		if command = strings.TrimSpace(command); command != "" {
			commands = append(commands, command)
		}
	}
	return commands
}
