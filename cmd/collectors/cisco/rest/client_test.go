package rest

import (
	"errors"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func Test_ciscoVersion(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"Nexus 9000 10.3", "10.3(4a)", "10.3.4"},
		{"Nexus 9000 10.4", "10.4(4)", "10.4.4"},
		{"Nexus 5000 7.3", "7.3(8)N1(1)", "7.3.8"},
		{"MDS 9148V 9.4", "9.4(5)", "9.4.5"},
		{"MDS 9132T 9.4", "9.4(3b)", "9.4.3"},
		{"MDS 9706 9.2", "9.2(1a)", "9.2.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, ciscoVersion(tt.input), tt.want)
		})
	}
}

func TestIsMDSChassis(t *testing.T) {
	tests := []struct {
		name    string
		chassis string
		body    string
		want    bool
	}{
		{"MDS 9148V", "MDS 9148V 48X64G FC (1 RU) Chassis", `{}`, true},
		{"MDS 9132T", "MDS 9132T 32X32G FC (1 RU) Chassis", `{"isan_file_name": "bootflash:///m9100-s6ek9-mz.9.4.3b.bin"}`, true},
		{"MDS 9706", "MDS 9706 (6 Slot) Chassis", `{}`, true},
		{"prefixed cisco MDS", "cisco MDS 9396T Chassis", `{}`, true},
		{"isan_file_name fallback", "DS-C9148V", `{"isan_file_name": "bootflash:///m9148v-s8ek9-mz.9.4.5.bin"}`, true},
		{"MDS image fallback without chassis", "", `{"isan_file_name": "bootflash:///m9700-sf4ek9-mz.9.4.2a.bin"}`, true},
		{"Nexus 3000", "Nexus 3132QV Chassis", `{"nxos_file_name": "bootflash:///nxos.9.3.12.bin"}`, false},
		{"Nexus 5000 split image", "Nexus5548 Chassis", `{"isan_file_name": "bootflash:///n5000-uk9.7.3.8.N1.1.bin"}`, false},
		{"Nexus 7000 split image without chassis", "", `{"isan_file_name": "bootflash:///n7000-s2-dk9.8.4.2.bin"}`, false},
		{"Nexus 9000", "cisco Nexus9000 C9336C-FX2 Chassis", `{"nxos_file_name": "bootflash:///nxos64-cs.10.3.4.M.bin"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, isMDSChassis(tt.chassis, gjson.Parse(tt.body)), tt.want)
		})
	}
}

func TestCLIError_Error(t *testing.T) {
	tests := []struct {
		name string
		err  CLIError
		want string
	}{
		{name: "msg and CLI message", err: CLIError{Code: 400, Input: "show lldp neighbors detail", Msg: "CLI execution error", CLIError: "% Invalid command at '^' marker."},
			want: `API call failed with code 400 for "show lldp neighbors detail": CLI execution error: % Invalid command at '^' marker.`},
		{name: "CLI message same as msg", err: CLIError{Code: 400, Input: "show feature", Msg: "Invalid command", CLIError: "Invalid command"},
			want: `API call failed with code 400 for "show feature": Invalid command`},
		{name: "CLI message only", err: CLIError{Code: 400, Input: "show feature", CLIError: "% Invalid command"},
			want: `API call failed with code 400 for "show feature": % Invalid command`},
		{name: "no input", err: CLIError{Code: 429, Msg: "Max sessions reached."},
			want: `API call failed with code 429: Max sessions reached.`},
		{name: "nothing reported", err: CLIError{Code: 500},
			want: `API call failed with code 500: unknown error`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.err.Error(), tt.want)
		})
	}
}

func TestNewCLIError_OneLineCLIMessage(t *testing.T) {
	cliErr := newCLIError(gjson.Parse(`{"input":"show flogi database","code":"400","msg":"CLI execution error",
		"clierror":"Syntax error while parsing 'show flogi database'\n\nCmd exec error.\n"}`))
	assert.NotNil(t, cliErr)
	assert.Equal(t, cliErr.CLIError, "Syntax error while parsing 'show flogi database' Cmd exec error.")
	assert.Equal(t, cliErr.Error(),
		`API call failed with code 400 for "show flogi database": CLI execution error: Syntax error while parsing 'show flogi database' Cmd exec error.`)

	assert.Nil(t, newCLIError(gjson.Parse(`{"input":"show version","code":"200","msg":"Success"}`)))
	assert.Nil(t, newCLIError(gjson.Parse(`{"input":"show version"}`)))
}

func TestCallAPI_Envelope(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantValid bool
	}{
		{name: "proxy login page", body: `<html><body>Please sign in</body></html>`},
		{name: "empty body", body: ``},
		{name: "JSON without ins_api", body: `{"status":"ok"}`},
		{name: "outputs without output", body: `{"ins_api":{"outputs":{}}}`},
		{name: "empty multi-command output", body: `{"ins_api":{"outputs":{"output":[]}}}`},
		{name: "output without a code", body: `{"ins_api":{"outputs":{"output":{"input":"show flogi database","body":{}}}}}`},
		{name: "multi-command output with one missing a code", body: `{"ins_api":{"outputs":{"output":[
			{"input":"show version","code":"200","msg":"Success","body":{}},"oops"]}}}`},
		{name: "no logins: empty string body", wantValid: true,
			body: `{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"200","msg":"Success","body":""}}}}`},
		{name: "no logins: no body", wantValid: true,
			body: `{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"200","msg":"Success"}}}}`},
		{name: "no logins: empty object body", wantValid: true,
			body: `{"ins_api":{"outputs":{"output":{"input":"show flogi database","code":"200","msg":"Success","body":{}}}}}`},
		{name: "multi-command", wantValid: true, body: `{"ins_api":{"outputs":{"output":[
			{"input":"show environment","code":"200","msg":"Success","body":{}},
			{"input":"show environment fan detail","code":"200","msg":"Success","body":{}}]}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newEnvelopeClient(t, tt.body)
			_, err := client.CLIShow("show flogi database")
			if tt.wantValid {
				assert.Nil(t, err)
				return
			}
			assert.NotNil(t, err)
			assert.ErrorIs(t, err, ErrInvalidResponse)
			assert.False(t, IsCommandRejected(err))
		})
	}
}

func newTestClient(t *testing.T, status int, contentType, body string) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	poller := &conf.Poller{
		Addr:           strings.TrimPrefix(srv.URL, "https://"),
		Username:       "ro",
		Password:       "pw",
		UseInsecureTLS: new(true),
	}
	client, err := New(poller, auth.NewCredentials(poller, slog.New(slog.DiscardHandler)))
	assert.Nil(t, err)
	assert.Nil(t, client.Init(1, conf.Remote{Model: conf.MDS, Version: "9.4.3", Name: "mds-sw1"}))
	return client
}

// newEnvelopeClient returns a client whose switch answers every command with HTTP 200 and body.
func newEnvelopeClient(t *testing.T, body string) *Client {
	t.Helper()
	return newTestClient(t, http.StatusOK, "text/html", body)
}

func TestCallAPI_InvalidResponseError(t *testing.T) {
	client := newEnvelopeClient(t, `<html><body>Please sign in</body></html>`)
	_, err := client.CLIShow("show flogi database")
	assert.NotNil(t, err)
	assert.Equal(t, err.Error(), `invalid NX-API response: no ins_api.outputs.output (Content-Type "text/html", 40 bytes)`)
}

func TestCallAPI_CLIErrors(t *testing.T) {
	const rejected = `{"ins_api":{"outputs":{"output":{"input":"show lldp neighbors detail","code":"400",
		"msg":"Input CLI command error","clierror":"% Invalid command at '^' marker.\n"}}}}`

	tests := []struct {
		name         string
		status       int
		body         string
		wantRejected bool
		wantCode     int64
		wantErr      string
	}{
		{name: "code 400 with HTTP 200", status: http.StatusOK, body: rejected, wantRejected: true, wantCode: 400,
			wantErr: `API call failed with code 400 for "show lldp neighbors detail": Input CLI command error: % Invalid command at '^' marker.`},
		{name: "code 400 with HTTP 500", status: http.StatusInternalServerError, body: rejected, wantRejected: true, wantCode: 400,
			wantErr: `API call failed with code 400 for "show lldp neighbors detail": Input CLI command error: % Invalid command at '^' marker.`},
		{name: "code 429 is not a rejected command", status: http.StatusOK,
			body:     `{"ins_api":{"outputs":{"output":{"input":"show version","code":"429","msg":"Max sessions reached."}}}}`,
			wantCode: 429, wantErr: `API call failed with code 429 for "show version": Max sessions reached.`},
		{name: "multi-command code 400 with HTTP 500", status: http.StatusInternalServerError,
			body: `{"ins_api":{"outputs":{"output":[
				{"input":"show flogi database","code":"200","msg":"Success","body":{}},
				{"input":"show fcns database detail","code":"400","msg":"CLI execution error"}]}}}`,
			wantRejected: true, wantCode: 400, wantErr: `API call failed with code 400 for "show fcns database detail": CLI execution error`},
		{name: "multi-command 200 then 400 with HTTP 200", status: http.StatusOK,
			body: `{"ins_api":{"outputs":{"output":[
				{"input":"show version","code":"200","msg":"Success","body":{"host_name":"mds-sw1"}},
				{"input":"show banner motd","code":"400","msg":"CLI execution error","clierror":"% Invalid command\n"}]}}}`,
			wantRejected: true, wantCode: 400, wantErr: `API call failed with code 400 for "show banner motd": CLI execution error: % Invalid command`},
		{name: "multi-command 400 then 200 with HTTP 200", status: http.StatusOK,
			body: `{"ins_api":{"outputs":{"output":[
				{"input":"show environment","code":"400","msg":"CLI execution error"},
				{"input":"show environment fan detail","code":"200","msg":"Success","body":{}}]}}}`,
			wantRejected: true, wantCode: 400, wantErr: `API call failed with code 400 for "show environment": CLI execution error`},
		{name: "multi-command 200 then 429 with HTTP 200", status: http.StatusOK,
			body: `{"ins_api":{"outputs":{"output":[
				{"input":"show version","code":"200","msg":"Success","body":{}},
				{"input":"show banner motd","code":"429","msg":"Max sessions reached."}]}}}`,
			wantCode: 429, wantErr: `API call failed with code 429 for "show banner motd": Max sessions reached.`},
		{name: "multi-command all 200 with HTTP 500", status: http.StatusInternalServerError,
			body: `{"ins_api":{"outputs":{"output":[
				{"input":"show flogi database","code":"200","msg":"Success","body":{}},
				{"input":"show fcns database detail","code":"200","msg":"Success","body":{}}]}}}`,
			wantErr: "failed to do request: 500 Internal Server Error"},
		{name: "HTTP 500 without NX-API body", status: http.StatusInternalServerError, body: `<html>oops</html>`,
			wantErr: "failed to do request: 500 Internal Server Error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, tt.status, "application/json", tt.body)
			_, err := client.CLIShowArray("show lldp neighbors detail")
			if err == nil {
				t.Fatalf("got no error, want %q", tt.wantErr)
			}
			assert.Equal(t, err.Error(), tt.wantErr)
			assert.Equal(t, IsCommandRejected(err), tt.wantRejected)

			cliErr, ok := errors.AsType[*CLIError](err)
			assert.Equal(t, ok, tt.wantCode != 0)
			if ok {
				assert.Equal(t, cliErr.Code, tt.wantCode)
			}
		})
	}
}

func TestSplitCommands(t *testing.T) {
	assert.Equal(t, SplitCommands("show environment ; show environment fan detail"), []string{"show environment", "show environment fan detail"})
	assert.Equal(t, SplitCommands(" show environment;show environment fan detail ; "), []string{"show environment", "show environment fan detail"})
	assert.Equal(t, SplitCommands("show version"), []string{"show version"})
	assert.Equal(t, len(SplitCommands("")), 0)
}
