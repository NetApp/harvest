// Copyright NetApp Inc, 2021 All rights reserved
// Package plugin provides abstractions for plugins, as well as
// a number of generic built-in plugins. Plugins allow customizing
// and manipulating data from collectors and sometimes collect additional
// data without changing the sourcecode of collectors. Multiple plugins
// can be put in a pipeline, they are executed in the same order as they
// are defined in the collector's config file.
// Harvest architecture defines three types of plugins:
//
// **built-in**
// 	Statically compiled, generic plugins. "Generic" means
// 	the plugin is collector-agnostic. These plugins are
// 	provided in this package.
//
// **generic**
// 	These are generic plugins as well, but they are compiled
// 	as shared objects and dynamically loaded. These plugins are
// 	living in the directory src/plugins.
//
// **custom**
// 	These plugins are collector-specific. Their source code should
// 	reside inside the plugins/ subdirectory of the collector package.
// 	Custom plugins have access to all the parameters of their parent
// 	collector and should be therefore treated with great care.

package plugin

import (
	"fmt"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/pkg/auth"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/pkg/tree/node"
	"log/slog"
	"sync"
	"time"
)

const DefaultPluginInterval = 30 * time.Minute
const DefaultPollInterval = 3 * time.Minute

// Plugin defines the methods of a plugin
type Plugin interface {
	GetName() string
	Init(conf.Remote) error
	SetRemote(conf.Remote)
	Run(map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error)
}

// LabelProvider is implemented by plugins that create instance labels. Template tests use it to
// verify that every export_options, instance_key, and instance_label is defined by a counter or plugin.
//
// Custom plugins only need to return computed label names; literal SetLabel("name", ...) calls are
// detected automatically from the plugin's Go source. Because template tests construct custom
// plugins with Params set without calling Init, a custom plugin's NewLabels must not depend on Init.
// (Built-in plugins such as LabelAgent and Aggregator are initialized before NewLabels is called.)
type LabelProvider interface {
	NewLabels() []string
}

var (
	modules   = make(map[string]ModuleInfo)
	modulesMu sync.RWMutex
)

// GetModule returns module information from its ID (full name).
func GetModule(name string) (ModuleInfo, error) {
	modulesMu.RLock()
	defer modulesMu.RUnlock()
	m, ok := modules[name]
	if !ok {
		return ModuleInfo{}, fmt.Errorf("module not registered: %s", name)
	}
	return m, nil
}

func RegisterModule(instance Module) {
	mod := instance.HarvestModule()

	if mod.ID == "" {
		panic("module missing ID")
	}
	if mod.ID == "harvest" || mod.ID == "admin" {
		panic(fmt.Sprintf("module ID '%s' is reserved", mod.ID))
	}
	if mod.New == nil {
		panic("missing ModuleInfo.New")
	}
	if val := mod.New(); val == nil {
		panic("ModuleInfo.New must return a non-nil module instance")
	}
	modulesMu.Lock()
	defer modulesMu.Unlock()

	if _, ok := modules[mod.ID]; ok {
		panic("module already registered: " + mod.ID)
	}
	modules[mod.ID] = mod
}

type Module interface {
	HarvestModule() ModuleInfo
}

type ModuleInfo struct {
	// name of module
	ID string

	New func() Module
}

// AbstractPlugin implements methods of the Plugin interface, except Run()
type AbstractPlugin struct {
	Parent               string // name of the collector that owns this plugin
	Name                 string // name of the plugin
	Object               string // object of the collector, describes what that collector is collecting
	Remote               conf.Remote
	RequestMetadata      collector.Metadata
	SLogger              *slog.Logger     // logger used for logging
	Options              *options.Options // poller options
	Params               *node.Node       // plugin parameters
	ParentParams         *node.Node       // parent collector parameters
	PluginInvocationRate int
	Auth                 *auth.Credentials
}

// New creates an AbstractPlugin
func New(parent string, o *options.Options, p *node.Node, pp *node.Node, object string, credentials *auth.Credentials) *AbstractPlugin {
	return &AbstractPlugin{
		Parent:       parent,
		Options:      o,
		Params:       p,
		ParentParams: pp,
		Object:       object,
		Auth:         credentials,
	}
}

// LoadParam reads the plugin parameter name and parses it as T, falling back to
// def when the parameter is absent or malformed.
//
// Call this from Init rather than Run, so a bad value is reported once at
// startup instead of on every poll.
func (p *AbstractPlugin) LoadParam[T node.ParamType](name string, def T) T {
	return node.LoadParam(p.Params, p.SLogger, name, def)
}

// GetName returns the name of the plugin
func (p *AbstractPlugin) GetName() string {
	return p.Name
}

// SetRemote updates the cached Remote for this plugin. The collector calls this
// before each plugin Run so plugins observe ONTAP version/feature changes after
// in-place cluster upgrades.
func (p *AbstractPlugin) SetRemote(r conf.Remote) {
	p.Remote = r
}

// IsStatPerfCollector returns true if the parent collector is StatPerf
func (p *AbstractPlugin) IsStatPerfCollector() bool {
	return p.Parent == "StatPerf"
}

// IsCmPerfCollector returns true if the parent collector is CmPerf
func (p *AbstractPlugin) IsCmPerfCollector() bool {
	return p.Parent == "CmPerf"
}

// Init initializes the plugin by calling InitAbc
func (p *AbstractPlugin) Init(conf.Remote) error {
	return p.InitAbc()
}

// InitAbc initializes the plugin
func (p *AbstractPlugin) InitAbc() error {

	if p.ParentParams != nil {
		p.ParentParams.NewChildS("poller_name", p.Options.Poller)
	}
	if p.Name = p.Params.GetNameS(); p.Name == "" {
		return errs.New(errs.ErrMissingParam, "plugin name")
	}
	p.SLogger = slog.Default().With(slog.String("plugin", p.Parent+":"+p.Name), slog.String("object", p.Object))
	return nil
}

// Run should run the plugin and return collected data as an array of matrices
// (Since most plugins don't collect data, they will always return nil instead)
func (p *AbstractPlugin) Run(map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	panic(p.Name + " has not implemented Run()")
}

func (p *AbstractPlugin) SetPluginInterval() int {
	pollInterval := GetInterval(p.ParentParams, DefaultPollInterval)
	pluginInterval := GetInterval(p.Params, DefaultPluginInterval)
	p.PluginInvocationRate = int(pluginInterval / pollInterval)
	p.SLogger.Debug(
		"SetPluginInterval",
		slog.Float64("PollInterval", pollInterval),
		slog.Float64("PluginInterval", pluginInterval),
		slog.Int("PluginInvocationRate", p.PluginInvocationRate),
	)
	return p.PluginInvocationRate
}

func GetInterval(param *node.Node, defaultInterval time.Duration) float64 {
	if param != nil {
		schedule := param.GetChildS("schedule")
		if schedule != nil {
			dataInterval := schedule.GetChildContentS("data")
			if dataInterval != "" {
				if durationVal, err := time.ParseDuration(dataInterval); err == nil {
					return durationVal.Seconds()
				}
			}
		}
	}

	return defaultInterval.Seconds()
}

type DerivedMetric struct {
	Name          string
	Source        string
	IsMax         bool
	HasCustomName bool
}
