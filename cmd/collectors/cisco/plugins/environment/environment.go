package environment

import (
	"cmp"
	"errors"
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"math"
	"strconv"
	"strings"
)

var metrics = []string{
	"fan_up",
	"fan_speed",
	"fan_zone_speed",
	"power_capacity",
	"power_in",
	"power_mode",
	"power_out",
	"power_up",
	"sensor_temp",
}

type Environment struct {
	*plugin.AbstractPlugin
	client         *rest.Client
	matrix         *matrix.Matrix
	templateObject string // object name from the template
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &Environment{AbstractPlugin: p}
}

func (e *Environment) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = e.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(e.ParentParams), e.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	e.client = client
	e.templateObject = e.ParentParams.GetChildContentS("object")

	e.matrix = matrix.New(e.Parent+e.templateObject, e.templateObject, e.templateObject)
	if err := e.matrix.NewMetricsFloat64(metrics...); err != nil {
		return fmt.Errorf("error while initializing matrix: %w", err)
	}

	return nil
}

func (e *Environment) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	data := dataMap[e.Object]
	e.client.Metadata.Reset()

	e.matrix.PurgeInstances()
	e.matrix.Reset()

	e.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	// The query names two commands, e.g. "show environment ; show environment fan detail".
	// Each is sent on its own, so a switch that rejects or fails one still reports the other.
	query := e.ParentParams.GetChildContentS("query")
	commands := rest.SplitCommands(query)
	if len(commands) != 2 {
		return nil, nil, fmt.Errorf("expected 2 commands in query %q, got %d", query, len(commands))
	}

	envOutput, envErr := e.fetch(commands[0])
	fanDetailsOutput, fanErr := e.fetch(commands[1])

	if envErr != nil && fanErr != nil {
		// Return the metadata too, so the poller records both requests
		return nil, e.client.Metadata, fmt.Errorf("failed to fetch data: %w", errors.Join(envErr, fanErr))
	}

	if envErr == nil {
		e.parseEnvironment(envOutput, e.matrix)
	} else {
		e.SLogger.Warn("Failed to fetch environment data; reporting fans only", slog.String("command", commands[0]), slogx.Err(envErr))
	}
	if fanErr == nil {
		e.parseFanDetails(fanDetailsOutput, e.matrix)
	} else {
		e.SLogger.Warn("Failed to fetch fan details; reporting the rest", slog.String("command", commands[1]), slogx.Err(fanErr))
	}

	e.client.Metadata.PluginInstances.Store(uint64(len(e.matrix.GetInstances())))

	return []*matrix.Matrix{e.matrix}, e.client.Metadata, nil
}

// fetch runs one command and returns its body, counting the request in the plugin's metadata.
func (e *Environment) fetch(command string) (gjson.Result, error) {
	output, err := e.client.CLIShow(command)
	e.client.Metadata.NumCalls.Add(1)
	if err != nil {
		return gjson.Result{}, err
	}
	e.client.Metadata.BytesRx.Add(uint64(len(output.Raw)))
	return output.Get("output.body"), nil
}

func (e *Environment) parseEnvironment(content gjson.Result, envMat *matrix.Matrix) {
	e.parseTemperature(content, envMat)
	e.parsePower(content, envMat)
	e.parseFanZoneSpeed(content, envMat)
}

func (e *Environment) parseTemperature(output gjson.Result, envMat *matrix.Matrix) {

	const (
		rowQuery    = "TABLE_tempinfo.ROW_tempinfo"
		mdsRowQuery = "TABLE_temp_info.ROW_temp_info" // Cisco MDS
	)

	rows := output.Get(rowQuery)
	isMDSRows := false
	if !rows.Exists() {
		rows = output.Get(mdsRowQuery)
		isMDSRows = true
	}

	if !rows.Exists() {
		e.SLogger.Warn("Unable to parse temperature because rows are missing", slog.Any("queries", []string{rowQuery, mdsRowQuery}))
		return
	}

	rowSlice := rows.Array()
	// Only MDS sensors get a module prefix. Nexus sensor names stay as they were, so the
	// sensor label, and the series history behind it, does not change on modular Nexus switches.
	multiModule := isMDSRows && hasMultipleTempModules(rowSlice)

	sensorTempMetric := envMat.MustGetMetric("sensor_temp")
	for _, value := range rowSlice {
		sensorName := strings.ReplaceAll(value.Get("sensor").ClonedString(), " ", "")
		if multiModule {
			if mod := tempModule(value); mod != "" {
				sensorName = mod + "_" + sensorName
			}
		}
		curTemp := strings.TrimSpace(cmp.Or(value.Get("curtemp").String(), value.Get("cur_temp").String()))

		instance, err := envMat.NewInstance(sensorName)
		if err != nil {
			e.SLogger.Warn("Failed to create instance", slog.String("key", sensorName))
			continue
		}

		instance.SetLabel("sensor", sensorName)

		if err := sensorTempMetric.SetValueString(instance, curTemp); err != nil {
			e.SLogger.Error(
				"Unable to set value on metric",
				slogx.Err(err),
				slog.String("metric", "sensor_temp"),
			)
		}
	}
}

func tempModule(row gjson.Result) string {
	mod := strings.TrimSpace(row.Get("mod").String()) // Cisco MDS
	if _, err := strconv.Atoi(mod); err == nil {
		return "mod" + mod
	}
	return mod
}

func hasMultipleTempModules(rows []gjson.Result) bool {
	var first string
	for _, r := range rows {
		mod := tempModule(r)
		if mod == "" {
			continue
		}
		if first == "" {
			first = mod
		} else if mod != first {
			return true
		}
	}
	return false
}

func (e *Environment) parseFanZoneSpeed(output gjson.Result, envMat *matrix.Matrix) {

	const (
		query3k  = "fandetails_3k.TABLE_fan_zone_speed.ROW_fan_zone_speed.speed"
		query9k  = "fandetails.TABLE_fan_zone_speed.ROW_fan_zone_speed.zonespeed"
		queryMDS = "fandetails.TABLE_fan_zone_speed.ROW_fan_zone_speed.speed" // Modular MDS 9700, e.g. "41.18(0x69)"
	)

	queries := []string{query3k, query9k, queryMDS}
	var fanSpeed gjson.Result
	for _, q := range queries {
		if fanSpeed = output.Get(q); fanSpeed.Exists() {
			break
		}
	}
	if !fanSpeed.Exists() {
		// Fixed 1RU Cisco MDS switches report per-fan RPM instead of a fan zone speed
		if !isMDS(output) {
			e.SLogger.Warn("Unable to parse fan speed because rows are missing", slog.Any("queries", queries))
		}
		return
	}

	fanZonePerc, err := parseZoneSpeedPercent(fanSpeed.String())
	if err != nil {
		e.SLogger.Warn("error parsing fan_zone_speed", slogx.Err(err), slog.String("zoneSpeed", fanSpeed.String()))
		return
	}

	instanceKey := ""
	instance, err := envMat.NewInstance(instanceKey)
	if err != nil {
		e.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
		return
	}

	fanZoneSpeedMetric := envMat.MustGetMetric("fan_zone_speed")
	fanZoneSpeedMetric.SetValueFloat64(instance, fanZonePerc)
}

// parseZoneSpeedPercent parses fan zone speeds such as "0x9a" or MDS 9700's "41.18(0x69)".
func parseZoneSpeedPercent(raw string) (float64, error) {
	s := raw
	if _, after, ok := strings.Cut(s, "("); ok {
		if inner, _, ok := strings.Cut(after, ")"); ok {
			s = inner
		}
	}
	s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	zoneSpeed, err := strconv.ParseInt(s, 16, 64)
	if err != nil {
		return 0, err
	}
	return math.Round(float64(zoneSpeed) / 255 * 100), nil
}

func (e *Environment) parsePower(output gjson.Result, envMat *matrix.Matrix) {
	model := NewPowerModel(output, e.SLogger)

	powerUpMetric := envMat.MustGetMetric("power_up")
	powerOutMetric := envMat.MustGetMetric("power_out")
	powerCapacityMetric := envMat.MustGetMetric("power_capacity")
	powerInMetric := envMat.MustGetMetric("power_in")
	mds := isMDS(output)

	for _, ps := range model.PowerSupplies {
		instanceKey := ps.Num + "_" + ps.Model

		instance, err := envMat.NewInstance(instanceKey)

		if err != nil {
			e.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
			continue
		}

		instance.SetLabel("status", ps.Status)
		instance.SetLabel("ps", ps.Num)
		instance.SetLabel("model", ps.Model)

		if ps.Status == "ok" {
			powerUpMetric.SetValueFloat64(instance, 1)
		} else {
			powerUpMetric.SetValueFloat64(instance, 0)
		}

		// Export the power readings whenever the supply reports a draw above 0 W.
		// A healthy supply can also report 0 W, e.g. the idle one of a redundant pair. Export that 0 so its usage reads 0%.
		// A supply that reports 0 W and is not ok, or a switch that does not report the draw, exports no power readings.
		if ps.ActualOut > 0 || (ps.ReportsDraw && ps.Status == "ok") {
			powerOutMetric.SetValueFloat64(instance, ps.ActualOut)
			powerCapacityMetric.SetValueFloat64(instance, ps.TotalCapacity)
			powerInMetric.SetValueFloat64(instance, ps.ActualIn)
		} else if mds && ps.TotalCapacity > 0 {
			// Some MDS models, e.g. the 9132T, report each power supply's rated capacity but not its actual draw
			powerCapacityMetric.SetValueFloat64(instance, ps.TotalCapacity)
		}
	}

	e.setRedundancyMode("configured", model.RedunMode, envMat)
	e.setRedundancyMode("operational", model.OperationMode, envMat)
}

func (e *Environment) setRedundancyMode(key string, mode string, envMat *matrix.Matrix) {
	instanceKey := key
	instance, err := envMat.NewInstance(instanceKey)
	if err != nil {
		e.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
		return
	}
	instance.SetLabel("item", key)
	instance.SetLabel("value", mode)
	powerModeMetric := envMat.MustGetMetric("power_mode")
	powerModeMetric.SetValueFloat64(instance, 1.0)
}

func (e *Environment) parseFanDetails(output gjson.Result, envMat *matrix.Matrix) {
	model := NewFanModel(output, e.SLogger)
	fanUpMetric := envMat.GetMetric("fan_up")
	fanSpeedMetric := envMat.GetMetric("fan_speed")

	for _, f := range model.Fans {
		instanceKey := f.Name + "-" + f.TrayFanNum
		instance, err := envMat.NewInstance(instanceKey)
		if err != nil {
			e.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
			continue
		}

		instance.SetLabel("name", f.Name)
		instance.SetLabel("model", f.Model)
		instance.SetLabel("status", f.Status)
		instance.SetLabel("fan_num", f.TrayFanNum)

		if f.Status == "ok" {
			fanUpMetric.SetValueFloat64(instance, 1)
		} else {
			fanUpMetric.SetValueFloat64(instance, 0)
		}

		if f.Speed < 0 {
			continue
		}

		fanSpeedMetric.SetValueFloat64(instance, float64(f.Speed))
	}
}

// PowerModel represents the power metrics of the device and is needed
// to normalize the differences we see between Cisco 3000 and 9000 switches.
// Cisco 3K switches include total power but do not include power for individual power supplies.
// Cisco 9K switches include both total power and individual power supplies.
// Each family of switches also uses different key names for the same data.
type PowerModel struct {
	PowerSupplies  []PowerSupply
	TotalPowerDraw float64
	RedunMode      string
	OperationMode  string
}

type FanModel struct {
	Fans []*FanData
}

type FanData struct {
	Name       string
	Model      string
	Speed      int    // Speed is a percentage value from 0 to 100. Default to -1 to indicate not set
	TrayFanNum string // TrayFanNum is the fan number in the tray, e.g. "fan1" or "fan2"
	Status     string
}

type PowerSupply struct {
	Num           string
	Model         string
	Status        string
	ActualOut     float64
	ActualIn      float64
	TotalCapacity float64
	ReportsDraw   bool // ReportsDraw is true when the switch reports actual_out, so a 0 ActualOut is a reading, not a missing value
}

func NewPowerModel(output gjson.Result, logger *slog.Logger) PowerModel {
	if output.Get("powersup.power_summary.ps_redun_mode_3k").Exists() {
		return newPowerModel3K(output, logger)
	}
	return newPowerModel9KOrMDS(output, logger)
}

// isMDS reports whether `show environment` output is from a Cisco MDS switch.
// MDS uses snake_case table names, e.g. TABLE_ps_info and TABLE_temp_info instead of TABLE_psinfo and TABLE_tempinfo.
func isMDS(output gjson.Result) bool {
	return output.Get("powersup.TABLE_ps_info").Exists() || output.Get("TABLE_temp_info").Exists()
}

func newPowerModel9KOrMDS(output gjson.Result, logger *slog.Logger) PowerModel {
	const (
		rowQuery    = "powersup.TABLE_psinfo.ROW_psinfo"
		mdsRowQuery = "powersup.TABLE_ps_info.ROW_ps_info" // Cisco MDS
	)

	rows := output.Get(rowQuery)
	if !rows.Exists() {
		rows = output.Get(mdsRowQuery)
	}
	if !rows.Exists() {
		logger.Warn("Unable to parse power because rows are missing", slog.Any("queries", []string{rowQuery, mdsRowQuery}))
		return PowerModel{}
	}

	var powerModel PowerModel
	rest.ForEachRow(rows, func(value gjson.Result) bool {
		powerModel.PowerSupplies = append(powerModel.PowerSupplies, PowerSupply{
			Num:           value.Get("psnum").ClonedString(),
			Model:         strings.Clone(cmp.Or(value.Get("psmodel").String(), value.Get("model").String())),
			Status:        strings.ToLower(strings.Clone(cmp.Or(value.Get("ps_status").String(), value.Get("status").String()))),
			ActualIn:      wattsToFloat(value.Get("actual_input").String(), logger),
			ActualOut:     wattsToFloat(value.Get("actual_out").String(), logger),
			TotalCapacity: wattsToFloat(cmp.Or(value.Get("tot_capa").String(), value.Get("watts").String(), value.Get("tot_capacity").String()), logger),
			ReportsDraw:   value.Get("actual_out").Exists(),
		})
		return true
	})

	summary := output.Get("powersup.power_summary")
	powerModel.TotalPowerDraw = wattsToFloat(summary.Get("tot_pow_out_actual_draw").String(), logger)
	powerModel.RedunMode = strings.Clone(cmp.Or(
		summary.Get("ps_redun_mode").String(),
		summary.Get("redundancy_mode").String(),
	))
	powerModel.OperationMode = strings.Clone(cmp.Or(
		summary.Get("ps_oper_mode").String(),
		summary.Get("redundancy_oper_mode").String(),
	))

	return powerModel
}

func wattsToFloat(out string, logger *slog.Logger) float64 {
	trimmed := strings.TrimSpace(strings.ReplaceAll(out, " W", ""))
	if trimmed != "" {
		actualPowerFloat, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			logger.Warn("Unable to parse actualOut", slogx.Err(err), slog.String("trimmed", trimmed))
		}

		return actualPowerFloat
	}

	return 0
}

func newPowerModel3K(output gjson.Result, logger *slog.Logger) PowerModel {

	var powerSupplies []PowerSupply
	powerModel := PowerModel{}

	rowQuery := "powersup.TABLE_psinfo.ROW_psinfo"

	rows := output.Get(rowQuery)

	if !rows.Exists() {
		logger.Warn("Unable to parse power because rows are missing", slog.String("query", rowQuery))
		return powerModel
	}

	for _, value := range rows.Array() {
		psNum := value.Get("psnum").ClonedString()
		psModel := value.Get("psmodel").ClonedString()
		psStatus := value.Get("ps_status_3k").ClonedString()
		actualIn := value.Get("watts").String()

		ps := PowerSupply{
			Num:      psNum,
			Model:    psModel,
			Status:   psStatus,
			ActualIn: wattsToFloat(actualIn, logger),
		}

		powerSupplies = append(powerSupplies, ps)
	}

	wattsRequested := output.Get("powersup.TABLE_mod_pow_info.ROW_mod_pow_info.watts_requested").String()
	powerModel.TotalPowerDraw = wattsToFloat(wattsRequested, logger)
	powerModel.RedunMode = output.Get("powersup.power_summary.ps_redun_mode_3k").ClonedString()
	powerModel.OperationMode = output.Get("powersup.power_summary.ps_redun_op_mode").ClonedString()
	powerModel.PowerSupplies = powerSupplies

	return powerModel
}

// NewFanModel creates a new FanModel from the provided output and logger.
// It parses the fan information and fan tray information to populate the FanModel.
// It supports both Cisco 3000 and 9000 series switches by checking the output structure
// and using the appropriate queries for each series.
// The FanModel contains a slice of FanData, which includes the fan name, status, model, and speed.
// If the output does not contain the expected data, it logs a warning and returns an empty FanModel.
// A quirk about the NX-API response is that the number of returned fan_info and fan_tray objects do not match.
// This is because the fan_info objects show a summary, while the fan_tray objects are for individual fans.
// e.g.
// show environment fan detail
// Fan:
// ---------------------------------------------------------------------------
// Fan             Model                Hw     Direction       Status
// ---------------------------------------------------------------------------
// Fan1(sys_fan1)  NXA-FAN-30CFM-F      --     back-to-front   Ok
// Fan2(sys_fan2)  NXA-FAN-30CFM-F      --     back-to-front   Ok
// Fan3(sys_fan3)  NXA-FAN-30CFM-F      --     back-to-front   Ok
// Fan4(sys_fan4)  NXA-FAN-30CFM-F      --     back-to-front   Ok
// Fan_in_PS1      --                   --     back-to-front   Ok
// Fan_in_PS2      --                   --     back-to-front   Ok
// Fan Zone Speed: Zone 1: 0x9a
// Fan Air Filter : NotSupported
// Fan:
// ------------------------------------------------------------------
// Fan Name          Fan Num   Fan Direction   Speed(%)  Speed(RPM)
// ------------------------------------------------------------------
// Fan1(sys_fan1)      fan1    back-to-front    85        10305
// Fan1(sys_fan1)      fan2    back-to-front    64        7219
// Fan2(sys_fan2)      fan1    back-to-front    86        10364
// Fan2(sys_fan2)      fan2    back-to-front    64        7277
// Fan3(sys_fan3)      fan1    back-to-front    84        10188
// Fan3(sys_fan3)      fan2    back-to-front    64        7200
// Fan4(sys_fan4)      fan1    back-to-front    83        10055
// Fan4(sys_fan4)      fan2    back-to-front    64        7190

func NewFanModel(output gjson.Result, logger *slog.Logger) FanModel {
	var (
		fanModel       FanModel
		fanInfoToModel map[string][]*FanData // Map to hold a slice of fan data by name, e.g. Fan1(sys_fan1) => []*FanData{FanData1, FanData2}
		infoQuery      string
		trayQuery      string
		fans           []*FanData
	)

	// Check if the output is from a 3000 or 9000 switch
	is3K := output.Get("fandetails_3k").Exists()

	const (
		fanInfoQuery3K = "fandetails_3k.TABLE_faninfo.ROW_faninfo"
		fanTrayQuery3K = "fandetails_3k.TABLE_fantray.ROW_fantray"
		fanInfoQuery9K = "fandetails.TABLE_faninfo.ROW_faninfo"
		fanTrayQuery9K = "fandetails.TABLE_fantray.ROW_fantray"
	)

	if is3K {
		infoQuery = fanInfoQuery3K
		trayQuery = fanTrayQuery3K
	} else {
		infoQuery = fanInfoQuery9K
		trayQuery = fanTrayQuery9K
	}

	// Parse the trays, add each fan to the fans slice, and the map of slices.
	// Then parse the fan info rows to update the fan with model and status.
	// Finally, add the missing rows that were not in the trays.
	// Trays are optional: Cisco MDS has no per-fan speed percentage, so its fans come from the info rows only.
	infoRows := output.Get(infoQuery)
	if !infoRows.Exists() {
		logger.Warn("Unable to parse fan info because rows are missing", slog.String("query", infoQuery))
		return fanModel
	}

	trayRows := output.Get(trayQuery).Array()
	if len(trayRows) > 0 {
		fanInfoToModel = make(map[string][]*FanData, len(trayRows))
	}

	for _, value := range trayRows {
		fanName := value.Get("fanname").ClonedString()
		fanSpeed := value.Get("fanperc").Int()
		numFans := len(fanInfoToModel[fanName]) + 1

		newFan := FanData{
			Name:       fanName,
			Speed:      int(fanSpeed),
			TrayFanNum: "fan" + strconv.Itoa(numFans), // e.g. "fan1", "fan2"
		}

		fanInfoToModel[fanName] = append(fanInfoToModel[fanName], &newFan)
		fans = append(fans, &newFan)
	}

	rest.ForEachRow(infoRows, func(value gjson.Result) bool {
		fanName := value.Get("fanname").ClonedString()
		fanStatus := strings.ToLower(value.Get("fanstatus").ClonedString())
		model := value.Get("fanmodel").ClonedString()

		// If fans already exists in the fanInfoToModel map, update their status and model
		if existingFans, exists := fanInfoToModel[fanName]; exists {
			for _, fan := range existingFans {
				fan.Status = fanStatus
				fan.Model = model
			}
		} else {
			newFan := FanData{
				Name:   fanName,
				Speed:  -1,
				Model:  model,
				Status: fanStatus,
			}
			fans = append(fans, &newFan)
		}
		return true
	})

	fanModel.Fans = fans

	return fanModel
}
