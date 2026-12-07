package optic

import (
	"github.com/google/go-cmp/cmp"
	"github.com/netapp/harvest/v2/assert"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestNewOpticModels_9K(t *testing.T) {
	tests := []struct {
		name string
		want Model
	}{
		{name: "case0_empty", want: Model{Name: ""}},
		{name: "case1_empty", want: Model{Name: ""}},
		{name: "Ethernet1/15", want: Model{Name: "Ethernet1/15", RxPower: -3.72, TxPower: -2.38, HasRx: true, HasTx: true}},
		{name: "case3_empty", want: Model{Name: ""}},
		{name: "Ethernet1/22/4", want: Model{Name: "Ethernet1/22/4", TxPower: -2.80, HasTx: true}},
	}

	testOpticModel(t, "N9K-C9336C-FX2_10.3.4-show_interface_transceiver_details.json", "TABLE_interface.ROW_interface", tests)
}

func testOpticModel(t *testing.T, testpath string, rowPath string, tests []struct {
	name string
	want Model
}) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", testpath))
	assert.Nil(t, err)

	jsons := gjson.ParseBytes(data).Get(rowPath).Array()
	assert.Equal(t, len(jsons), len(tests))

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewOpticModel(jsons[i])
			assert.Equal(t, cmp.Diff(tt.want, got), "")
		})
	}
}

func TestNewOpticModels_5K(t *testing.T) {
	tests := []struct {
		name string
		want Model
	}{
		{
			name: "case0_empty", want: Model{Name: ""},
		},
		{
			name: "Ethernet1/25", want: Model{Name: "Ethernet1/25", RxPower: -2.76, TxPower: -2.29, HasRx: true, HasTx: true},
		},
		{
			name: "case2_empty", want: Model{Name: ""},
		},
	}

	testOpticModel(t, "N5K-show_interface_transceiver_details.json", "TABLE_interface.ROW_interface", tests)
}

func TestNewOpticModels_MDS(t *testing.T) {
	tests := []struct {
		name string
		want Model
	}{
		{name: "fc1/1", want: Model{Name: "fc1/1", RxPower: 1.01, TxPower: 0.85, HasRx: true, HasTx: true}},
		{name: "fc1/4", want: Model{Name: "fc1/4", RxPower: -0.10, TxPower: 0.54, HasRx: true, HasTx: true}},
		{name: "fc1/5", want: Model{Name: "fc1/5", RxPower: -0.44, TxPower: -0.96, HasRx: true, HasTx: true}},
		{name: "fc1/48_no_sfp", want: Model{Name: ""}},
	}

	testOpticModel(t, "MDS-9148V_9.4.5-show_interface_transceiver_details.json", "TABLE_interface_trans.ROW_interface_trans", tests)
}

func TestNewOpticModels_MDS9132T(t *testing.T) {
	tests := []struct {
		name string
		want Model
	}{
		{name: "fc1/1", want: Model{Name: "fc1/1", RxPower: -2.33, TxPower: -1.66, HasRx: true, HasTx: true}},
		{name: "fc1/8", want: Model{Name: "fc1/8", RxPower: -3.18, TxPower: -2.11, HasRx: true, HasTx: true}},
		{name: "fc1/11_no_sfp", want: Model{Name: ""}},
		// A port with an SFP but no link reports the -40 dBm floor; it is a real reading, not a parse failure
		{name: "fc1/13_no_light", want: Model{Name: "fc1/13", RxPower: -40, TxPower: -1.46, HasRx: true, HasTx: true}},
		{name: "fc1/16_long_wave_isl", want: Model{Name: "fc1/16", RxPower: -5.65, TxPower: 1.57, HasRx: true, HasTx: true}},
	}

	testOpticModel(t, "MDS-9132T_9.4.3-show_interface_transceiver_details.json", "TABLE_interface_trans.ROW_interface_trans", tests)
}

func TestNewOpticModel_MDSArrayRows(t *testing.T) {
	// cli_show_array returns every ROW_ value as an array, even with one row
	row := gjson.Parse(`{"interface_sfp": "fc1/9", "TABLE_calib": {"ROW_calib": [{"TABLE_calibration": {"ROW_calibration": [{
		"TABLE_detail": {"ROW_detail": [{"rx_pwr": "-0.37 dBm", "tx_pwr": "-0.19 dBm"}]}}]}}]}}`)

	got := NewOpticModel(row)
	assert.Equal(t, cmp.Diff(Model{Name: "fc1/9", RxPower: -0.37, TxPower: -0.19, HasRx: true, HasTx: true}, got), "")
}

func TestParseOptic_SkipsInvalidAndPartialReadings(t *testing.T) {
	payload := gjson.Parse(`{"output": {"body": {"TABLE_interface_trans": {"ROW_interface_trans": [
		{"interface_sfp": "fc1/1", "TABLE_calib": {"ROW_calib": {"TABLE_calibration": {"ROW_calibration": {
			"TABLE_detail": {"ROW_detail": {"rx_pwr": "N/A", "tx_pwr": "N/A"}}}}}}},
		{"interface_sfp": "fc1/2", "TABLE_calib": {"ROW_calib": {"TABLE_calibration": {"ROW_calibration": {
			"TABLE_detail": {"ROW_detail": {"rx_pwr": "N/A", "tx_pwr": "-2.80 dBm"}}}}}}},
		{"interface_sfp": "fc1/3", "TABLE_calib": {"ROW_calib": {"TABLE_calibration": {"ROW_calibration": {
			"TABLE_detail": {"ROW_detail": {"rx_pwr": "0.00 dBm", "tx_pwr": "-0.19 dBm"}}}}}}}
	]}}}}`)

	o := New(&plugin.AbstractPlugin{SLogger: slog.Default()}).(*Optic)
	mat := matrix.New("cisco_optic", "cisco_optic", "cisco_optic")
	assert.Nil(t, mat.NewMetricsFloat64(metrics...))

	o.parseOptic(payload, mat)

	// fc1/1 has N/A for both directions and must not be exported as 0 dBm
	assert.Nil(t, mat.GetInstance("fc1/1"))

	// fc1/2 exports only tx and leaves rx unset
	fc2 := mat.GetInstance("fc1/2")
	assert.NotNil(t, fc2)
	_, hasRx := mat.MustGetMetric(rx).GetValueFloat64(fc2)
	assert.False(t, hasRx)
	txVal, hasTx := mat.MustGetMetric(tx).GetValueFloat64(fc2)
	assert.True(t, hasTx)
	assert.Equal(t, txVal, -2.80)

	// fc1/3 genuinely reads 0.00 dBm on rx and exports 0.0
	fc3 := mat.GetInstance("fc1/3")
	assert.NotNil(t, fc3)
	rxVal, hasRx := mat.MustGetMetric(rx).GetValueFloat64(fc3)
	assert.True(t, hasRx)
	assert.Equal(t, rxVal, 0.0)
}

func TestDBm(t *testing.T) {
	tests := []struct {
		in     string
		want   float64
		wantOK bool
	}{
		{"-0.37 dBm", -0.37, true},
		{"1.01 dBm", 1.01, true},
		{"-2.29", -2.29, true},
		{" 0.56dBm ", 0.56, true},
		{"0.00 dBm", 0, true},
		{"", 0, false},
		{"N/A", 0, false},
		{"--", 0, false},
		{"NaN", 0, false},
	}
	for _, tt := range tests {
		got, ok := dBm(tt.in)
		assert.Equal(t, ok, tt.wantOK)
		assert.Equal(t, got, tt.want)
	}
}
