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
}

// TestESeriesPollerMetrics verifies that every poller configured with an Eseries collector
// is up and exporting E-Series metrics.
func TestESeriesPollerMetrics(t *testing.T) {
	cmds.SkipIfMissing(t, cmds.ESeries)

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
		port, err := conf.GetLastPromPort(pollerName, false)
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
