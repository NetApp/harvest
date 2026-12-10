package lldp

import (
	"context"
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const (
	labels                   = "labels"
	featureDisabledRetryWait = time.Hour
)

type LLDP struct {
	*plugin.AbstractPlugin
	matrix         *matrix.Matrix
	client         *rest.Client
	templateObject string // object name from the template
	RemoteSerial   string
	skipUntil      time.Time
	now            func() time.Time
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &LLDP{AbstractPlugin: p}
}

func (l *LLDP) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = l.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(l.ParentParams), l.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	l.client = client
	l.RemoteSerial = client.Remote().Serial
	l.templateObject = l.ParentParams.GetChildContentS("object")

	l.matrix = matrix.New(l.Parent+l.templateObject, l.templateObject, l.templateObject)
	if _, err := l.matrix.GetOrCreateMetric(labels); err != nil {
		return fmt.Errorf("error while creating metric %s: %w", labels, err)
	}

	return nil
}

func (l *LLDP) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	if l.currentTime().Before(l.skipUntil) {
		return nil, nil, nil
	}

	data := dataMap[l.Object]
	l.client.Metadata.Reset()

	l.matrix.PurgeInstances()
	l.matrix.Reset()

	l.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	command := l.ParentParams.GetChildContentS("query")
	output, err := l.client.CLIShowArray(command)

	if err != nil {
		if rest.IsCommandRejected(err) {
			l.client.Metadata.NumCalls.Store(1)
			if l.skipIfLLDPDisabled() {
				// Return the empty matrix so the exporter stops serving the last poll's neighbors
				return []*matrix.Matrix{l.matrix}, l.client.Metadata, nil
			}
			return nil, l.client.Metadata, fmt.Errorf("failed to fetch data: %w", err)
		}
		return nil, nil, fmt.Errorf("failed to fetch data: %w", err)
	}

	l.parseLLDP(output, l.matrix)

	l.client.Metadata.NumCalls.Store(1)
	l.client.Metadata.BytesRx.Store(uint64(len(output.Raw)))
	l.client.Metadata.PluginInstances.Store(uint64(len(l.matrix.GetInstances())))

	return []*matrix.Matrix{l.matrix}, l.client.Metadata, nil
}

func (l *LLDP) currentTime() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// skipIfLLDPDisabled checks whether the LLDP feature is disabled on the switch, where NX-API rejects
// `show lldp neighbors detail` as an invalid command. Cisco MDS switches ship with LLDP disabled.
// When LLDP is disabled, collection backs off for featureDisabledRetryWait instead of failing every poll.
// It backs off only when `show feature` lists LLDP as disabled: when LLDP is enabled or not listed,
// the command was rejected for another reason, and the caller reports that error.
func (l *LLDP) skipIfLLDPDisabled() bool {
	featureOutput, err := l.client.CLIShow("show feature")
	l.client.Metadata.NumCalls.Add(1) // counted even when it fails, since the request was made
	if err != nil {
		return false
	}
	l.client.Metadata.BytesRx.Add(uint64(len(featureOutput.Raw)))

	body := featureOutput.Get("output.body")
	enabled, listed := rest.FeatureStatus(body, "lldp")
	if enabled {
		return false
	}
	if !listed {
		if l.SLogger.Enabled(context.Background(), slog.LevelDebug) {
			l.SLogger.Debug(
				"show feature does not list LLDP; not treating the rejected LLDP command as a disabled feature",
				slog.Any("bodyKeys", rest.BodyKeys(body)),
			)
		}
		return false
	}

	l.skipUntil = l.currentTime().Add(featureDisabledRetryWait)
	l.SLogger.Info(
		"LLDP feature is not enabled on the switch; skipping LLDP collection",
		slog.Duration("retryAfter", featureDisabledRetryWait),
	)
	return true
}

func (l *LLDP) parseLLDP(output gjson.Result, mat *matrix.Matrix) {
	const rowQuery = "output.body.TABLE_nbor_detail.ROW_nbor_detail"

	rows := output.Get(rowQuery)
	if !rows.Exists() {
		// The command succeeded, so a body without the neighbor table means the switch has no LLDP neighbors.
		if l.SLogger.Enabled(context.Background(), slog.LevelDebug) {
			l.SLogger.Debug(
				"No LLDP neighbors",
				slog.String("query", rowQuery),
				slog.Any("bodyKeys", rest.BodyKeys(output.Get("output.body"))),
			)
		}
		return
	}

	labelsMetric := mat.MustGetMetric(labels)

	rest.ForEachRow(rows, func(value gjson.Result) bool {
		model := NewLLDPModel(value)
		instanceKey := model.ChassisID + "-" + model.LocalPort
		instance, err := mat.NewInstance(instanceKey)
		if err != nil {
			l.SLogger.Warn("Failed to create lldp instance", slog.String("key", instanceKey), slogx.Err(err))
			return true
		}

		instance.SetLabel("remote_name", model.RemoteName)
		instance.SetLabel("remote_platform", model.RemotePlatform)
		instance.SetLabel("chassis", model.ChassisID)
		instance.SetLabel("local_port", model.LocalPort)
		instance.SetLabel("remote_port", model.RemotePort)
		instance.SetLabel("capabilities", strings.Join(model.Capabilities, ","))
		instance.SetLabel("local_platform", l.RemoteSerial)

		labelsMetric.SetValueFloat64(instance, 1.0)
		return true
	})
}

type Model struct {
	Capabilities   []string
	ChassisID      string
	RemotePlatform string
	RemoteName     string
	LocalPort      string
	RemotePort     string
	RemoteDesc     string
	TTL            int64
}

func NewLLDPModel(output gjson.Result) Model {

	var m Model

	m.RemoteName = output.Get("sys_name").ClonedString()
	m.RemotePlatform = output.Get("sys_desc").ClonedString()
	m.ChassisID = output.Get("chassis_id").ClonedString()
	m.LocalPort = output.Get("l_port_id").ClonedString()
	m.TTL = output.Get("ttl").Int()
	m.RemotePort = output.Get("port_id").ClonedString()
	m.RemoteDesc = output.Get("port_desc").ClonedString()
	m.Capabilities = lldpCapabilities(output.Get("enabled_capability").String())

	if m.RemotePlatform == "null" {
		m.RemotePlatform = ""
	}
	if m.RemoteName == "null" {
		m.RemoteName = ""
	}
	if m.RemoteDesc == "null" {
		m.RemoteDesc = ""
	}

	return m
}

func lldpCapabilityName(c byte) string {
	switch c {
	case 'R':
		return "Router"
	case 'B':
		return "Bridge"
	case 'T':
		return "Telephone"
	case 'C':
		return "DOCSIS Cable Device"
	case 'W':
		return "WLAN Access Point"
	case 'P':
		return "Repeater"
	case 'S':
		return "Station"
	case 'O':
		return "Other"
	default:
		return ""
	}
}

func isUpperAlpha(s string) bool {
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return s != ""
}

func lldpCapabilities(capStr string) []string {
	// show lldp neighbors detail
	// Nexus: "B, R"; MDS: "BR"
	// Capability codes:
	//  (R) Router, (B) Bridge, (T) Telephone, (C) DOCSIS Cable Device
	//  (W) WLAN Access Point, (P) Repeater, (S) Station, (O) Other
	var capabilities []string

	for split := range strings.SplitSeq(capStr, ",") {
		token := strings.TrimSpace(split)
		if token == "" {
			continue
		}

		if !isUpperAlpha(token) {
			capabilities = append(capabilities, fmt.Sprintf("Unknown (%s)", token))
			continue
		}

		// Cisco MDS concatenates single-letter capability codes without commas, e.g. "BR"
		for i := range len(token) {
			if name := lldpCapabilityName(token[i]); name != "" {
				capabilities = append(capabilities, name)
			} else {
				capabilities = append(capabilities, fmt.Sprintf("Unknown (%c)", token[i]))
			}
		}
	}

	slices.Sort(capabilities)

	return slices.Compact(capabilities)
}
