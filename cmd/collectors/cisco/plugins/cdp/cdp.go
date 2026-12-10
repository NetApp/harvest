package cdp

import (
	"cmp"
	"context"
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"slices"
	"strings"
)

const (
	labels = "labels"
)

type CDP struct {
	*plugin.AbstractPlugin
	matrix         *matrix.Matrix
	client         *rest.Client
	templateObject string // object name from the template
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &CDP{AbstractPlugin: p}
}

func (c *CDP) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = c.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(c.ParentParams), c.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	c.client = client
	c.templateObject = c.ParentParams.GetChildContentS("object")

	c.matrix = matrix.New(c.Parent+c.templateObject, c.templateObject, c.templateObject)
	if _, err := c.matrix.GetOrCreateMetric(labels); err != nil {
		return fmt.Errorf("error while creating metric %s: %w", labels, err)
	}

	return nil
}

func (c *CDP) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	data := dataMap[c.Object]
	c.client.Metadata.Reset()

	c.matrix.PurgeInstances()
	c.matrix.Reset()

	c.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	command := c.ParentParams.GetChildContentS("query")
	output, err := c.client.CLIShowArray(command)

	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch data: %w", err)
	}

	c.parseCDP(output, c.matrix)

	c.client.Metadata.NumCalls.Store(1)
	c.client.Metadata.BytesRx.Store(uint64(len(output.Raw)))
	c.client.Metadata.PluginInstances.Store(uint64(len(c.matrix.GetInstances())))

	return []*matrix.Matrix{c.matrix}, c.client.Metadata, nil
}

func (c *CDP) parseCDP(output gjson.Result, mat *matrix.Matrix) {
	const rowQuery = "output.body.TABLE_cdp_neighbor_detail_info.ROW_cdp_neighbor_detail_info"

	rows := output.Get(rowQuery)
	if !rows.Exists() {
		// The command succeeded, so a body without the neighbor table means the switch has no CDP neighbors,
		// e.g. a Cisco MDS switch whose only CDP-capable port is mgmt0.
		if c.SLogger.Enabled(context.Background(), slog.LevelDebug) {
			c.SLogger.Debug(
				"No CDP neighbors",
				slog.String("query", rowQuery),
				slog.Any("bodyKeys", rest.BodyKeys(output.Get("output.body"))),
			)
		}
		return
	}

	labelsMetric := mat.MustGetMetric(labels)
	localPlatform := c.client.Remote().Serial

	rest.ForEachRow(rows, func(value gjson.Result) bool {
		model := NewCDPModel(value)
		instanceKey := model.RemoteName + "-" + model.RemotePort + "-" + model.LocalPort
		instance, err := mat.NewInstance(instanceKey)
		if err != nil {
			c.SLogger.Warn("Failed to create cdp instance", slog.String("key", instanceKey))
			return true
		}

		instance.SetLabel("capabilities", strings.Join(model.Capabilities, ","))
		instance.SetLabel("local_interface_mac", model.LocalInterfaceMAC)
		instance.SetLabel("local_platform", localPlatform)
		instance.SetLabel("local_port", model.LocalPort)
		instance.SetLabel("remote_interface_mac", model.RemoteInterfaceMAC)
		instance.SetLabel("remote_name", model.RemoteName)
		instance.SetLabel("remote_platform", model.RemotePlatform)
		instance.SetLabel("remote_port", model.RemotePort)
		instance.SetLabel("remote_version", model.RemoteVersion)

		labelsMetric.SetValueFloat64(instance, 1.0)
		return true
	})
}

type Model struct {
	Capabilities       []string
	RemoteName         string
	LocalInterfaceMAC  string
	RemotePlatform     string
	LocalPort          string
	RemoteInterfaceMAC string
	TTL                int64
	RemoteVersion      string
	RemotePort         string
}

func NewCDPModel(output gjson.Result) Model {

	var m Model

	m.RemoteName = output.Get("device_id").ClonedString()
	m.RemotePlatform = output.Get("platform_id").ClonedString()
	m.RemotePort = output.Get("port_id").ClonedString()
	// Cisco MDS uses interface instead of intf_id
	m.LocalPort = strings.Clone(cmp.Or(output.Get("intf_id").String(), output.Get("interface").String()))
	m.TTL = output.Get("ttl").Int()
	m.RemoteVersion = output.Get("version").ClonedString()
	m.LocalInterfaceMAC = output.Get("local_intf_mac").ClonedString()
	m.RemoteInterfaceMAC = output.Get("remote_intf_mac").ClonedString()

	rest.ForEachRow(output.Get("capability"), func(value gjson.Result) bool {
		m.Capabilities = append(m.Capabilities, value.ClonedString())
		return true
	})

	slices.Sort(m.Capabilities)

	return m
}
