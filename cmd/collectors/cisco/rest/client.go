package rest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTimeout = "30s"
)

type Client struct {
	client   *http.Client
	Logger   *slog.Logger
	baseURL  string
	remote   conf.Remote
	Timeout  time.Duration
	auth     *auth.Credentials
	Metadata *collector.Metadata
}
type apiType string

const (
	cliShowArray apiType = "cli_show_array"
	cliShow      apiType = "cli_show"
)

type API struct {
	Version      string  `json:"version"`
	Type         apiType `json:"type"`
	Chunk        string  `json:"chunk"`
	Sid          string  `json:"sid"`
	Input        string  `json:"input"`
	OutputFormat string  `json:"output_format"`
}

type PostCmd struct {
	InsAPI API `json:"ins_api"`
}

// CLIShow uses the cli_show command type when talking to the switch.
// This is needed because cli_show_array does not support sending multiple commands
// (e.g. `show version ; show banner motd`)
// When sending multiple commands with type=cli_show_array, the response is invalid JSON
// When a command fails, the error is a *CLIError.
func (c *Client) CLIShow(command string) (gjson.Result, error) {
	return c.callAPI(command, cliShow)
}

// CLIShowArray uses the cli_show_array command type when talking to the switch.
// This is needed because the cli_show output truncated tx_pwr when calling `show interface transceiver details`
func (c *Client) CLIShowArray(command string) (gjson.Result, error) {
	return c.callAPI(command, cliShowArray)
}

func (c *Client) callAPI(command string, callType apiType) (gjson.Result, error) {
	pollerAuth, err := c.auth.GetPollerAuth()
	if err != nil {
		return gjson.Result{}, err
	}

	// Older versions of NX-OS do not support the cli_show_array command type, so use cli_show instead.
	if callType == cliShowArray && !c.supportsCliShowArray() {
		callType = cliShow
	}

	result, err := c.callWithAuthRetry(command, callType)

	if err != nil {
		if he, ok := errors.AsType[errs.HarvestError](err); ok {
			// If this is an auth failure and the client is using a credential script,
			// expire the current credentials, call the script again, update the client's password,
			// and try again
			if errors.Is(he, errs.ErrAuthFailed) && pollerAuth.HasCredentialScript {
				c.auth.Expire()
				return c.callWithAuthRetry(command, callType)
			}
		}
	}

	if err != nil {
		return gjson.Result{}, err
	}

	return result, nil
}

func (c *Client) callWithAuthRetry(command string, callType apiType) (gjson.Result, error) {
	cmd := API{
		Version:      "1.0",
		Type:         callType,
		Chunk:        "0",
		Sid:          "sid",
		Input:        command,
		OutputFormat: "json",
	}

	aPost := PostCmd{
		InsAPI: cmd,
	}

	jsonBytes, err := json.Marshal(aPost)
	if err != nil {
		return gjson.Result{}, fmt.Errorf("failed to marshal data: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, c.baseURL, bytes.NewBuffer(jsonBytes))
	if err != nil {
		return gjson.Result{}, fmt.Errorf("failed to create request: %w", err)
	}

	pollerAuth, err := c.auth.GetPollerAuth()
	if err != nil {
		return gjson.Result{}, err
	}

	req.SetBasicAuth(pollerAuth.Username, pollerAuth.Password)

	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Cache-Control", "no-cache")

	resp, err := c.client.Do(req)
	if err != nil {
		return gjson.Result{}, fmt.Errorf("failed to do request: %w", err)
	}

	//goland:noinspection GoUnhandledErrorResult
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return gjson.Result{}, errs.New(errs.ErrAuthFailed, resp.Status, errs.WithStatus(resp.StatusCode))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return gjson.Result{}, fmt.Errorf("failed to read response: %w", err)
	}

	// body is a fresh slice per request and is never modified; see ParseBytesNoCopy.
	result := gjson.ParseBytesNoCopy(body).Get("ins_api.outputs")

	// Check if the result is an error, e.g.
	// {
	//  "output": {
	//    "clierror": "Internal Server error",
	//    "input": "show version",
	//    "msg": "Max sessions reached. If you are a new user/client, please try again later.",
	//    "code": "429"
	//  }
	// }
	// NX-API can report a CLI error with any HTTP status, so check the body first. Reporting the failing
	// command's error instead of the bare status lets callers tell a rejected command (code 400) apart.
	output := result.Get("output")
	if cliErr := firstCLIError(output); cliErr != nil {
		return gjson.Result{}, cliErr
	}

	if resp.StatusCode != http.StatusOK {
		return gjson.Result{}, fmt.Errorf("failed to do request: %s", resp.Status)
	}

	// An HTTP 200 does not prove the switch answered: a proxy or captive portal can return its own page.
	// Callers read a missing table as "no rows", so a body without the NX-API envelope must be an error,
	// or it would replace the last good poll with an empty one.
	if err := checkEnvelope(output); err != nil {
		return gjson.Result{}, fmt.Errorf("%w (Content-Type %q, %d bytes)", err, resp.Header.Get("Content-Type"), len(body))
	}

	return result, nil
}

// ErrInvalidResponse is returned when an HTTP 200 response is not an NX-API reply.
var ErrInvalidResponse = errors.New("invalid NX-API response")

// checkEnvelope reports whether output, the ins_api.outputs.output of a response, is an NX-API reply:
// one command's output, or an array with one per command, each with the code NX-API always sets.
// A command with nothing to report, e.g. show flogi database on a switch with no logins, is still
// valid: it has a code of 200 and an empty or missing body.
func checkEnvelope(output gjson.Result) error {
	if !output.Exists() {
		return fmt.Errorf("%w: no ins_api.outputs.output", ErrInvalidResponse)
	}
	outputs := output.Array()
	if len(outputs) == 0 {
		return fmt.Errorf("%w: empty ins_api.outputs.output", ErrInvalidResponse)
	}
	for _, cmdOut := range outputs {
		if !cmdOut.IsObject() || !cmdOut.Get("code").Exists() {
			return fmt.Errorf("%w: command output without a code", ErrInvalidResponse)
		}
	}
	return nil
}

// firstCLIError returns the CLIError of the first command whose output reports a non-200 code, or nil.
// A multi-command query, e.g. "show version ; show banner motd", returns output as an array with one
// entry per command. NX-API can fail one of them and still answer HTTP 200, so every entry is checked.
func firstCLIError(output gjson.Result) *CLIError {
	for _, cmdOut := range output.Array() {
		if cliErr := newCLIError(cmdOut); cliErr != nil {
			return cliErr
		}
	}
	return nil
}

// newCLIError returns a CLIError when one command's output reports a non-200 code, otherwise nil.
func newCLIError(cmdOut gjson.Result) *CLIError {
	code := cmdOut.Get("code")
	if !code.Exists() || code.Int() == http.StatusOK {
		return nil
	}
	return &CLIError{
		Code:     code.Int(),
		Input:    cmdOut.Get("input").ClonedString(),
		Msg:      cmdOut.Get("msg").ClonedString(),
		CLIError: oneLine(cmdOut.Get("clierror").String()),
	}
}

// oneLine collapses runs of whitespace, including newlines, into single spaces so a multi-line
// CLI message, e.g. "Syntax error while parsing 'show flogi database'\n\nCmd exec error.\n",
// stays on one log line. The result does not share memory with the response body.
func oneLine(s string) string {
	return strings.Clone(strings.Join(strings.Fields(s), " "))
}

// CLIError is an NX-API response whose output reports a non-200 code, e.g. code 400 for a command
// the switch rejects because it is invalid or its feature is not enabled.
type CLIError struct {
	Code     int64
	Input    string
	Msg      string
	CLIError string // the switch's CLI message, e.g. "% Invalid command at '^' marker."
}

// Error names the failing command and includes the switch's CLI message, e.g.
// API call failed with code 400 for "show lldp neighbors detail": CLI execution error: % Invalid command at '^' marker.
func (e *CLIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "API call failed with code %d", e.Code)
	if e.Input != "" {
		fmt.Fprintf(&b, " for %q", e.Input)
	}
	b.WriteString(": ")

	switch {
	case e.Msg != "" && e.CLIError != "" && e.CLIError != e.Msg:
		b.WriteString(e.Msg + ": " + e.CLIError)
	case e.Msg != "":
		b.WriteString(e.Msg)
	case e.CLIError != "":
		b.WriteString(e.CLIError)
	default:
		b.WriteString("unknown error")
	}
	return b.String()
}

// IsCommandRejected reports whether err is NX-API rejecting the command (code 400),
// e.g. because the command is invalid or its feature is disabled.
func IsCommandRejected(err error) bool {
	cliErr, ok := errors.AsType[*CLIError](err)
	return ok && cliErr.Code == http.StatusBadRequest
}

func (c *Client) Init(retries int, remote conf.Remote) error {
	c.remote = remote

	if !remote.IsZero() {
		return nil
	}

	var (
		err             error
		output, content gjson.Result
	)

	for range retries {
		output, err = c.CLIShow("show version")
		if err != nil {
			if errors.Is(err, errs.ErrPermissionDenied) {
				return err
			}
			continue
		}
		content = output.Get("output.body")
		header := content.Get("header_str").String()
		chassis := content.Get("chassis_id").ClonedString()
		if strings.Contains(header, "NX-OS") {
			if isMDSChassis(chassis, content) {
				c.remote.Model = conf.MDS
			} else {
				c.remote.Model = conf.NXOS
			}
			// Older versions of NX-OS store the version in sys_ver_str instead of nxos_ver_str
			version := cmp.Or(content.Get("nxos_ver_str").String(), content.Get("sys_ver_str").String())
			if version == "" {
				c.Logger.Warn("Unable to determine version from output. No nxos_ver_str or sys_ver_str field")
			}
			c.remote.Version = strings.Clone(ciscoVersion(version))
		} else {
			before, _, found := strings.Cut(header, "\n")
			if found {
				return fmt.Errorf("unknown OS: %s", before)
			}
			return fmt.Errorf("unknown OS: %s", header)

		}

		c.remote.Name = content.Get("host_name").ClonedString()
		c.remote.Serial = chassis

		return nil
	}

	return err
}

func isMDSChassis(chassis string, versionBody gjson.Result) bool {
	upper := strings.ToUpper(chassis)
	if strings.Contains(upper, "NEXUS") {
		return false
	}
	if strings.Contains(upper, "MDS") || strings.Contains(upper, "DS-C") {
		return true
	}
	isan := strings.ToLower(versionBody.Get("isan_file_name").String())
	if i := strings.LastIndexAny(isan, "/:"); i >= 0 {
		isan = isan[i+1:]
	}
	return strings.HasPrefix(isan, "m9")
}

// 10.3(4a)    => 10.3.4
// 7.3(8)N1(1) => 7.3.8
var versionRe = regexp.MustCompile(`^(\d+\.\d+\.\d+)`)

func ciscoVersion(raw string) string {
	version := strings.Replace(raw, "(", ".", 1)
	version = strings.Replace(version, ")", "", 1)

	submatch := versionRe.FindStringSubmatch(version)

	if len(submatch) < 2 {
		return version
	}

	return submatch[1]
}

func (c *Client) Remote() conf.Remote {
	return c.remote
}

func (c *Client) supportsCliShowArray() bool {
	before, _, found := strings.Cut(c.remote.Version, ".")
	if !found {
		return false
	}
	major, err := strconv.Atoi(before)
	if err != nil {
		return false
	}
	return major >= 9
}

func New(poller *conf.Poller, credentials *auth.Credentials) (*Client, error) {
	var (
		client     Client
		httpclient *http.Client
		transport  http.RoundTripper
		addr       string
		err        error
	)

	client = Client{
		auth:     credentials,
		Metadata: &collector.Metadata{},
	}
	client.Logger = slog.Default().With(slog.String("REST", "Client"))

	if addr = poller.Addr; addr == "" {
		return nil, errs.New(errs.ErrMissingParam, "addr")
	}

	client.baseURL = "https://" + addr + "/ins"

	transport, err = credentials.Transport(nil, poller)
	if err != nil {
		return nil, err
	}

	timeout, _ := time.ParseDuration(DefaultTimeout)
	if poller.ClientTimeout != "" {
		duration, err := time.ParseDuration(poller.ClientTimeout)
		if err == nil {
			timeout = duration
		} else {
			client.Logger.Warn("Invalid client timeout, using default",
				slog.String("configured_timeout", poller.ClientTimeout),
				slog.String("default_timeout", timeout.String()),
				slogx.Err(err),
			)
		}
	}

	client.Timeout = timeout
	httpclient = &http.Client{Transport: transport, Timeout: timeout}
	client.client = httpclient

	return &client, nil
}
