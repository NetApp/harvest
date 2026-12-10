// Package fcneighbor collects the Fibre Channel devices logged in to a Cisco MDS switch.
// It is the Fibre Channel equivalent of the CDP and LLDP neighbor plugins: FLOGI lists
// the devices logged in to this switch's ports, and the fabric name server (FCNS) adds
// each device's vendor and symbolic names, e.g. the ONTAP node and port, or SVM and LIF.
package fcneighbor

import (
	"cmp"
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors/cisco/rest"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/slogx"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const (
	labels           = "labels"
	npvRetryInterval = time.Hour

	// missingRetryWindow is how long after a device logs in its missing FCNS entry is retried on
	// every poll. A device can log in a moment before it registers with the name server, so
	// waiting for the scheduled refresh would leave it without vendor, names, and role for up to
	// 30 minutes. After the window, a device that never registers is retried only on the schedule,
	// so it does not cause a fabric-wide query every poll.
	missingRetryWindow = 10 * time.Minute

	// FCNS lists every device in the fabric, so it is far larger and slower than FLOGI.
	// It is queried on the plugin's schedule (DefaultPluginInterval unless the template sets one), not every poll.
	nameServerCommand = "show fcns database detail"
)

type FCNeighbor struct {
	*plugin.AbstractPlugin
	matrix    *matrix.Matrix
	client    *rest.Client
	skipUntil time.Time
	now       func() time.Time

	// nameServer caches the FCNS details of the logins seen at the last refresh. Nil until the first refresh succeeds.
	nameServer map[fcKey]nameServerEntry
	// lastRefresh is when nameServer was last refreshed successfully. The cache expires refreshInterval
	// after it, by elapsed time rather than by counting polls, so polls missed during an NPV back-off
	// or failed FLOGI polls do not extend the cache's life.
	lastRefresh     time.Time
	refreshInterval time.Duration
	// pollInterval is the data poll interval. It is the unit of the back-off after failed refreshes.
	pollInterval time.Duration
	// refreshSlack lets the refresh run on the poll that lands just before the interval elapses,
	// instead of one poll later. It is half the data poll interval.
	refreshSlack time.Duration
	// prevLogins maps each login of the previous FLOGI poll to its FCID and when it logged in. A login
	// missing from it, or with a different FCID, logged in since then, and may have registered new FCNS details.
	prevLogins map[fcKey]loginState
	// refreshPending is set when a refresh was needed but failed, so it is retried.
	refreshPending bool
	// failedRefreshes counts consecutive failed refreshes. The first failure is retried on the next
	// poll; later ones back off, so a name server that keeps failing or timing out is not sent
	// the fabric-wide query on every poll. See refreshBackoff.
	failedRefreshes int
	// retryAfter is when a refresh may run again after consecutive failures. Zero when not backing off.
	retryAfter time.Time
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &FCNeighbor{AbstractPlugin: p}
}

func (f *FCNeighbor) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = f.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(f.ParentParams), f.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	f.client = client
	templateObject := f.ParentParams.GetChildContentS("object")

	f.matrix = matrix.New(f.Parent+templateObject, templateObject, templateObject)
	if err := f.matrix.NewMetricsFloat64(labels); err != nil {
		return err
	}

	// The plugin's schedule, e.g. 30m, sets how long FCNS details are cached
	f.refreshInterval = time.Duration(plugin.GetInterval(f.Params, plugin.DefaultPluginInterval) * float64(time.Second))
	f.pollInterval = time.Duration(plugin.GetInterval(f.ParentParams, plugin.DefaultPollInterval) * float64(time.Second))
	f.refreshSlack = f.pollInterval / 2

	return nil
}

func (f *FCNeighbor) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	// Only Cisco MDS switches have Fibre Channel ports. Nexus switches reject the FLOGI and FCNS commands.
	if !f.client.Remote().IsMDS() {
		return nil, nil, nil
	}
	if f.currentTime().Before(f.skipUntil) {
		return nil, nil, nil
	}

	data := dataMap[f.Object]
	f.client.Metadata.Reset()

	f.matrix.PurgeInstances()
	f.matrix.Reset()

	if data != nil {
		f.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())
		data.Reset()
	}

	command := f.ParentParams.GetChildContentS("query")
	output, err := f.client.CLIShow(command)

	if err != nil {
		if rest.IsCommandRejected(err) {
			f.client.Metadata.NumCalls.Store(1)
			if f.skipIfNPVMode() {
				// Return the empty matrix so the exporter stops serving the last poll's neighbors
				return []*matrix.Matrix{f.matrix}, f.client.Metadata, nil
			}
			return nil, f.client.Metadata, fmt.Errorf("failed to fetch data: %w", err)
		}
		return nil, nil, fmt.Errorf("failed to fetch data: %w", err)
	}

	f.client.Metadata.NumCalls.Store(1)
	f.client.Metadata.BytesRx.Store(uint64(len(output.Raw)))

	models := newLogins(output.Get("output.body"))

	// FLOGI decides which devices are logged in; FCNS only adds their vendor and names. So a failed
	// FCNS refresh is logged on its own and the logins are still exported. The refresh stays pending
	// and is retried, on the next poll after one failure and with a growing back-off after more.
	needsRefresh := f.needsNameServerRefresh(models)
	f.prevLogins = f.trackLogins(models)
	if needsRefresh {
		if err := f.refreshNameServer(models); err != nil {
			if f.nameServer == nil {
				f.SLogger.Warn(
					"Failed to fetch the fabric name server; exporting logins without vendor and symbolic names",
					slog.Int("logins", len(models)),
					slog.Int("consecutiveFailures", f.failedRefreshes),
					slog.Duration("retryIn", f.refreshBackoff()),
					slogx.Err(err),
				)
			} else {
				f.SLogger.Warn(
					"Failed to refresh the fabric name server; using the previous details",
					slog.Int("consecutiveFailures", f.failedRefreshes),
					slog.Duration("retryIn", f.refreshBackoff()),
					slogx.Err(err),
				)
			}
		}
	}

	applyNameServer(models, f.nameServer)
	f.parseNeighbors(models, f.matrix)

	f.client.Metadata.PluginInstances.Store(uint64(len(f.matrix.GetInstances())))

	return []*matrix.Matrix{f.matrix}, f.client.Metadata, nil
}

// needsNameServerRefresh reports whether FCNS must be queried this poll: on the first poll, once the
// cache has expired (the plugin's schedule has elapsed since the last refresh), after a failed
// refresh, or when a device logged in since the previous FLOGI poll. A device that logs in, or logs
// out and back in with the same WWN and VSAN, may have
// registered new FCNS details, so it is not left with missing or stale names and roles until the
// next scheduled refresh. With no logins there is nothing to look up, so the fabric-wide query is
// skipped until a device logs in.
//
// A device that FCNS did not list at the last refresh is retried on every poll for
// missingRetryWindow after it logged in, since it may not have registered yet.
//
// After two or more consecutive failed refreshes, nothing triggers a refresh until retryAfter,
// not even a new login: a name server that keeps failing or timing out would otherwise get the
// fabric-wide query on every poll. The logins are still exported from FLOGI meanwhile.
//
// FLOGI is polled, so a device that logs out and back in between two polls with the same FCID
// looks unchanged; its details are refreshed on the schedule.
func (f *FCNeighbor) needsNameServerRefresh(models []Model) bool {
	if len(models) == 0 {
		return false
	}
	// Same slack as cacheExpired, so a poll that lands just before retryAfter is not skipped
	if f.currentTime().Add(f.refreshSlack).Before(f.retryAfter) {
		return false
	}
	if f.nameServer == nil || f.refreshPending || f.cacheExpired() {
		return true
	}
	now := f.currentTime()
	for _, m := range models {
		prev, ok := f.prevLogins[m.key()]
		if !ok || prev.fcid != m.FCID {
			return true
		}
		entry, ok := f.nameServer[m.key()]
		if !ok {
			return true
		}
		if !entry.found && now.Sub(prev.loggedIn) < missingRetryWindow {
			return true
		}
	}
	return false
}

// cacheExpired reports whether refreshInterval has elapsed since the last successful refresh.
func (f *FCNeighbor) cacheExpired() bool {
	return f.currentTime().Sub(f.lastRefresh) >= f.refreshInterval-f.refreshSlack
}

// loginState is what FCNeighbor remembers about a login between FLOGI polls.
type loginState struct {
	fcid     string
	loggedIn time.Time // when the login was first seen with this FCID
}

// trackLogins returns the state of each current login. A login seen in the previous poll with the
// same FCID keeps its login time; a new login, or one with a new FCID, logged in now.
func (f *FCNeighbor) trackLogins(models []Model) map[fcKey]loginState {
	now := f.currentTime()
	logins := make(map[fcKey]loginState, len(models))
	for _, m := range models {
		state := loginState{fcid: m.FCID, loggedIn: now}
		if prev, ok := f.prevLogins[m.key()]; ok && prev.fcid == m.FCID {
			state.loggedIn = prev.loggedIn
		}
		logins[m.key()] = state
	}
	return logins
}

func (f *FCNeighbor) refreshNameServer(models []Model) error {
	output, err := f.client.CLIShow(nameServerCommand)
	f.client.Metadata.NumCalls.Add(1) // counted even when it fails, since the request was made
	if err != nil {
		f.refreshPending = true
		f.failedRefreshes++
		f.retryAfter = f.currentTime().Add(f.refreshBackoff())
		return fmt.Errorf("failed to fetch %q: %w", nameServerCommand, err)
	}
	f.client.Metadata.BytesRx.Add(uint64(len(output.Raw)))

	f.nameServer = parseNameServer(output.Get("output.body"), models)
	f.lastRefresh = f.currentTime()
	f.refreshPending = false
	f.failedRefreshes = 0
	f.retryAfter = time.Time{}
	return nil
}

// refreshBackoff returns how long to wait before retrying after failedRefreshes consecutive failures.
// One failure is retried on the next poll, since it may be transient. After that the wait doubles
// from two poll intervals, e.g. 6m, 12m, 24m with a 3m poll, and is capped at refreshInterval, so a
// name server that keeps failing is queried no more often than the schedule.
func (f *FCNeighbor) refreshBackoff() time.Duration {
	if f.failedRefreshes < 2 {
		return 0
	}
	backoff := f.pollInterval
	for range f.failedRefreshes - 1 {
		if backoff >= f.refreshInterval {
			break
		}
		backoff *= 2
	}
	return min(backoff, f.refreshInterval)
}

func (f *FCNeighbor) currentTime() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// skipIfNPVMode checks whether the MDS switch is operating in N Port Virtualization (NPV) mode,
// where local FLOGI and FCNS fabric services do not run and NX-API rejects those CLI commands.
// When NPV mode is enabled, collection backs off for npvRetryInterval instead of failing every poll.
func (f *FCNeighbor) skipIfNPVMode() bool {
	featureOutput, err := f.client.CLIShow("show feature")
	f.client.Metadata.NumCalls.Add(1) // counted even when it fails, since the request was made
	if err != nil {
		return false
	}
	f.client.Metadata.BytesRx.Add(uint64(len(featureOutput.Raw)))

	if enabled, _ := rest.FeatureStatus(featureOutput.Get("output.body"), "npv"); !enabled {
		return false
	}

	f.skipUntil = f.currentTime().Add(npvRetryInterval)
	f.SLogger.Info(
		"MDS switch is in NPV mode; skipping FCNeighbor collection",
		slog.Duration("retryAfter", npvRetryInterval),
	)
	return true
}

func (f *FCNeighbor) parseNeighbors(models []Model, mat *matrix.Matrix) {
	if len(models) == 0 {
		return
	}

	labelsMetric := mat.MustGetMetric(labels)
	localPlatform := f.client.Remote().Serial

	for _, model := range models {
		instanceKey := model.LocalPort + "-" + model.VSAN + "-" + model.RemotePortWWN
		instance, err := mat.NewInstance(instanceKey)
		if err != nil {
			f.SLogger.Warn("Failed to create fc neighbor instance", slog.String("key", instanceKey), slogx.Err(err))
			continue
		}

		instance.SetLabel("local_platform", localPlatform)
		instance.SetLabel("local_port", model.LocalPort)
		instance.SetLabel("vsan", model.VSAN)
		instance.SetLabel("fcid", model.FCID)
		instance.SetLabel("remote_port_wwn", model.RemotePortWWN)
		instance.SetLabel("remote_node_wwn", model.RemoteNodeWWN)
		instance.SetLabel("remote_alias", model.RemoteAlias)
		instance.SetLabel("remote_vendor", model.RemoteVendor)
		instance.SetLabel("remote_port_type", model.RemotePortType)
		instance.SetLabel("remote_port_name", model.RemotePortName)
		instance.SetLabel("remote_node_name", model.RemoteNodeName)
		instance.SetLabel("remote_fc4_types", strings.Join(model.RemoteFC4Types, ","))
		instance.SetLabel("remote_role", model.RemoteRole)

		labelsMetric.SetValueFloat64(instance, 1.0)
	}
}

type Model struct {
	LocalPort      string
	VSAN           string
	FCID           string
	RemotePortWWN  string
	RemoteNodeWWN  string
	RemoteAlias    string
	RemoteVendor   string
	RemotePortType string
	RemotePortName string
	RemoteNodeName string
	RemoteFC4Types []string // e.g. "NVMe", "scsi-fcp"
	RemoteRole     string   // "initiator", "target", "initiator,target", or empty when FCNS does not say
}

type fcKey struct {
	vsan string
	pwwn string
}

func (m Model) key() fcKey {
	return fcKey{vsan: m.VSAN, pwwn: m.RemotePortWWN}
}

// nameServerEntry holds the FCNS details of one login. A login FCNS does not list is cached
// with found false, so it does not force a name server refresh on every poll.
type nameServerEntry struct {
	found    bool
	vendor   string
	portType string
	portName string
	nodeName string
	alias    string
	fc4Types []string
	role     string
}

// NewModels returns one model per FLOGI login on this switch, enriched with the
// device's FCNS entry when there is one. FCNS lists every device in the fabric,
// so FLOGI decides which devices are logged in to this switch.
func NewModels(flogi gjson.Result, fcns gjson.Result) []Model {
	models := newLogins(flogi)
	applyNameServer(models, parseNameServer(fcns, models))
	return models
}

// newLogins returns one model per FLOGI login, without FCNS details.
func newLogins(flogi gjson.Result) []Model {
	logins := flogi.Get("TABLE_flogi_entry.ROW_flogi_entry").Array()
	if len(logins) == 0 {
		return nil
	}

	models := make([]Model, len(logins))
	for i, login := range logins {
		models[i] = Model{
			LocalPort:     login.Get("interface").ClonedString(),
			VSAN:          login.Get("vsan").ClonedString(),
			FCID:          login.Get("fcid").ClonedString(),
			RemotePortWWN: login.Get("port_name").ClonedString(),
			RemoteNodeWWN: login.Get("node_name").ClonedString(),
			RemoteAlias:   login.Get("device_alias_for_pwwn").ClonedString(),
		}
	}
	return models
}

// parseNameServer returns the FCNS details of each login in models, keeping only those logins
// rather than the whole fabric. Logins FCNS does not list are included with found false.
func parseNameServer(fcns gjson.Result, models []Model) map[fcKey]nameServerEntry {
	nameServer := make(map[fcKey]nameServerEntry, len(models))
	for _, m := range models {
		nameServer[m.key()] = nameServerEntry{}
	}

	// MDS returns one ROW_fcns_vsan per device, each with its own TABLE_fcns_database
	remaining := len(nameServer)
	rest.ForEachRow(fcns.Get("TABLE_fcns_vsan.ROW_fcns_vsan"), func(vsanRow gjson.Result) bool {
		vsan := vsanRow.Get("vsan_id").String()
		rest.ForEachRow(vsanRow.Get("TABLE_fcns_database.ROW_fcns_database"), func(entry gjson.Result) bool {
			key := fcKey{vsan: vsan, pwwn: entry.Get("pwwn").String()}
			if prev, ok := nameServer[key]; ok && !prev.found {
				// Map assignment overwrites string keys in place; clone so f.nameServer does not retain fcns.Raw
				clonedKey := fcKey{vsan: strings.Clone(vsan), pwwn: strings.Clone(key.pwwn)}
				nameServer[clonedKey] = newNameServerEntry(entry)
				remaining--
			}
			return remaining > 0
		})
		return remaining > 0
	})

	return nameServer
}

func newNameServerEntry(entry gjson.Result) nameServerEntry {
	ns := nameServerEntry{found: true}

	// NPIV logins (e.g. ONTAP FCP and NVMe/FC LIFs) report null for vendor and carry the physical port's vendor in permanent_vendor
	ns.vendor = strings.Clone(cmp.Or(entry.Get("vendor").String(), entry.Get("permanent_vendor").String()))
	ns.portType = entry.Get("port_type").ClonedString()
	ns.portName = strings.Clone(strings.TrimSpace(entry.Get("symbolic_port_name").String()))
	ns.nodeName = strings.Clone(strings.TrimSpace(entry.Get("symbolic_node_name").String()))
	ns.alias = entry.Get("device_alias").ClonedString()

	var isInitiator, isTarget bool
	rest.ForEachRow(entry.Get("TABLE_fc4_types_fc4_features.ROW_fc4_types_fc4_features"), func(fc4 gjson.Result) bool {
		if fc4Type := fc4.Get("fc4_types").ClonedString(); fc4Type != "" {
			ns.fc4Types = append(ns.fc4Types, fc4Type)
		}
		// fc4_features is a comma-separated list, e.g. "init" or "target,disc"
		for feature := range strings.SplitSeq(fc4.Get("fc4_features").String(), ",") {
			switch strings.TrimSpace(feature) {
			case "init":
				isInitiator = true
			case "target":
				isTarget = true
			}
		}
		return true
	})
	slices.Sort(ns.fc4Types)
	ns.fc4Types = slices.Compact(ns.fc4Types)

	switch {
	case isInitiator && isTarget:
		ns.role = "initiator,target"
	case isInitiator:
		ns.role = "initiator"
	case isTarget:
		ns.role = "target"
	}

	return ns
}

// applyNameServer adds the cached FCNS details to each login that has them.
func applyNameServer(models []Model, nameServer map[fcKey]nameServerEntry) {
	for i := range models {
		m := &models[i]
		ns := nameServer[m.key()]
		if !ns.found {
			continue
		}

		m.RemoteVendor = ns.vendor
		m.RemotePortType = ns.portType
		m.RemotePortName = ns.portName
		m.RemoteNodeName = ns.nodeName
		m.RemoteAlias = cmp.Or(m.RemoteAlias, ns.alias)
		m.RemoteFC4Types = ns.fc4Types
		m.RemoteRole = ns.role
	}
}
