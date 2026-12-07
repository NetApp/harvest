package networkinterface

import (
	"cmp"
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"strconv"
	"strings"
)

const (
	adminUp          = "admin_up"
	crcErrors        = "crc_errors"
	errorStatus      = "error_status"
	ethOutDiscard    = "eth_out_discards"
	receiveBroadcast = "receive_broadcast"
	receiveBytes     = "receive_bytes"
	receiveErrors    = "receive_errors"
	receiveMulticast = "receive_multicast"
	receiveDrops     = "receive_drops"
	transmitBytes    = "transmit_bytes"
	transmitErrors   = "transmit_errors"
	transmitDrops    = "transmit_drops"
	up               = "up"

	// Fibre Channel only (Cisco MDS)
	linkFailures            = "link_failures"
	operSpeed               = "oper_speed"                 // negotiated speed in bits per second
	receiveB2BCreditToZero  = "receive_b2b_credit_to_zero" //nolint:gosec // metric name, not a credential
	receiveFrames           = "receive_frames"
	receiveWait             = "receive_wait"
	signalLoss              = "signal_loss"
	syncLoss                = "sync_loss"
	transmitB2BCreditToZero = "transmit_b2b_credit_to_zero" //nolint:gosec // metric name, not a credential
	transmitCreditLoss      = "transmit_credit_loss"
	transmitFrames          = "transmit_frames"
	transmitTimeoutDiscards = "transmit_timeout_discards"
	transmitWait            = "transmit_wait"
)

var metrics = []string{
	adminUp,
	crcErrors,
	errorStatus,
	ethOutDiscard,
	linkFailures,
	operSpeed,
	receiveB2BCreditToZero,
	receiveBroadcast,
	receiveBytes,
	receiveErrors,
	receiveDrops,
	receiveFrames,
	receiveMulticast,
	receiveWait,
	signalLoss,
	syncLoss,
	transmitB2BCreditToZero,
	transmitBytes,
	transmitCreditLoss,
	transmitErrors,
	transmitDrops,
	transmitFrames,
	transmitTimeoutDiscards,
	transmitWait,
	up,
}

// fcCounterKeys maps MDS `show interface` JSON keys to Harvest metric names.
var fcCounterKeys = map[string]string{
	"rx_b2b_credit_to_zero": receiveB2BCreditToZero,
	"rx_bytes":              receiveBytes,
	"rx_discard_frames":     receiveDrops,
	"rx_error_frames":       receiveErrors,
	"rx_frames":             receiveFrames,
	"rx_invalid_crc":        crcErrors,
	"rx_link_faliures":      linkFailures, //nolint:misspell // Cisco spells the key rx_link_faliures
	"rx_link_failures":      linkFailures,
	"rx_signal_loss":        signalLoss,
	"rx_sync_loss":          syncLoss,
	"rxwait":                receiveWait,
	"tx_b2b_credit_to_zero": transmitB2BCreditToZero,
	"tx_bytes":              transmitBytes,
	"tx_credit_loss":        transmitCreditLoss,
	"tx_discard_frames":     transmitDrops,
	"tx_error_frames":       transmitErrors,
	"tx_frames":             transmitFrames,
	"tx_timeout_discards":   transmitTimeoutDiscards,
	"txwait":                transmitWait,
}

type Interface struct {
	*plugin.AbstractPlugin
	matrix         *matrix.Matrix
	client         *rest.Client
	templateObject string // object name from the template
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &Interface{AbstractPlugin: p}
}

func (i *Interface) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = i.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(i.ParentParams), i.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	i.client = client
	i.templateObject = i.ParentParams.GetChildContentS("object")

	i.matrix = matrix.New(i.Parent+i.templateObject, i.templateObject, i.templateObject)
	if err := i.matrix.NewMetricsFloat64(metrics...); err != nil {
		return fmt.Errorf("error while initializing matrix: %w", err)
	}

	return nil
}

func (i *Interface) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	data := dataMap[i.Object]
	i.client.Metadata.Reset()

	i.matrix.PurgeInstances()
	i.matrix.Reset()

	i.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	command := i.ParentParams.GetChildContentS("query")
	output, err := i.client.CLIShowArray(command)

	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch data: %w", err)
	}

	i.parseInterface(output, i.matrix)

	i.client.Metadata.NumCalls.Store(1)
	i.client.Metadata.BytesRx.Store(uint64(len(output.Raw)))
	i.client.Metadata.PluginInstances.Store(uint64(len(i.matrix.GetInstances())))

	return []*matrix.Matrix{i.matrix}, i.client.Metadata, nil
}

func (i *Interface) parseInterface(output gjson.Result, envMat *matrix.Matrix) {
	const rowQuery = "output.body.TABLE_interface.ROW_interface"

	crcErrorsMetric := envMat.MustGetMetric(crcErrors)
	ethOutDiscardMetric := envMat.MustGetMetric(ethOutDiscard)
	receiveBytesMetric := envMat.MustGetMetric(receiveBytes)
	receiveErrorsMetric := envMat.MustGetMetric(receiveErrors)
	transmitBytesMetric := envMat.MustGetMetric(transmitBytes)
	transmitErrorsMetric := envMat.MustGetMetric(transmitErrors)
	receiveMulticastMetric := envMat.MustGetMetric(receiveMulticast)
	receiveBroadcastMetric := envMat.MustGetMetric(receiveBroadcast)
	receiveDropsMetric := envMat.MustGetMetric(receiveDrops)
	transmitDropsMetric := envMat.MustGetMetric(transmitDrops)
	adminUpMetric := envMat.MustGetMetric(adminUp)
	upMetric := envMat.MustGetMetric(up)
	errorStatusMetric := envMat.MustGetMetric(errorStatus)

	fcMetrics := make(map[string]*matrix.Metric, len(fcCounterKeys))
	for jsonKey, metricName := range fcCounterKeys {
		fcMetrics[jsonKey] = envMat.MustGetMetric(metricName)
	}
	operSpeedMetric := envMat.MustGetMetric(operSpeed)

	// MDS switches with SAN port-channels serialize TABLE_interface as a JSON array of
	// tables ([{ROW_interface: [...fc...]}, {ROW_interface: [...port-channels...]}]).
	hasRows := false
	rest.ForEachRow(output.Get("output.body.TABLE_interface"), func(table gjson.Result) bool {
		rest.ForEachRow(table.Get("ROW_interface"), func(value gjson.Result) bool {
			hasRows = true
			stateRes := value.Get("state")
			if !stateRes.Exists() {
				// Cisco MDS Fibre Channel ports report oper_port_state instead of Ethernet state
				if operState := value.Get("oper_port_state"); operState.Exists() {
					i.parseFCInterface(value, operState.String(), envMat, operSpeedMetric, fcMetrics)
					return true
				}
			}

			interfaceName := value.Get("interface").ClonedString()
			macAddr := value.Get("eth_hw_addr").ClonedString()
			// Cisco 5K uses eth_hw_desc instead of desc
			desc := cleanDescription(cmp.Or(value.Get("desc").String(), value.Get("eth_hw_desc").String()))
			ethSpeed := value.Get("eth_speed").ClonedString()
			adminState := value.Get("admin_state").String()
			state := stateRes.String()

			ethInBytes := value.Get("eth_inbytes").Float()
			ethOutBytes := value.Get("eth_outbytes").Float()
			ethInErrors := value.Get("eth_inerr").Float()
			ethOutErrors := value.Get("eth_outerr").Float()
			ethInMcast := value.Get("eth_inmcast").Float()
			ethInBcast := value.Get("eth_inbcast").Float()
			ethCrcErrors := value.Get("eth_crc").Float()
			ethInDrops := value.Get("eth_in_ifdown_drops").Float()
			ethOutDrops := value.Get("eth_out_drops").Float()
			ethOutDiscards := value.Get("eth_outdiscard").Float()
			ethClearCounters := value.Get("eth_clear_counters").String()

			instanceKey := interfaceName + "_" + macAddr

			instance, err := envMat.NewInstance(instanceKey)
			if err != nil {
				i.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
				return true
			}

			instance.SetLabel("interface", interfaceName)
			instance.SetLabel("mac", macAddr)
			instance.SetLabel("description", desc)
			instance.SetLabel("speed", ethSpeed)

			crcErrorsMetric.SetValueFloat64(instance, ethCrcErrors)
			ethOutDiscardMetric.SetValueFloat64(instance, ethOutDiscards)
			receiveBytesMetric.SetValueFloat64(instance, ethInBytes)
			receiveErrorsMetric.SetValueFloat64(instance, ethInErrors)
			transmitBytesMetric.SetValueFloat64(instance, ethOutBytes)
			transmitErrorsMetric.SetValueFloat64(instance, ethOutErrors)
			receiveMulticastMetric.SetValueFloat64(instance, ethInMcast)
			receiveBroadcastMetric.SetValueFloat64(instance, ethInBcast)
			receiveDropsMetric.SetValueFloat64(instance, ethInDrops)
			transmitDropsMetric.SetValueFloat64(instance, ethOutDrops)

			if adminState == "up" {
				adminUpMetric.SetValueFloat64(instance, 1)
			} else {
				adminUpMetric.SetValueFloat64(instance, 0)
			}

			if state == "up" {
				upMetric.SetValueFloat64(instance, 1)
			} else {
				upMetric.SetValueFloat64(instance, 0)
			}

			if adminState != state {
				errorStatusMetric.SetValueFloat64(instance, 1)
			} else {
				errorStatusMetric.SetValueFloat64(instance, 0)
			}

			spuriousZero := ethClearCounters == "never" && (ethInBytes == 0 || ethOutBytes == 0)

			if spuriousZero {
				instance.SetExportable(false)
				i.SLogger.Warn(
					"Skipping invalid zero samples",
					slog.String("interface", interfaceName),
					slog.Float64("eth_inbytes", ethInBytes),
					slog.Float64("eth_outbytes", ethOutBytes),
					slog.String("eth_clear_counters", ethClearCounters),
				)
			}
			return true
		})
		return true
	})

	if !hasRows {
		i.SLogger.Warn("Unable to parse interfaces because rows are missing", slog.String("query", rowQuery))
	}
}

// parseFCInterface parses a Cisco MDS Fibre Channel port from `show interface`.
// MDS does not report an FC port's admin state (a port without an SFP reports
// "SFP not present" whether it is shut or not), so admin_up and error_status are
// left unset for FC ports instead of guessing.
func (i *Interface) parseFCInterface(
	value gjson.Result,
	operState string,
	mat *matrix.Matrix,
	operSpeedMetric *matrix.Metric,
	fcMetrics map[string]*matrix.Metric,
) {
	interfaceName := value.Get("interface").ClonedString()
	portWWN := value.Get("port_wwn").ClonedString()

	instanceKey := interfaceName + "_" + portWWN
	instance, err := mat.NewInstance(instanceKey)
	if err != nil {
		i.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
		return
	}

	// Keep only static port labels here, so a link going down or coming up does not split counter
	// series. Dynamic link-login attributes (peer WWN, port type/role) live on cisco_fc_neighbor_labels.
	// The negotiated speed is the oper_speed metric, not a label: MDS omits it while a link is down.
	instance.SetLabel("interface", interfaceName)
	instance.SetLabel("mac", "")
	instance.SetLabel("description", cleanDescription(value.Get("description").String()))
	instance.SetLabel("port_wwn", portWWN)
	instance.SetLabel("vsan", value.Get("port_vsan").ClonedString())

	if bps, ok := speedBitsPerSecond(value.Get("oper_speed").String()); ok {
		operSpeedMetric.SetValueFloat64(instance, bps)
	}

	isUp := 0.0
	// Active FC ISL trunks (TE/TF/TNP ports and trunking SAN port-channels) report "trunking" instead of "up".
	if strings.EqualFold(operState, "up") || strings.EqualFold(operState, "trunking") {
		isUp = 1
	}
	mat.MustGetMetric(up).SetValueFloat64(instance, isUp)

	value.ForEach(func(k, v gjson.Result) bool {
		if m, ok := fcMetrics[k.String()]; ok {
			m.SetValueFloat64(instance, v.Float())
		}
		return true
	})
}

func cleanDescription(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, `"`)
	s = strings.TrimSuffix(s, `"`)
	return strings.Clone(strings.TrimSpace(s))
}

// speedBitsPerSecond parses an MDS port speed such as "32 Gbps" or "800 Mbps" into bits per second.
// It returns false for a missing or unrecognized speed, e.g. while the link is down.
func speedBitsPerSecond(s string) (float64, bool) {
	value, unit, ok := strings.Cut(strings.TrimSpace(s), " ")
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(value, 64)
	if err != nil || f <= 0 {
		return 0, false
	}
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "gbps":
		return f * 1e9, true
	case "mbps":
		return f * 1e6, true
	default:
		return 0, false
	}
}
