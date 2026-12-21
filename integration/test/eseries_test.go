package main

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Netapp/harvest-automation/test/cmds"
	"github.com/Netapp/harvest-automation/test/installer"
	"github.com/Netapp/harvest-automation/test/request"
	"github.com/netapp/harvest/v2/pkg/conf"
)

// eseriesRequiredMetrics must be exported by every poller that runs the Eseries collector
var eseriesRequiredMetrics = []string{
	"eseries_array_labels",
	"eseries_array_drive_count",
	"eseries_array_free_pool_space",
	"eseries_array_used_pool_space",
	"eseries_array_tray_count",
	"eseries_array_unconfigured_space",
	"eseries_array_host_spares_used",
	"eseries_array_login_banner_enabled",
	"eseries_firmware_version_labels",
	"eseries_mel_events",
	"eseries_array_read_ops",
	"eseries_array_write_ops",
	"eseries_array_read_data",
	"eseries_array_write_data",
	"eseries_array_cache_hit_ops",
	"eseries_battery_labels",
	"eseries_controller_labels",
	"eseries_controller_read_ops",
	"eseries_controller_write_ops",
	"eseries_controller_read_data",
	"eseries_controller_write_data",
	"eseries_controller_cache_hit_ops",
	"eseries_controller_cpu_utilization",
	"eseries_fan_labels",
	"eseries_power_supply_labels",
	"eseries_host_board_labels",
	"eseries_host_labels",
	"eseries_volume_labels",
	"eseries_volume_reported_capacity",
	"eseries_volume_allocated_capacity",
	"eseries_volume_block_size",
	"eseries_volume_read_ops",
	"eseries_volume_write_ops",
	"eseries_volume_read_data",
	"eseries_volume_write_data",
	"eseries_volume_read_latency",
	"eseries_volume_write_latency",
	"eseries_volume_read_hit_ops",
	"eseries_volume_write_hit_ops",
	"eseries_volume_read_cache_hit_ratio",
	"eseries_volume_write_cache_hit_ratio",
	"eseries_volume_total_cache_hit_ratio",
	"eseries_volume_other_ops",
	"eseries_volume_queue_depth_average",
	"eseries_volume_queue_depth_max",
	"eseries_pool_labels",
	"eseries_pool_raid_level",
	"eseries_pool_status",
	"eseries_pool_drive_media_type",
	"eseries_pool_drive_physical_type",
	"eseries_pool_block_sizes_supported",
	"eseries_pool_shelf_loss_protection",
	"eseries_pool_security_type",
	"eseries_pool_security_level",
	"eseries_pool_da_capable",
	"eseries_pool_block_size",
	"eseries_pool_free_capacity",
	"eseries_pool_read_ops",
	"eseries_pool_write_ops",
	"eseries_pool_read_data",
	"eseries_pool_write_data",
	"eseries_pool_read_latency",
	"eseries_pool_write_latency",
	"eseries_pool_read_hit_ops",
	"eseries_pool_write_hit_ops",
	"eseries_pool_read_cache_hit_ratio",
	"eseries_pool_write_cache_hit_ratio",
	"eseries_pool_total_cache_hit_ratio",
	"eseries_pool_other_ops",
	"eseries_pool_queue_depth_average",
	"eseries_pool_queue_depth_max",
	"eseries_pool_read_utilization",
	"eseries_pool_write_utilization",
	"eseries_pool_total_utilization",
	"eseries_application_read_ops",
	"eseries_application_write_ops",
	"eseries_application_read_data",
	"eseries_application_write_data",
	"eseries_application_read_latency",
	"eseries_application_write_latency",
	"eseries_application_read_hit_ops",
	"eseries_application_write_hit_ops",
	"eseries_application_read_cache_hit_ratio",
	"eseries_application_write_cache_hit_ratio",
	"eseries_application_total_cache_hit_ratio",
	"eseries_application_other_ops",
	"eseries_application_queue_depth_average",
	"eseries_application_queue_depth_max",
	"eseries_application_read_utilization",
	"eseries_application_write_utilization",
	"eseries_application_total_utilization",
	"eseries_workload_labels",
	"eseries_workload_profile_id",
	"eseries_workload_read_ops",
	"eseries_workload_write_ops",
	"eseries_workload_read_data",
	"eseries_workload_write_data",
	"eseries_workload_read_latency",
	"eseries_workload_write_latency",
	"eseries_workload_read_hit_ops",
	"eseries_workload_write_hit_ops",
	"eseries_workload_read_cache_hit_ratio",
	"eseries_workload_write_cache_hit_ratio",
	"eseries_workload_total_cache_hit_ratio",
	"eseries_workload_other_ops",
	"eseries_workload_queue_depth_average",
	"eseries_workload_queue_depth_max",
	"eseries_workload_read_utilization",
	"eseries_workload_write_utilization",
	"eseries_workload_total_utilization",
	"eseries_interface_read_ops",
	"eseries_interface_write_ops",
	"eseries_interface_read_data",
	"eseries_interface_write_data",
	"eseries_interface_read_latency",
	"eseries_interface_write_latency",
	"eseries_interface_other_ops",
	"eseries_interface_other_latency",
	"eseries_interface_queue_depth_average",
	"eseries_interface_queue_depth_max",
	"eseries_interface_channel_error_count",
	"eseries_cache_backup_device_labels",
	"eseries_cache_backup_device_capacity",
	"eseries_cache_memory_dimm_labels",
	"eseries_cache_memory_dimm_capacity",
	"eseries_controller_code_version_labels",
	"eseries_controller_dns_labels",
	"eseries_controller_dns_server_count",
	"eseries_controller_drive_interface_labels",
	"eseries_controller_host_interface_labels",
	"eseries_controller_net_interface_labels",
	"eseries_controller_ntp_labels",
	"eseries_controller_ntp_server_count",
	"eseries_controller_processor_memory",
	"eseries_controller_total_cache_memory",
	"eseries_controller_used_cache_memory",
	"eseries_drive_labels",
	"eseries_drive_capacity",
	"eseries_drive_raw_capacity",
	"eseries_drive_block_size",
	"eseries_drive_block_size_physical",
	"eseries_drive_percent_endurance_used",
	"eseries_drive_read_ops",
	"eseries_drive_write_ops",
	"eseries_drive_read_data",
	"eseries_drive_write_data",
	"eseries_drive_read_latency",
	"eseries_drive_write_latency",
	"eseries_drive_read_utilization",
	"eseries_drive_write_utilization",
	"eseries_drive_total_utilization",
	"eseries_ssd_cache_labels",
	"eseries_ssd_cache_current_capacity",
	"eseries_ssd_cache_max_capacity",
	"eseries_ssd_cache_additional_capacity",
	"eseries_ssd_cache_drive_raw_capacity",
	"eseries_ssd_cache_drive_labels",
	"eseries_ssd_cache_volume_labels",
	"eseries_ssd_cache_allocated_size",
	"eseries_ssd_cache_available_size",
	"eseries_ssd_cache_populated_clean_size",
	"eseries_ssd_cache_populated_dirty_size",
	"eseries_ssd_cache_read_ops",
	"eseries_ssd_cache_write_ops",
	"eseries_ssd_cache_read_block_ops",
	"eseries_ssd_cache_write_block_ops",
	"eseries_ssd_cache_full_cache_hit_ops",
	"eseries_ssd_cache_full_cache_hit_block_ops",
	"eseries_ssd_cache_partial_cache_hit_ops",
	"eseries_ssd_cache_partial_cache_hit_block_ops",
	"eseries_ssd_cache_complete_cache_miss_ops",
	"eseries_ssd_cache_complete_cache_miss_block_ops",
	"eseries_ssd_cache_populate_on_read_ops",
	"eseries_ssd_cache_populate_on_write_ops",
	"eseries_ssd_cache_invalidate_ops",
	"eseries_ssd_cache_recycle_ops",
	"eseries_ssd_cache_hit_percent",
	"eseries_ssd_cache_allocation_percent",
	"eseries_ssd_cache_utilization_percent",
	"eseries_ssd_cache_full_cache_hit_percent",
	"eseries_ssd_cache_partial_cache_hit_percent",
	"eseries_ssd_cache_complete_cache_miss_percent",
	"eseries_sfp_labels",
	"eseries_thermal_sensor_labels",
}

// skipCounters lists metrics from eseriesRequiredMetrics that the CI E-Series pollers do not export.
// Metrics in this map are not validated.
var skipCounters = map[string]bool{
	"eseries_mel_events":                            true,
	"eseries_pool_raid_level":                       true,
	"eseries_pool_status":                           true,
	"eseries_pool_drive_media_type":                 true,
	"eseries_pool_drive_physical_type":              true,
	"eseries_pool_block_sizes_supported":            true,
	"eseries_pool_shelf_loss_protection":            true,
	"eseries_pool_security_type":                    true,
	"eseries_pool_security_level":                   true,
	"eseries_pool_da_capable":                       true,
	"eseries_pool_queue_depth_average":              true,
	"eseries_pool_read_utilization":                 true,
	"eseries_pool_write_utilization":                true,
	"eseries_pool_total_utilization":                true,
	"eseries_application_queue_depth_average":       true,
	"eseries_application_read_utilization":          true,
	"eseries_application_write_utilization":         true,
	"eseries_application_total_utilization":         true,
	"eseries_workload_profile_id":                   true,
	"eseries_workload_queue_depth_average":          true,
	"eseries_workload_read_utilization":             true,
	"eseries_workload_write_utilization":            true,
	"eseries_workload_total_utilization":            true,
	"eseries_interface_queue_depth_average":         true,
	"eseries_drive_read_utilization":                true,
	"eseries_drive_write_utilization":               true,
	"eseries_drive_total_utilization":               true,
	"eseries_ssd_cache_hit_percent":                 true,
	"eseries_ssd_cache_full_cache_hit_percent":      true,
	"eseries_ssd_cache_partial_cache_hit_percent":   true,
	"eseries_ssd_cache_complete_cache_miss_percent": true,
}

// TestESeriesPollerMetrics verifies that every poller configured with an Eseries collector
// is up and exporting E-Series metrics.
func TestESeriesPollerMetrics(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.ESeriesRegression)

	ports := eseriesPromPorts(t)
	if len(ports) == 0 {
		t.Fatalf("no pollers with an Eseries collector found in %s", installer.HarvestConfigFile)
	}

	for pollerName, port := range ports {
		t.Run(pollerName, func(t *testing.T) {
			checkESeriesMetrics(t, pollerName, port)
		})
	}
}

func checkESeriesMetrics(t *testing.T, pollerName string, port int) {
	url := fmt.Sprintf("http://localhost:%d/metrics", port)
	// The first data poll can take a while, retry before failing
	deadline := time.Now().Add(5 * time.Minute)
	var missing []string
	for {
		body, err := request.GetResponse(url)
		if err == nil {
			missing = missingMetrics(body, eseriesRequiredMetrics)
			if len(missing) == 0 && strings.Contains(body, "eseries_") {
				slog.Info("ESeries metrics found", slog.String("poller", pollerName), slog.Int("port", port))
				return
			}
		} else {
			slog.Warn("Unable to get metrics", slog.String("poller", pollerName), slog.String("url", url), slog.Any("err", err))
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Second)
	}
	t.Errorf("poller=%s url=%s missing ESeries metrics=%v", pollerName, url, missing)
}

func missingMetrics(body string, required []string) []string {
	var missing []string
	for _, m := range required {
		if skipCounters[m] {
			continue
		}
		if !strings.Contains(body, "\n"+m+"{") && !strings.HasPrefix(body, m+"{") {
			missing = append(missing, m)
		}
	}
	return missing
}

// eseriesPromPorts returns the Prometheus port of each poller that has an Eseries collector
func eseriesPromPorts(t *testing.T) map[string]int {
	t.Helper()
	_, err := conf.LoadHarvestConfig(installer.HarvestConfigFile)
	if err != nil {
		t.Fatalf("Unable to load harvest config %s: %v", installer.HarvestConfigFile, err)
	}
	ports := make(map[string]int)
	for _, pollerName := range conf.Config.PollersOrdered {
		poller := conf.Config.Pollers[pollerName]
		if poller == nil || !hasESeriesCollector(poller) {
			continue
		}
		// validatePortInUse=true returns the same port that `harvest generate docker` assigned to the poller.
		// With false, ports already bound by the running poller containers are treated as taken,
		// and a different, unused port is returned.
		port, err := conf.GetLastPromPort(pollerName, true)
		if err != nil {
			t.Fatalf("Unable to get prometheus port for poller %s: %v", pollerName, err)
		}
		ports[pollerName] = port
	}
	return ports
}

func hasESeriesCollector(poller *conf.Poller) bool {
	for _, c := range poller.Collectors {
		if strings.HasPrefix(strings.ToLower(c.Name), "eseries") {
			return true
		}
	}
	return false
}
