package optic

import (
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"math"
	"strconv"
	"strings"
)

const (
	rx = "rx"
	tx = "tx"
)

var metrics = []string{
	rx,
	tx,
}

type Optic struct {
	*plugin.AbstractPlugin
	matrix         *matrix.Matrix
	client         *rest.Client
	templateObject string // object name from the template
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &Optic{AbstractPlugin: p}
}

func (o *Optic) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = o.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(o.ParentParams), o.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	o.client = client
	o.templateObject = o.ParentParams.GetChildContentS("object")

	o.matrix = matrix.New(o.Parent+o.templateObject, o.templateObject, o.templateObject)
	if err := o.matrix.NewMetricsFloat64(metrics...); err != nil {
		return fmt.Errorf("error while initializing matrix: %w", err)
	}

	return nil
}

func (o *Optic) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	data := dataMap[o.Object]
	o.client.Metadata.Reset()

	o.matrix.PurgeInstances()
	o.matrix.Reset()

	o.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	command := o.ParentParams.GetChildContentS("query")
	output, err := o.client.CLIShowArray(command)

	if err != nil {
		return nil, nil, fmt.Errorf("failed to fetch data: %w", err)
	}

	o.parseOptic(output, o.matrix)

	o.client.Metadata.NumCalls.Store(1)
	o.client.Metadata.BytesRx.Store(uint64(len(output.Raw)))
	o.client.Metadata.PluginInstances.Store(uint64(len(o.matrix.GetInstances())))

	return []*matrix.Matrix{o.matrix}, o.client.Metadata, nil
}

func (o *Optic) parseOptic(output gjson.Result, opticMat *matrix.Matrix) {
	const (
		rowQuery    = "output.body.TABLE_interface.ROW_interface"
		mdsRowQuery = "output.body.TABLE_interface_trans.ROW_interface_trans" // Cisco MDS
	)

	rows := output.Get(rowQuery)
	if !rows.Exists() {
		rows = output.Get(mdsRowQuery)
	}

	if !rows.Exists() {
		o.SLogger.Warn("Unable to parse optics because rows are missing", slog.Any("queries", []string{rowQuery, mdsRowQuery}))
		return
	}

	rxMetric := opticMat.MustGetMetric(rx)
	txMetric := opticMat.MustGetMetric(tx)

	rest.ForEachRow(rows, func(value gjson.Result) bool {
		model := NewOpticModel(value)
		if model.Name == "" {
			return true
		}

		instance, err := opticMat.NewInstance(model.Name)
		if err != nil {
			o.SLogger.Warn("Failed to create instance", slog.String("key", model.Name))
			return true
		}

		instance.SetLabel("interface", model.Name)
		if model.HasRx {
			rxMetric.SetValueFloat64(instance, model.RxPower)
		}
		if model.HasTx {
			txMetric.SetValueFloat64(instance, model.TxPower)
		}
		return true
	})
}

type Model struct {
	Name    string
	RxPower float64
	TxPower float64
	HasRx   bool
	HasTx   bool
}

func NewOpticModel(output gjson.Result) Model {
	nameResult := output.Get("interface")
	reading := output

	if !nameResult.Exists() {
		// Cisco MDS uses interface_sfp, nests the readings under TABLE_calib, and reports them with units, e.g. "-0.37 dBm".
		// A port without an SFP has no TABLE_calibration and returns an empty model.
		nameResult = output.Get("interface_sfp")
		reading = firstRow(output.Get("TABLE_calib.ROW_calib"))
		reading = firstRow(reading.Get("TABLE_calibration.ROW_calibration"))
		reading = firstRow(reading.Get("TABLE_detail.ROW_detail"))
	} else if list := output.Get("TABLE_lane.ROW_lane"); list.Exists() {
		// NX-API version 7.X returns optics data inline while later versions return a nested structure under TABLE_lane.ROW_lane
		reading = firstRow(list)
	}

	rxPower, hasRx := dBm(reading.Get("rx_pwr").String())
	txPower, hasTx := dBm(reading.Get("tx_pwr").String())
	if !hasRx && !hasTx {
		return Model{}
	}

	return Model{
		Name:    strings.Clone(strings.TrimSpace(nameResult.String())),
		RxPower: rxPower,
		TxPower: txPower,
		HasRx:   hasRx,
		HasTx:   hasTx,
	}
}

// firstRow returns the first row of a ROW_ value. NX-API returns a ROW_ value as an
// object when there is one row and as an array when there are more, or always as an
// array with cli_show_array.
func firstRow(row gjson.Result) gjson.Result {
	if row.IsArray() {
		return row.Get("0")
	}
	return row
}

// dBm parses an optic power reading such as "-0.37 dBm" or "-2.29".
// Missing or non-numeric strings such as "" or "N/A" return false so they are not exported as 0 dBm (1 mW).
func dBm(s string) (float64, bool) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "dBm"))
	if trimmed == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}
