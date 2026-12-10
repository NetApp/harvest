package environment

import (
	"github.com/google/go-cmp/cmp"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"os"
	"testing"
)

func TestNewPowerModel(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  PowerModel
	}{
		{
			name:  "3000 series",
			input: "NX3132V_9.3.10-show-environment.json",
			want: PowerModel{
				PowerSupplies: []PowerSupply{
					{Num: "1", Model: "N2200-PAC-400W", Status: "ok", ActualIn: 396},
					{Num: "2", Model: "N2200-PAC-400W", Status: "ok", ActualIn: 396},
				},
				TotalPowerDraw: 348,
				RedunMode:      "Redundant",
				OperationMode:  "Redundant",
			},
		}, {
			name:  "9000 series",
			input: "N9K-C9336C-FX2_10.2.3-show-environment.json",
			want: PowerModel{
				PowerSupplies: []PowerSupply{
					{Num: "1", Model: "NXA-PAC-1100W-PE2", Status: "ok", ActualIn: 128, ActualOut: 112, TotalCapacity: 1100, ReportsDraw: true},
					{Num: "2", Model: "NXA-PAC-1100W-PE2", Status: "ok", ActualIn: 148, ActualOut: 132, TotalCapacity: 1100, ReportsDraw: true},
				},
				TotalPowerDraw: 244,
				RedunMode:      "PS-Redundant",
				OperationMode:  "PS-Redundant",
			},
		}, {
			name:  "MDS",
			input: "MDS-9148V_9.4.5-show-environment.json",
			want: PowerModel{
				PowerSupplies: []PowerSupply{
					{Num: "1", Model: "DS-CAC-500W-E", Status: "ok", ActualIn: 100, ActualOut: 91.5, TotalCapacity: 500, ReportsDraw: true},
					{Num: "2", Model: "DS-CAC-500W-E", Status: "ok", ActualIn: 108, ActualOut: 98.75, TotalCapacity: 500, ReportsDraw: true},
				},
				TotalPowerDraw: 190,
				RedunMode:      "Redundant",
				OperationMode:  "Redundant",
			},
		}, {
			name:  "MDS without actual power draw",
			input: "MDS-9132T_9.4.3-show-environment.json",
			want: PowerModel{
				PowerSupplies: []PowerSupply{
					{Num: "1", Model: "DS-CAC-650W-E", Status: "ok", TotalCapacity: 650},
					{Num: "2", Model: "DS-CAC-650W-E", Status: "ok", TotalCapacity: 650},
				},
				RedunMode:     "Redundant",
				OperationMode: "Redundant",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Read the file from the testdata directory
			data, err := os.ReadFile("testdata/" + tt.input)
			assert.Nil(t, err)
			got := NewPowerModel(gjson.ParseBytes(data), slog.Default())
			assert.Equal(t, cmp.Diff(tt.want, got), "")
		})
	}
}

func TestFanSpeed(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  FanModel
	}{
		{
			name:  "3000 series",
			input: "NX3132V_9.3.10-show-environment-detail.json",
			want: FanModel{
				Fans: []*FanData{
					{Name: "Fan1(sys_fan1)", Model: "NXA-FAN-30CFM-F", Speed: 83, TrayFanNum: "fan1", Status: "ok"},
					{Name: "Fan1(sys_fan1)", Model: "NXA-FAN-30CFM-F", Speed: 64, TrayFanNum: "fan2", Status: "ok"},
					{Name: "Fan2(sys_fan2)", Model: "NXA-FAN-30CFM-F", Speed: 84, TrayFanNum: "fan1", Status: "ok"},
					{Name: "Fan2(sys_fan2)", Model: "NXA-FAN-30CFM-F", Speed: 64, TrayFanNum: "fan2", Status: "ok"},
					{Name: "Fan3(sys_fan3)", Model: "NXA-FAN-30CFM-F", Speed: 88, TrayFanNum: "fan1", Status: "ok"},
					{Name: "Fan3(sys_fan3)", Model: "NXA-FAN-30CFM-F", Speed: 62, TrayFanNum: "fan2", Status: "ok"},
					{Name: "Fan4(sys_fan4)", Model: "NXA-FAN-30CFM-F", Speed: 83, TrayFanNum: "fan1", Status: "ok"},
					{Name: "Fan4(sys_fan4)", Model: "NXA-FAN-30CFM-F", Speed: 63, TrayFanNum: "fan2", Status: "ok"},
					{Name: "Fan_in_PS1", Model: "--", Speed: -1, Status: "ok"},
					{Name: "Fan_in_PS2", Model: "--", Speed: -1, Status: "shutdown"},
				},
			},
		},
		{
			// MDS has no fan trays with a speed percentage, so fans come from the info rows only
			name:  "MDS",
			input: "MDS-9148V_9.4.5-show-environment-fan-detail.json",
			want: FanModel{
				Fans: []*FanData{
					{Name: "ChassisFan1", Model: "FAN Module 1", Speed: -1, Status: "ok"},
					{Name: "ChassisFan2", Model: "FAN Module 2", Speed: -1, Status: "ok"},
					{Name: "ChassisFan3", Model: "FAN Module 3", Speed: -1, Status: "ok"},
					{Name: "ChassisFan4", Model: "FAN Module 4", Speed: -1, Status: "ok"},
					{Name: "Fan_in_PS1", Model: "--", Speed: -1, Status: "ok"},
					{Name: "Fan_in_PS2", Model: "--", Speed: -1, Status: "ok"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Read the file from the testdata directory
			data, err := os.ReadFile("testdata/" + tt.input)
			assert.Nil(t, err)
			got := NewFanModel(gjson.ParseBytes(data), slog.Default())
			diff1 := cmp.Diff(got, tt.want)
			assert.Equal(t, diff1, "")
		})
	}
}

func newTestEnvironment(t *testing.T) (*Environment, *matrix.Matrix) {
	t.Helper()
	e := &Environment{AbstractPlugin: plugin.New("cisco_environment", options.New(), nil, nil, "cisco_environment", nil)}
	e.SLogger = slog.Default()
	m := matrix.New("cisco_environment", "cisco_environment", "cisco_environment")
	assert.Nil(t, m.NewMetricsFloat64(metrics...))
	return e, m
}

func assertSensorTemps(t *testing.T, m *matrix.Matrix, want map[string]string) {
	t.Helper()
	for sensor, temp := range want {
		inst := m.GetInstance(sensor)
		assert.NotNil(t, inst)
		got, ok := m.GetMetric("sensor_temp").GetValueString(inst)
		assert.True(t, ok)
		assert.Equal(t, got, temp)
	}
}

func TestParsePower_MDSWithoutActualDraw(t *testing.T) {
	data, err := os.ReadFile("testdata/MDS-9132T_9.4.3-show-environment.json")
	assert.Nil(t, err)

	e, m := newTestEnvironment(t)
	e.parsePower(gjson.ParseBytes(data), m)

	for _, key := range []string{"1_DS-CAC-650W-E", "2_DS-CAC-650W-E"} {
		inst := m.GetInstance(key)
		assert.NotNil(t, inst)

		up, ok := m.GetMetric("power_up").GetValueFloat64(inst)
		assert.True(t, ok)
		assert.Equal(t, up, 1.0)

		capacity, ok := m.GetMetric("power_capacity").GetValueFloat64(inst)
		assert.True(t, ok)
		assert.Equal(t, capacity, 650.0)

		_, ok = m.GetMetric("power_in").GetValueFloat64(inst)
		assert.False(t, ok)
		_, ok = m.GetMetric("power_out").GetValueFloat64(inst)
		assert.False(t, ok)
	}
}

func TestParsePower_NexusWithoutActualDrawExportsNoCapacity(t *testing.T) {
	// A Nexus 9000 power supply with no output, e.g. one that is shut down, exports only power_up
	raw := `{"powersup": {"TABLE_psinfo": {"ROW_psinfo": {"psnum": 2, "psmodel": "NXA-PAC-1100W-PE2",
		"actual_out": "0 W", "actual_input": "0 W", "tot_capa": "1100 W", "ps_status": "Shutdown"}}}}`

	e, m := newTestEnvironment(t)
	e.parsePower(gjson.Parse(raw), m)

	inst := m.GetInstance("2_NXA-PAC-1100W-PE2")
	assert.NotNil(t, inst)
	up, ok := m.GetMetric("power_up").GetValueFloat64(inst)
	assert.True(t, ok)
	assert.Equal(t, up, 0.0)
	for _, metric := range []string{"power_capacity", "power_in", "power_out"} {
		_, ok = m.GetMetric(metric).GetValueFloat64(inst)
		assert.False(t, ok)
	}
}

func TestParsePower_MDSIdleSupplyExportsZeroDraw(t *testing.T) {
	// In a redundant pair one healthy MDS power supply can carry no load and report 0 W.
	// Its power_out must be 0, not missing, so the dashboard shows 0% usage instead of an empty cell.
	raw := `{"powersup": {"TABLE_ps_info": {"ROW_ps_info": [
		{"psnum": 1, "model": "DS-CAC-500W-E", "watts": "500.00", "actual_out": "90.25 W", "actual_input": "99.00 W", "status": "Ok"},
		{"psnum": 2, "model": "DS-CAC-500W-E", "watts": "500.00", "actual_out": "0.00 W", "actual_input": "0.00 W", "status": "Ok"}
	]}}}`

	e, m := newTestEnvironment(t)
	e.parsePower(gjson.Parse(raw), m)

	inst := m.GetInstance("2_DS-CAC-500W-E")
	assert.NotNil(t, inst)
	want := map[string]float64{"power_up": 1, "power_out": 0, "power_in": 0, "power_capacity": 500}
	for metric, wantVal := range want {
		got, ok := m.GetMetric(metric).GetValueFloat64(inst)
		assert.True(t, ok)
		assert.Equal(t, got, wantVal)
	}
}

func TestParseTemperature_MDS(t *testing.T) {
	data, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show-environment.json")
	assert.Nil(t, err)

	e, m := newTestEnvironment(t)
	e.parseTemperature(gjson.ParseBytes(data), m)

	want := map[string]string{
		"Intake1(s1)":  "27",
		"Intake2(s2)":  "28",
		"Outlet1(s3)":  "30",
		"Outlet2(s4)":  "34",
		"CPU(s5)":      "43",
		"IOSlice0(s6)": "65",
		"IOSlice1(s7)": "61",
	}
	assert.Equal(t, len(m.GetInstances()), len(want))
	assertSensorTemps(t, m, want)
}

func TestParseTemperature_ModularNexusKeepsSensorNames(t *testing.T) {
	// Modular Nexus switches report sensors from several modules in tempmod. Their sensor
	// labels must not gain the module prefix that MDS directors get, or existing series would be renamed.
	raw := `{
		"TABLE_tempinfo": {
			"ROW_tempinfo": [
				{"tempmod": "1", "sensor": "FRONT", "curtemp": "30"},
				{"tempmod": "22", "sensor": "BACK", "curtemp": "35"},
				{"tempmod": "23", "sensor": "CPU", "curtemp": "40"}
			]
		}
	}`

	e, m := newTestEnvironment(t)
	e.parseTemperature(gjson.Parse(raw), m)

	want := map[string]string{
		"FRONT": "30",
		"BACK":  "35",
		"CPU":   "40",
	}
	assert.Equal(t, len(m.GetInstances()), len(want))
	assertSensorTemps(t, m, want)
}

func TestMDSDirectorEnvironment(t *testing.T) {
	// Modular MDS 9700 directors use tot_capacity, ps_redun_mode/ps_oper_mode,
	// fandetails...speed = "41.18(0x69)", and repeat sensor names across modules.
	raw := `{
		"powersup": {
			"TABLE_ps_info": {
				"ROW_ps_info": [
					{"psnum": 1, "model": "DS-CAC97-3KW", "actual_out": "231 W", "actual_input": "287 W", "tot_capacity": "3000 W", "status": "Ok"},
					{"psnum": 2, "model": "DS-CAC97-3KW", "actual_out": "220 W", "actual_input": "267 W", "tot_capacity": "3000 W", "status": "Ok"}
				]
			},
			"power_summary": {
				"ps_redun_mode": "PS-Redundant",
				"ps_oper_mode": "PS-Redundant",
				"tot_pow_out_actual_draw": "451 W"
			}
		},
		"fandetails": {
			"TABLE_fan_zone_speed": {
				"ROW_fan_zone_speed": {"zone": 1, "speed": "41.18(0x69)"}
			}
		},
		"TABLE_temp_info": {
			"ROW_temp_info": [
				{"mod": "1", "sensor": "Crossbar0 (s1)", "cur_temp": "41"},
				{"mod": "2", "sensor": "Crossbar0 (s1)", "cur_temp": "40"},
				{"mod": "xbar-1", "sensor": "Crossbar1(s1)", "cur_temp": "37"},
				{"mod": "xbar-3", "sensor": "Crossbar1(s1)", "cur_temp": "36"}
			]
		}
	}`

	parsed := gjson.Parse(raw)
	gotPower := NewPowerModel(parsed, slog.Default())
	wantPower := PowerModel{
		PowerSupplies: []PowerSupply{
			{Num: "1", Model: "DS-CAC97-3KW", Status: "ok", ActualIn: 287, ActualOut: 231, TotalCapacity: 3000, ReportsDraw: true},
			{Num: "2", Model: "DS-CAC97-3KW", Status: "ok", ActualIn: 267, ActualOut: 220, TotalCapacity: 3000, ReportsDraw: true},
		},
		TotalPowerDraw: 451,
		RedunMode:      "PS-Redundant",
		OperationMode:  "PS-Redundant",
	}
	assert.Equal(t, cmp.Diff(wantPower, gotPower), "")

	e, m := newTestEnvironment(t)
	e.parseEnvironment(parsed, m)

	assertSensorTemps(t, m, map[string]string{
		"mod1_Crossbar0(s1)":   "41",
		"mod2_Crossbar0(s1)":   "40",
		"xbar-1_Crossbar1(s1)": "37",
		"xbar-3_Crossbar1(s1)": "36",
	})

	zoneInst := m.GetInstance("")
	assert.NotNil(t, zoneInst)
	zoneVal, ok := m.GetMetric("fan_zone_speed").GetValueString(zoneInst)
	assert.True(t, ok)
	assert.Equal(t, zoneVal, "41")
}
