package version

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
	"strings"
)

const (
	labels = "labels"
	uptime = "uptime"
)

var metrics = []string{
	labels,
	uptime,
}

type Version struct {
	*plugin.AbstractPlugin
	matrix         *matrix.Matrix
	client         *rest.Client
	templateObject string // object name from the template
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &Version{AbstractPlugin: p}
}

func (v *Version) Init(remote conf.Remote) error {
	var (
		client *rest.Client
		err    error
	)

	if err = v.InitAbc(); err != nil {
		return fmt.Errorf("failed to initialize AbstractPlugin: %w", err)
	}

	if client, err = rest.New(conf.ZapiPoller(v.ParentParams), v.Auth); err != nil {
		return fmt.Errorf("error creating new client: %w", err)
	}

	if err := client.Init(2, remote); err != nil {
		return err
	}

	v.client = client
	v.templateObject = v.ParentParams.GetChildContentS("object")

	v.matrix = matrix.New(v.Parent+v.templateObject, v.templateObject, v.templateObject)
	if err := v.matrix.NewMetricsFloat64(metrics...); err != nil {
		return fmt.Errorf("error while initializing matrix: %w", err)
	}

	return nil
}

func (v *Version) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	data := dataMap[v.Object]
	v.client.Metadata.Reset()

	v.matrix.PurgeInstances()
	v.matrix.Reset()

	v.matrix.SetGlobalLabelsIfAbsent(data.GetGlobalLabels())

	data.Reset()

	// The query names show version and, optionally, the banner, e.g. "show version ; show banner motd".
	// Each is sent on its own. The banner only supplies the RCF labels, so a switch that rejects or
	// fails it still reports its version and uptime.
	query := v.ParentParams.GetChildContentS("query")
	commands := rest.SplitCommands(query)
	if len(commands) == 0 || len(commands) > 2 {
		return nil, nil, fmt.Errorf("expected 1 or 2 commands in query %q, got %d", query, len(commands))
	}

	versionBody, err := v.fetch(commands[0])
	if err != nil {
		// Return the metadata too, so the poller records the request
		return nil, v.client.Metadata, fmt.Errorf("failed to fetch data: %w", err)
	}

	var bannerBody gjson.Result
	if len(commands) == 2 {
		if bannerBody, err = v.fetch(commands[1]); err != nil {
			v.SLogger.Warn("Failed to fetch the banner; exporting the version without RCF labels",
				slog.String("command", commands[1]), slogx.Err(err))
		}
	}

	v.parseVersionAndBanner(versionBody, bannerBody, v.matrix)

	v.client.Metadata.PluginInstances.Store(uint64(len(v.matrix.GetInstances())))

	return []*matrix.Matrix{v.matrix}, v.client.Metadata, nil
}

// fetch runs one command and returns its body, counting the request in the plugin's metadata.
func (v *Version) fetch(command string) (gjson.Result, error) {
	output, err := v.client.CLIShow(command)
	v.client.Metadata.NumCalls.Add(1)
	if err != nil {
		return gjson.Result{}, err
	}
	v.client.Metadata.BytesRx.Add(uint64(len(output.Raw)))
	return output.Get("output.body"), nil
}

func (v *Version) parseVersionAndBanner(versionOutput, bannerOutput gjson.Result, versionMat *matrix.Matrix) {

	biosVersion := versionOutput.Get("bios_ver_str").ClonedString()
	chassis := versionOutput.Get("chassis_id").ClonedString()
	hostname := versionOutput.Get("host_name").ClonedString()
	// Older versions of NX-OS store the version in sys_ver_str instead of nxos_ver_str
	osVersion := strings.Clone(cmp.Or(versionOutput.Get("nxos_ver_str").String(), versionOutput.Get("sys_ver_str").String()))

	uptmDays := versionOutput.Get("kern_uptm_days").Float()
	uptmHrs := versionOutput.Get("kern_uptm_hrs").Float()
	uptmMins := versionOutput.Get("kern_uptm_mins").Float()
	uptmSeconds := versionOutput.Get("kern_uptm_secs").Float()
	uptimeSeconds := (60 * 60 * 24 * uptmDays) + (60 * 60 * uptmHrs) + (60 * uptmMins) + uptmSeconds

	instanceKey := chassis
	instance, err := versionMat.NewInstance(instanceKey)
	if err != nil {
		v.SLogger.Warn("Failed to create instance", slog.String("key", instanceKey))
		return
	}

	anRCF := parseRCF(bannerOutput.Get("banner_msg.b_msg").String())

	instance.SetLabel("biosVersion", biosVersion)
	instance.SetLabel("chassis", chassis)
	instance.SetLabel("hostname", hostname)
	instance.SetLabel("osVersion", osVersion)
	instance.SetLabel("rcf_filename", anRCF.Filename)
	instance.SetLabel("rcf_version", anRCF.Version)

	labelsMetric := versionMat.MustGetMetric(labels)
	uptimeMetric := versionMat.MustGetMetric(uptime)
	labelsMetric.SetValueFloat64(instance, 1.0)
	uptimeMetric.SetValueFloat64(instance, uptimeSeconds)
}

type rcf struct {
	Filename string
	Version  string
}

func parseRCF(banner string) rcf {

	var r rcf

	fields := strings.Fields(banner)
	if len(fields) == 0 {
		return r
	}
	for i, field := range fields {
		if r.Filename == "" {
			if strings.EqualFold(field, "Filename") && i+2 < len(fields) && fields[i+1] == ":" {
				r.Filename = strings.TrimSpace(fields[i+2])
			}
		}

		if r.Version == "" {
			if strings.EqualFold(field, "Generator") && i+2 < len(fields) && fields[i+1] == ":" {
				r.Version = strings.TrimSpace(fields[i+2])
			}
			if strings.EqualFold(field, "Generator:") && i+1 < len(fields) {
				r.Version = strings.TrimSpace(fields[i+1])
			}
			if strings.EqualFold(field, "Version") {
				if i+2 < len(fields) && fields[i+1] == ":" {
					r.Version = strings.TrimSpace(fields[i+2])
				} else if i+1 < len(fields) {
					r.Version = strings.TrimSpace(fields[i+1])
				}
			}
			if strings.EqualFold(field, "Version:") && i+1 < len(fields) {
				r.Version = strings.TrimSpace(fields[i+1])
			}
		}

		if r.Filename != "" && r.Version != "" {
			break
		}
	}

	r.Filename = strings.Clone(r.Filename)
	r.Version = strings.Clone(strings.TrimSuffix(r.Version, ","))

	return r
}
