package networkinterface

import (
	"fmt"
	"github.com/google/go-cmp/cmp"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"os"
	"strconv"
	"testing"
)

func newTestInterface(t *testing.T) (*Interface, *matrix.Matrix) {
	t.Helper()
	i := &Interface{AbstractPlugin: plugin.New("cisco_interface", options.New(), nil, nil, "cisco_interface", nil)}
	i.SLogger = slog.Default()
	m := matrix.New(i.Parent+"cisco_interface", "cisco_interface", "cisco_interface")
	assert.Nil(t, m.NewMetricsFloat64(metrics...))
	i.matrix = m
	return i, m
}

func TestInterface_parseInterface(t *testing.T) {
	// Read the file from the testdata directory
	filename := "testdata/N9K-C9336C-FX2_10.2.4-show_interface.json"
	data, err := os.ReadFile(filename)
	assert.Nil(t, err)

	result := gjson.ParseBytes(data)

	i, m := newTestInterface(t)
	i.parseInterface(result, m)

	assert.Equal(t, len(m.GetInstances()), 3)

	type metricValue struct {
		metric string
		value  string
	}

	type wants struct {
		instance string
		metrics  []metricValue
	}

	// Define the expected instances and their metrics
	tests := []wants{
		{instance: "mgmt0_dead.beef.c1d0", metrics: []metricValue{
			{metric: adminUp, value: "1"},
			{metric: up, value: "0"},
		}},
		{instance: "Ethernet1/1_dead.beef.c1d8", metrics: []metricValue{
			{metric: adminUp, value: "1"},
			{metric: crcErrors, value: "0"},
			{metric: errorStatus, value: "0"},
			{metric: ethOutDiscard, value: "8"},
			{metric: receiveBroadcast, value: "705871"},
			{metric: receiveBytes, value: "65962757720684"},
			{metric: receiveErrors, value: "0"},
			{metric: receiveMulticast, value: "1027477"},
			{metric: receiveDrops, value: "0"},
			{metric: transmitBytes, value: "68349245749232"},
			{metric: transmitErrors, value: "0"},
			{metric: transmitDrops, value: "0"},
		}},
		{instance: "Ethernet1/2_dead.beef.c1dc", metrics: []metricValue{
			{metric: adminUp, value: "1"},
			{metric: receiveBytes, value: "68347824469373"},
			{metric: errorStatus, value: "0"},
		}},
	}

	for _, tt := range tests {
		assert.NotNil(t, m.GetInstance(tt.instance))

		for _, metric := range tt.metrics {
			name := tt.instance + "/" + metric.metric
			t.Run(name, func(t *testing.T) {
				valueString, b := m.GetMetric(metric.metric).GetValueString(m.GetInstance(tt.instance))

				assert.True(t, b)
				assert.Equal(t, valueString, metric.value)
			})
		}
	}
}

func TestInterface_ZeroHandling(t *testing.T) {
	type testCase struct {
		name           string
		clearCounters  string
		inBytes        float64
		outBytes       float64
		wantExportable bool
	}

	tests := []testCase{
		{
			name:           "never cleared, both zero bytes",
			clearCounters:  "never",
			inBytes:        0,
			outBytes:       0,
			wantExportable: false,
		},
		{
			name:           "never cleared, inBytes zero",
			clearCounters:  "never",
			inBytes:        0,
			outBytes:       100,
			wantExportable: false,
		},
		{
			name:           "never cleared, outBytes zero",
			clearCounters:  "never",
			inBytes:        100,
			outBytes:       0,
			wantExportable: false,
		},
		{
			name:           "never cleared, both non-zero bytes",
			clearCounters:  "never",
			inBytes:        100,
			outBytes:       100,
			wantExportable: true,
		},
		{
			name:           "cleared before, both zero bytes",
			clearCounters:  "Sun Jul 05 12:00:00 2020",
			inBytes:        0,
			outBytes:       0,
			wantExportable: true,
		},
		{
			name:           "cleared before, inBytes zero",
			clearCounters:  "Sun Jul 05 12:00:00 2020",
			inBytes:        0,
			outBytes:       100,
			wantExportable: true,
		},
		{
			name:           "cleared before, outBytes zero",
			clearCounters:  "Sun Jul 05 12:00:00 2020",
			inBytes:        100,
			outBytes:       0,
			wantExportable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jsonStr := fmt.Sprintf(`{
				"output": {
					"body": {
						"TABLE_interface": {
							"ROW_interface": [{
								"interface": "Ethernet1/1",
								"eth_hw_addr": "dead.beef.0001",
								"admin_state": "up",
								"state": "up",
								"eth_inbytes": %g,
								"eth_outbytes": %g,
								"eth_clear_counters": "%s"
							}]
						}
					}
				}
			}`, tt.inBytes, tt.outBytes, tt.clearCounters)

			result := gjson.Parse(jsonStr)

			i, m := newTestInterface(t)
			i.parseInterface(result, m)

			assert.Equal(t, len(m.GetInstances()), 1)

			instance := m.GetInstance("Ethernet1/1_dead.beef.0001")
			assert.NotNil(t, instance)
			assert.Equal(t, instance.IsExportable(), tt.wantExportable)
		})
	}
}

func TestInterface_parseMDS(t *testing.T) {
	data, err := os.ReadFile("testdata/MDS-9148V_9.4.5-show_interface.json")
	assert.Nil(t, err)

	i, m := newTestInterface(t)
	i.parseInterface(gjson.ParseBytes(data), m)

	assert.Equal(t, len(m.GetInstances()), 4)

	tests := []struct {
		instance string
		labels   map[string]string
		metrics  map[string]string
	}{
		{
			instance: "fc1/4_20:04:70:a9:de:ad:00:02",
			labels: map[string]string{
				"interface":   "fc1/4",
				"mac":         "",
				"description": "cluster1-01-p1",
				"port_wwn":    "20:04:70:a9:de:ad:00:02",
				"vsan":        "10",
			},
			metrics: map[string]string{
				up:                      "1",
				operSpeed:               "64000000000",
				receiveBytes:            "844978679761868",
				transmitBytes:           "194068784370220",
				receiveErrors:           "0",
				transmitErrors:          "0",
				receiveDrops:            "0",
				transmitDrops:           "0",
				crcErrors:               "0",
				receiveFrames:           "430133492627",
				transmitWait:            "9846",
				linkFailures:            "3",
				syncLoss:                "5",
				signalLoss:              "1",
				receiveB2BCreditToZero:  "5414006",
				transmitB2BCreditToZero: "3989",
			},
		},
		{
			instance: "fc1/48_20:30:70:a9:de:ad:00:02",
			labels: map[string]string{
				"interface": "fc1/48",
				"vsan":      "1",
			},
			metrics: map[string]string{
				up:           "0",
				receiveBytes: "0",
			},
		},
	}

	for _, tt := range tests {
		instance := m.GetInstance(tt.instance)
		assert.NotNil(t, instance)

		for label, want := range tt.labels {
			assert.Equal(t, instance.GetLabel(label), want)
		}
		assert.Equal(t, instance.GetLabel("peer_port_wwn"), "")
		assert.Equal(t, instance.GetLabel("mode"), "")
		// The negotiated speed is the oper_speed metric, never a label that changes when a link goes down
		assert.Equal(t, instance.GetLabel("speed"), "")

		for metric, want := range tt.metrics {
			t.Run(tt.instance+"/"+metric, func(t *testing.T) {
				got, ok := m.GetMetric(metric).GetValueString(instance)
				assert.True(t, ok)
				assert.Equal(t, got, want)
			})
		}

		// MDS does not report an FC port's admin state, so these must stay unset
		for _, metric := range []string{adminUp, errorStatus, receiveMulticast, receiveBroadcast, ethOutDiscard} {
			_, ok := m.GetMetric(metric).GetValueString(instance)
			assert.False(t, ok)
		}
	}
}

func TestInterface_parseMDS9132T(t *testing.T) {
	data, err := os.ReadFile("testdata/MDS-9132T_9.4.3-show_interface.json")
	assert.Nil(t, err)

	i, m := newTestInterface(t)
	i.parseInterface(gjson.ParseBytes(data), m)

	// Only the FC ports: mgmt0 (TABLE_interface_mgmt) and sup-fc0 (TABLE_interface_sup) are not collected
	assert.Equal(t, len(m.GetInstances()), 5)

	tests := []struct {
		instance string
		labels   map[string]string
		metrics  map[string]string
	}{
		{
			instance: "fc1/1_20:01:00:08:31:ad:00:01",
			labels:   map[string]string{"description": "cluster1-01_port2a-Link", "vsan": "100"},
			metrics: map[string]string{
				up:                      "1",
				operSpeed:               "32000000000",
				transmitWait:            "642185",
				receiveB2BCreditToZero:  "2631188734",
				transmitB2BCreditToZero: "1685075",
				linkFailures:            "18",
				syncLoss:                "49",
			},
		},
		{
			// MDS keeps the quotes an admin typed around a description with spaces; cleanDescription strips them
			instance: "fc1/8_20:08:00:08:31:ad:00:01",
			labels:   map[string]string{"description": "tape-lib01 Tape01"},
			metrics:  map[string]string{up: "1", operSpeed: "8000000000", crcErrors: "6"},
		},
		{
			instance: "fc1/11_20:0b:00:08:31:ad:00:01",
			labels:   map[string]string{"description": "", "vsan": "1"},
			metrics:  map[string]string{up: "0"},
		},
		{
			// Link down, but its counters still carry the traffic from before it went down
			instance: "fc1/13_20:0d:00:08:31:ad:00:01",
			metrics:  map[string]string{up: "0", linkFailures: "2"},
		},
		{
			// TE port to another switch: "trunking" counts as up
			instance: "fc1/16_20:10:00:08:31:ad:00:01",
			labels:   map[string]string{"description": "Uplink mds-fabric-b", "vsan": "1"},
			metrics:  map[string]string{up: "1", operSpeed: "32000000000", linkFailures: "27"},
		},
	}

	for _, tt := range tests {
		instance := m.GetInstance(tt.instance)
		assert.NotNil(t, instance)

		for label, want := range tt.labels {
			assert.Equal(t, instance.GetLabel(label), want)
		}
		for metric, want := range tt.metrics {
			t.Run(tt.instance+"/"+metric, func(t *testing.T) {
				got, ok := m.GetMetric(metric).GetValueString(instance)
				assert.True(t, ok)
				assert.Equal(t, got, want)
			})
		}

		// The 9132T does not report rxwait
		_, ok := m.GetMetric(receiveWait).GetValueString(instance)
		assert.False(t, ok)
		assert.Equal(t, instance.GetLabel("speed"), "")
		// A port that is down has no negotiated speed
		_, ok = m.GetMetric(operSpeed).GetValueString(instance)
		assert.Equal(t, ok, tt.metrics[up] == "1")
	}
}

func TestInterface_parseMDSPortChannelArray(t *testing.T) {
	// MDS switches with SAN port-channels emit TABLE_interface as a 2-element JSON array,
	// and SAN port-channels (or pre-9.4 linecards) omit inline txwait / b2b_credit_to_zero counters.
	raw := `{
		"output": {
			"body": {
				"TABLE_interface": [
					{
						"ROW_interface": [{
							"interface": "fc1/1",
							"oper_port_state": "up",
							"description": " ",
							"port_wwn": "20:01:00:de:fb:f1:27:80",
							"port_vsan": 1101,
							"oper_speed": "32 Gbps",
							"rx_bytes": 91773008,
							"tx_bytes": 98174008,
							"rx_frames": 1147622,
							"tx_frames": 1147541,
							"rx_discard_frames": 0,
							"tx_discard_frames": 0,
							"rx_error_frames": 0,
							"tx_error_frames": 0,
							"rx_invalid_crc": "0",
							"rx_link_failures": 2
						}]
					},
					{
						"ROW_interface": [{
							"interface": "port-channel101",
							"oper_port_state": "trunking",
							"description": "ISL_to_core",
							"port_wwn": "24:65:00:de:fb:f1:27:80",
							"port_vsan": 1101,
							"oper_speed": "64 Gbps",
							"rx_bytes": 995732150149112,
							"tx_bytes": 3321723875928444,
							"rx_frames": 854572232254,
							"tx_frames": 2053233715981,
							"rx_discard_frames": 0,
							"tx_discard_frames": 0,
							"rx_error_frames": 0,
							"tx_error_frames": 0,
							"rx_invalid_crc": "0"
						}]
					}
				]
			}
		}
	}`

	i, m := newTestInterface(t)
	i.parseInterface(gjson.Parse(raw), m)
	assert.Equal(t, len(m.GetInstances()), 2)

	fc := m.GetInstance("fc1/1_20:01:00:de:fb:f1:27:80")
	assert.NotNil(t, fc)
	assert.Equal(t, fc.GetLabel("description"), "")
	lf, ok := m.GetMetric(linkFailures).GetValueString(fc)
	assert.True(t, ok)
	assert.Equal(t, lf, "2")

	po := m.GetInstance("port-channel101_24:65:00:de:fb:f1:27:80")
	assert.NotNil(t, po)
	poSpeed, ok := m.GetMetric(operSpeed).GetValueString(po)
	assert.True(t, ok)
	assert.Equal(t, poSpeed, "64000000000")
	poUp, ok := m.GetMetric(up).GetValueString(po)
	assert.True(t, ok)
	assert.Equal(t, poUp, "1")
	// Omitted FC congestion/error counters must remain unset rather than exporting synthetic 0s
	for _, omitted := range []string{transmitWait, receiveWait, transmitB2BCreditToZero, receiveB2BCreditToZero, linkFailures, syncLoss, signalLoss} {
		_, ok := m.GetMetric(omitted).GetValueString(po)
		assert.False(t, ok)
	}
}

func TestInterface_FCLabelsStableAcrossLinkDown(t *testing.T) {
	// MDS omits oper_speed while a link is down. The port's labels must not change, or its
	// counters would land in a new series and increase() would miss the link failure.
	row := func(state, speed string, linkFailures int) string {
		speedField := ""
		if speed != "" {
			speedField = `"oper_speed": "` + speed + `",`
		}
		return `{"output": {"body": {"TABLE_interface": {"ROW_interface": [{
			"interface": "fc1/5", "oper_port_state": "` + state + `", ` + speedField + `
			"description": "host-a", "port_wwn": "20:05:00:de:fb:f1:27:80", "port_vsan": 10,
			"rx_link_failures": ` + strconv.Itoa(linkFailures) + `}]}}}}`
	}

	labelsAndSpeed := func(raw string) (map[string]string, bool) {
		i, m := newTestInterface(t)
		i.parseInterface(gjson.Parse(raw), m)
		inst := m.GetInstance("fc1/5_20:05:00:de:fb:f1:27:80")
		assert.NotNil(t, inst)
		_, hasSpeed := m.GetMetric(operSpeed).GetValueString(inst)
		return inst.GetLabels(), hasSpeed
	}

	upLabels, upHasSpeed := labelsAndSpeed(row("up", "32 Gbps", 0))
	downLabels, downHasSpeed := labelsAndSpeed(row("down", "", 1))
	assert.Equal(t, cmp.Diff(upLabels, downLabels), "")
	assert.True(t, upHasSpeed)
	assert.False(t, downHasSpeed)
}

func TestSpeedBitsPerSecond(t *testing.T) {
	tests := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"64 Gbps", 64e9, true},
		{" 8 Gbps ", 8e9, true},
		{"800 Mbps", 800e6, true},
		{"", 0, false},
		{"auto", 0, false},
		{"auto max 64 Gbps", 0, false},
		{"0 Gbps", 0, false},
		{"32 Tbps", 0, false},
	}
	for _, tt := range tests {
		got, ok := speedBitsPerSecond(tt.in)
		assert.Equal(t, ok, tt.ok)
		assert.Equal(t, got, tt.want)
	}
}
