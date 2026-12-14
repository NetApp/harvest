package securityaccount

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
)

func TestSecurityAccountApplicationLabels(t *testing.T) {
	records := `[
        {
            "name":"lab-admin",
            "owner":{"name":"svm1"},
            "locked":false,
            "password_hash_algorithm":"sha512",
            "role":{"name":"admin"},
            "applications":[
                {
                    "application":"ssh",
                    "authentication_methods":["password"],
                    "is_ns_switch_group":false,
                    "second_authentication_method":"totp"
                },
                {
                    "application":"http",
                    "authentication_methods":["password","cert"],
                    "second_authentication_method":"none"
                }
            ]
        },
        {
            "name":"lab-group",
            "owner":{"name":"svm1"},
            "locked":false,
            "role":{"name":"readonly"},
            "applications":[
                {
                    "application":"ssh",
                    "authentication_methods":["nsswitch"],
                    "is_ns_switch_group":true,
                    "second_authentication_method":"none"
                }
            ]
        },
        {
            "name":"lab-legacy",
            "owner":{"name":"svm2"},
            "locked":true,
            "role":{"name":"readonly"},
            "applications":[
                {
                    "application":"ssh",
                    "authentication_methods":["password"]
                }
            ]
        },
        {
            "name":"lab-null",
            "owner":{"name":"svm2"},
            "locked":false,
            "role":{"name":"readonly"},
            "applications":[
                {
                    "application":"ssh",
                    "authentication_methods":["password"],
                    "is_ns_switch_group":null,
                    "second_authentication_method":null
                }
            ]
        }
    ]`

	server := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/api/cluster":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
                    "name":"lab-cluster",
                    "uuid":"11111111-1111-4111-8111-111111111111",
                    "version":{
                        "full":"NetApp Release 9.12.1",
                        "generation":9,
                        "major":12,
                        "minor":1
                    }
                }`))
				return
			case "/api/cluster/counter/tables":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"records":[],"num_records":0}`))
				return
			case "/api/security/accounts":
				// Continue with the security account response.
			default:
				http.NotFound(w, req)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"records":%s,"num_records":%d}`,
				records, len(gjson.Parse(records).Array()))
		},
	))
	t.Cleanup(server.Close)

	insecure := true
	addr := strings.TrimPrefix(server.URL, "https://")
	poller := &conf.Poller{
		Addr:           addr,
		Username:       "test-user",
		Password:       "test-password",
		UseInsecureTLS: &insecure,
	}

	credentials := auth.NewCredentials(
		poller, slog.New(slog.DiscardHandler),
	)

	opts := options.New()
	opts.Poller = "test-security-account"

	params := node.NewS("SecurityAccount")
	parentParams := node.NewS("parent")
	parentParams.NewChildS("addr", addr)
	parentParams.NewChildS("username", "test-user")
	parentParams.NewChildS("password", "test-password")
	parentParams.NewChildS("use_insecure_tls", "true")

	accountPlugin := New(plugin.New(
		"Rest", opts, params, parentParams,
		"security_account", credentials,
	))

	if err := accountPlugin.Init(conf.Remote{
		Version: "9.12.1",
	}); err != nil {
		t.Fatal(err)
	}

	type expected struct {
		group     string
		secondary string
	}

	run := func(t *testing.T, want map[string]expected) {
		t.Helper()

		data := matrix.New(
			"security_account",
			"security_account",
			"security_account",
		)

		for _, record := range gjson.Parse(records).Array() {
			key := record.Get("owner.name").String() +
				record.Get("name").String()

			instance, err := data.NewInstance(key)
			if err != nil {
				t.Fatal(err)
			}

			instance.SetLabel("svm", record.Get("owner.name").String())
			instance.SetLabel("user_name", record.Get("name").String())
			instance.SetLabel("locked", record.Get("locked").String())
			instance.SetLabel("role_name", record.Get("role.name").String())
			instance.SetLabel("hash_algorithm", record.Get("password_hash_algorithm").String())
		}

		output, _, err := accountPlugin.Run(
			map[string]*matrix.Matrix{"security_account": data},
		)

		if err != nil {
			t.Fatal(err)
		}

		if len(output) != 1 {
			t.Fatalf("expected one output matrix, got %d", len(output))
		}

		count := 0

		for key, instance := range output[0].GetInstances() {
			if !instance.IsExportable() {
				continue
			}

			count++

			expectedLabels, ok := want[key]
			if !ok {
				t.Errorf("unexpected exportable instance: %s", key)
				continue
			}

			assert.Equal(t, expectedLabels.group,
				instance.GetLabel("is_ns_switch_group"))
			assert.Equal(t, expectedLabels.secondary,
				instance.GetLabel("second_authentication_method"))

			accountKey := instance.GetLabel("svm") +
				instance.GetLabel("user_name")

			parent := data.GetInstance(accountKey)
			if parent == nil {
				t.Fatalf("missing parent account: %s", accountKey)
			}

			assert.False(t, parent.IsExportable())

			for _, label := range []string{
				"svm", "user_name", "locked",
				"role_name", "hash_algorithm",
			} {
				assert.Equal(t, parent.GetLabel(label),
					instance.GetLabel(label))
			}

			assert.Equal(t, key,
				accountKey+
					instance.GetLabel("applications")+
					instance.GetLabel("methods"))
		}

		assert.Equal(t, len(want), count)
	}

	t.Run("application and account isolation", func(t *testing.T) {
		run(t, map[string]expected{
			"svm1lab-adminsshpassword":  {"false", "totp"},
			"svm1lab-adminhttppassword": {"", "none"},
			"svm1lab-adminhttpcert":     {"", "none"},
			"svm1lab-groupsshnsswitch":  {"true", "none"},
			"svm2lab-legacysshpassword": {"", ""},
			"svm2lab-nullsshpassword":   {"", ""},
		})
	})

	t.Run("configuration changed", func(t *testing.T) {
		records = `[
            {
                "name":"lab-admin",
                "owner":{"name":"svm1"},
                "locked":false,
                "role":{"name":"admin"},
                "applications":[
                    {
                        "application":"ssh",
                        "authentication_methods":["password"]
                    }
                ]
            },
            {
                "name":"lab-group",
                "owner":{"name":"svm1"},
                "locked":false,
                "role":{"name":"readonly"},
                "applications":[
                    {
                        "application":"ssh",
                        "authentication_methods":["nsswitch"],
                        "is_ns_switch_group":false,
                        "second_authentication_method":"none"
                    }
                ]
            }
        ]`

		run(t, map[string]expected{
			"svm1lab-adminsshpassword": {"", ""},
			"svm1lab-groupsshnsswitch": {"false", "none"},
		})
	})
}
