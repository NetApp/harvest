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

// storageGridRequiredMetrics must be exported by every poller that runs the StorageGrid collector.
var storageGridRequiredMetrics = []string{
	"storagegrid_content_buckets_and_containers",
	"storagegrid_content_objects",
	"storagegrid_ilm_awaiting_client_objects",
	"storagegrid_ilm_awaiting_total_objects",
	"storagegrid_ilm_objects_processed",
	"storagegrid_ilm_scan_objects_per_second",
	"storagegrid_metadata_queries_average_latency_milliseconds",
	"storagegrid_network_received_bytes",
	"storagegrid_network_transmitted_bytes",
	"storagegrid_node_cpu_utilization_percentage",
	"storagegrid_private_ilm_awaiting_delete_objects",
	"storagegrid_private_load_balancer_storage_request_body_bytes_bucket",
	"storagegrid_private_load_balancer_storage_request_count",
	"storagegrid_private_load_balancer_storage_request_time",
	"storagegrid_private_load_balancer_storage_rx_bytes",
	"storagegrid_private_load_balancer_storage_tx_bytes",
	"storagegrid_private_s3_total_requests",
	"storagegrid_s3_data_transfers_bytes_ingested",
	"storagegrid_s3_data_transfers_bytes_retrieved",
	"storagegrid_s3_operations_failed",
	"storagegrid_s3_operations_successful",
	"storagegrid_s3_operations_unauthorized",
	"storagegrid_storage_utilization_data_bytes",
	"storagegrid_storage_utilization_metadata_allowed_bytes",
	"storagegrid_storage_utilization_metadata_bytes",
	"storagegrid_storage_utilization_total_space_bytes",
	"storagegrid_storage_utilization_usable_space_bytes",
	"storagegrid_tenant_usage_data_bytes",
	"storagegrid_tenant_usage_quota_bytes",
	"bucket_bytes",
	"bucket_objects",
	"bucket_labels",
	"bucket_quota_bytes",
	"tenant_labels",
	"tenant_logical_quota",
	"tenant_logical_used",
	"tenant_objects",
	"tenant_used_percent",
	"storagegrid_labels",
}

// storageGridSkipCounters lists metrics from storageGridRequiredMetrics that the CI StorageGrid pollers do not export.
// Metrics in this map are not validated.
var storageGridSkipCounters = map[string]bool{
	"storagegrid_ilm_awaiting_client_objects": true,
}

func TestStorageGridPollerMetrics(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.StorageGridRegression)

	ports := storageGridPromPorts(t)
	if len(ports) == 0 {
		t.Fatalf("no pollers with a StorageGrid collector found in %s", installer.HarvestConfigFile)
	}

	for pollerName, port := range ports {
		t.Run(pollerName, func(t *testing.T) {
			checkStorageGridMetrics(t, pollerName, port)
		})
	}
}

func checkStorageGridMetrics(t *testing.T, pollerName string, port int) {
	url := fmt.Sprintf("http://localhost:%d/metrics", port)
	// The first data poll can take a while, retry before failing
	deadline := time.Now().Add(5 * time.Minute)
	var missing []string
	for {
		body, err := request.GetResponse(url)
		if err == nil {
			missing = missingStorageGridMetrics(body, storageGridRequiredMetrics)
			if len(missing) == 0 && strings.Contains(body, "storagegrid_") {
				slog.Info("StorageGrid metrics found", slog.String("poller", pollerName), slog.Int("port", port))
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
	t.Errorf("poller=%s url=%s missing StorageGrid metrics=%v", pollerName, url, missing)
}

func missingStorageGridMetrics(body string, required []string) []string {
	var missing []string
	for _, m := range required {
		if storageGridSkipCounters[m] {
			continue
		}
		if !strings.Contains(body, "\n"+m+"{") && !strings.HasPrefix(body, m+"{") {
			missing = append(missing, m)
		}
	}
	return missing
}

// storageGridPromPorts returns the Prometheus port of each poller that has a StorageGrid collector
func storageGridPromPorts(t *testing.T) map[string]int {
	t.Helper()
	_, err := conf.LoadHarvestConfig(installer.HarvestConfigFile)
	if err != nil {
		t.Fatalf("Unable to load harvest config %s: %v", installer.HarvestConfigFile, err)
	}
	ports := make(map[string]int)
	for _, pollerName := range conf.Config.PollersOrdered {
		poller := conf.Config.Pollers[pollerName]
		if poller == nil || !hasStorageGridCollector(poller) {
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

func hasStorageGridCollector(poller *conf.Poller) bool {
	for _, c := range poller.Collectors {
		if strings.HasPrefix(strings.ToLower(c.Name), "storagegrid") {
			return true
		}
	}
	return false
}
