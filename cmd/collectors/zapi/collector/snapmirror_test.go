package zapi

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	client "github.com/netapp/harvest/v2/pkg/api/ontapi/zapi"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/tree"
	"github.com/netapp/harvest/v2/pkg/tree/node"
)

// newZapiWithHandler exercises the collector using the production
// template and a synthetic HTTPS endpoint, independently of plugins.
func newZapiWithHandler(
	t *testing.T,
	object string,
	templatePath string,
	handler http.HandlerFunc,
) *Zapi {
	t.Helper()

	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	insecure := true
	poller := &conf.Poller{
		Addr:           strings.TrimPrefix(server.URL, "https://"),
		Username:       "test-user",
		Password:       "test-password",
		UseInsecureTLS: &insecure,
		ClientTimeout:  "5s",
	}

	credentials := auth.NewCredentials(
		poller,
		slog.New(slog.DiscardHandler),
	)

	remote := conf.Remote{
		Name:        "testCluster",
		Version:     "9.12.1",
		Model:       conf.CDOT,
		IsClustered: true,
		ZAPIsExist:  true,
	}

	c, err := client.New(poller, credentials)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Init(1, remote); err != nil {
		t.Fatal(err)
	}

	template, err := tree.ImportYaml(templatePath)
	if err != nil {
		t.Fatal(err)
	}

	params := node.NewS("Zapi")
	params.AddChild(template.GetChildS("counters"))
	params.AddChild(template.GetChildS("export_options"))
	params.NewChildS("schedule", "").NewChildS("data", "1m")

	opts := &options.Options{IsTest: true}

	ac := collector.New(
		"Zapi", object, opts, params, credentials, remote,
	)

	z := &Zapi{
		AbstractCollector: ac,
		Client:            c,
		object:            template.GetChildContentS("object"),
		Query:             template.GetChildContentS("query"),
	}

	if err := collector.Init(z); err != nil {
		t.Fatal(err)
	}

	if err := z.InitMatrix(); err != nil {
		t.Fatal(err)
	}

	if err := z.InitCache(); err != nil {
		t.Fatal(err)
	}

	return z
}

func TestSnapMirrorPolicyLabels(t *testing.T) {
	tests := []struct {
		name      string
		policyXML string
		want      string
	}{
		{
			name:      "built-in",
			policyXML: "<policy>MirrorAllSnapshots</policy>",
			want:      "MirrorAllSnapshots",
		},
		{
			name:      "changed",
			policyXML: "<policy>LabMirrorPolicyUpdated</policy>",
			want:      "LabMirrorPolicyUpdated",
		},
		{
			name:      "empty",
			policyXML: "<policy></policy>",
			want:      "",
		},
		{
			name: "missing",
			want: "",
		},
		{
			name:      "restored",
			policyXML: "<policy>LabMirrorPolicy</policy>",
			want:      "LabMirrorPolicy",
		},
		{name: "missing-after-restore"},
	}

	var phase atomic.Int64
	var requests atomic.Int64

	relationship := func(
		id, destination, policyType, policyXML string,
		lag, size uint64,
	) string {
		return fmt.Sprintf(`
<snapmirror-info>
  <destination-location>svm2:%s</destination-location>
  <relationship-id>%s</relationship-id>
  <destination-volume>%s</destination-volume>
  <destination-vserver>svm2</destination-vserver>
  <source-volume>source_vol</source-volume>
  <source-vserver>svm1</source-vserver>
  <is-healthy>true</is-healthy>
  <mirror-state>snapmirrored</mirror-state>
  <relationship-group-type>none</relationship-group-type>
  <relationship-type>extended_data_protection</relationship-type>
  <policy-type>%s</policy-type>
  %s
  <schedule>hourly</schedule>
  <lag-time>%d</lag-time>
  <last-transfer-size>%d</last-transfer-size>
</snapmirror-info>`,
			destination, id, destination,
			policyType, policyXML, lag, size,
		)
	}

	z := newZapiWithHandler(
		t,
		"SnapMirror",
		"../../../../conf/zapi/cdot/9.8.0/snapmirror.yaml",
		func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost ||
				r.URL.Path != "/servlets/netapp.servlets.admin.XMLrequest_filer" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}

			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}

			root, err := tree.LoadXML(body)
			if err != nil {
				t.Error(err)
				http.Error(w, "invalid XML", http.StatusBadRequest)
				return
			}

			query := root.GetChildS("snapmirror-get-iter")
			if query == nil {
				t.Error("missing snapmirror-get-iter request")
				http.Error(w, "unexpected API", http.StatusBadRequest)
				return
			}

			desired := query.GetChildS("desired-attributes")
			if desired == nil {
				t.Error("missing desired-attributes")
				http.Error(w, "missing attributes", http.StatusBadRequest)
				return
			}

			info := desired.GetChildS("snapmirror-info")
			if info == nil ||
				info.GetChildS("policy") == nil ||
				info.GetChildS("policy-type") == nil {
				t.Error("policy and policy-type must both be requested")
				http.Error(w, "missing policy attributes", http.StatusBadRequest)
				return
			}

			if query.GetChildContentS("expand") != "true" {
				t.Error("missing expand=true")
			}

			requests.Add(1)

			first := relationship(
				"relationship-1",
				"mirror_vol",
				"async_mirror",
				tests[phase.Load()].policyXML,
				300, 1048576,
			)

			second := relationship(
				"relationship-2",
				"vault_vol",
				"mirror_vault",
				"<policy>LabMirrorVault</policy>",
				600, 2097152,
			)

			w.Header().Set("Content-Type", "text/xml")
			_, _ = fmt.Fprintf(w, `<netapp xmlns="http://www.netapp.com/filer/admin">
<results status="passed">
<num-records>2</num-records>
<attributes-list>%s%s</attributes-list>
</results>
</netapp>`, first, second)
		},
	)

	if got := z.instanceLabelPaths["snapmirror-info.policy"]; got != "policy" {
		t.Fatalf("policy mapping = %q, want policy", got)
	}

	labels := z.Params.GetChildS("export_options").
		GetChildS("instance_labels").GetAllChildContentS()

	if !slices.Contains(labels, "policy") ||
		!slices.Contains(labels, "policy_type") {
		t.Fatal("policy and policy_type must both be exported")
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			phase.Store(int64(i))

			data, err := z.PollData()
			if err != nil {
				t.Fatal(err)
			}

			mat := data[z.Object]
			if mat == nil {
				t.Fatal("missing SnapMirror matrix")
			}

			if len(mat.GetInstances()) != 2 {
				t.Fatalf("got %d relationships, want 2",
					len(mat.GetInstances()))
			}

			expected := map[string]struct {
				policy     string
				policyType string
				lag        uint64
				size       uint64
			}{
				"relationship-1": {
					tt.want, "async_mirror", 300, 1048576,
				},
				"relationship-2": {
					"LabMirrorVault", "mirror_vault", 600, 2097152,
				},
			}

			seen := make(map[string]bool)

			for _, instance := range mat.GetInstances() {
				id := instance.GetLabel("relationship_id")

				want, ok := expected[id]
				if !ok || seen[id] {
					t.Fatalf("unexpected or duplicate relationship: %q", id)
				}
				seen[id] = true

				if got := instance.GetLabel("policy"); got != want.policy {
					t.Errorf("%s policy = %q, want %q", id, got, want.policy)
				}

				if got := instance.GetLabel("policy_type"); got != want.policyType {
					t.Errorf("%s policy_type = %q, want %q",
						id, got, want.policyType)
				}

				if instance.GetLabel("source_volume") != "source_vol" ||
					instance.GetLabel("source_vserver") != "svm1" {
					t.Errorf("%s source labels changed", id)
				}

				if instance.GetLabel("healthy") != "true" {
					t.Errorf("%s healthy label changed", id)
				}

				if !instance.IsExportable() {
					t.Errorf("%s is not exportable", id)
				}

				for key, expectedValue := range map[string]uint64{
					"snapmirror-info.lag-time":           want.lag,
					"snapmirror-info.last-transfer-size": want.size,
				} {
					metric := mat.GetMetric(key)
					if metric == nil {
						t.Fatalf("missing metric %s", key)
					}

					got, valid := metric.GetValueUint64(instance)
					if !valid || got != expectedValue {
						t.Errorf("%s %s = %d, want %d",
							id, key, got, expectedValue)
					}
				}
			}

			if len(seen) != len(expected) {
				t.Fatal("missing expected relationship")
			}
		})
	}

	if got := requests.Load(); got != int64(len(tests)) {
		t.Errorf("got %d requests, want %d", got, len(tests))
	}
}
