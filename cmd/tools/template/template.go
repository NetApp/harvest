package template

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"github.com/netapp/harvest/v2/cmd/poller/collector"
	"github.com/netapp/harvest/v2/cmd/poller/options"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/tree"
	"github.com/netapp/harvest/v2/pkg/tree/node"
)

type Model struct {
	Name          string      `yaml:"name"`
	Query         string      `yaml:"query"`
	Object        string      `yaml:"object"`
	Ignore        string      `yaml:"ignore"`
	ExportData    string      `yaml:"export_data"`
	Endpoints     []*Endpoint `yaml:"endpoints"`
	ExportOptions struct {
		InstanceKeys     []string `yaml:"instance_keys"`
		InstanceLabels   []string `yaml:"instance_labels"`
		IncludeAllLabels bool     `yaml:"include_all_labels"`
	} `yaml:"export_options"`
	Override          map[string]string `yaml:"override"`
	metrics           []Metric
	pluginLabels      []string
	customPlugins     []*node.Node // non-built-in plugin nodes, normalized so GetNameS() is set
	PluginMetrics     []plugin.DerivedMetric
	MultiplierMetrics []plugin.DerivedMetric
}

type Metric struct {
	left         string
	right        string
	line         string
	renameColumn int
	hasSigil     bool
	column       int
	parents      []string
}

type Endpoint struct {
	Query    string   `yaml:"query"`
	Counters []string `yaml:"counters"`
	Metrics  []Metric
}

func ReadTemplate(path string) (Model, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Model{}, err
	}
	return unmarshalModel(data)
}

func unmarshalModel(data []byte) (Model, error) {
	tm := Model{}

	astFile, err := parser.ParseBytes(data, 0)
	if err != nil {
		return tm, fmt.Errorf("failed to parse template err=%w", err)
	}
	// treat an empty file as an error
	if len(astFile.Docs) == 0 {
		return tm, errs.New(errs.ErrConfig, "template file is empty or does not exist")
	}

	contentNode := astFile.Docs[0].Body

	ignoreNode := searchNode(contentNode, "ignore")
	if ignoreNode != nil && node.ToString(ignoreNode) == "true" {
		tm.Ignore = node.ToString(ignoreNode)
		nameNode := searchNode(contentNode, "name")
		if nameNode != nil {
			tm.Name = node.ToString(nameNode)
		}
		return tm, nil
	}
	err = readNameQueryObject(&tm, contentNode)
	if err != nil {
		return tm, err
	}
	countersNode := searchNode(contentNode, "counters")
	if countersNode == nil {
		return tm, errors.New("template has no counters")
	}
	metrics := make([]Metric, 0)
	flattenCounters(countersNode, &metrics, make([]string, 0))
	addEndpoints(&tm, searchNode(contentNode, "endpoints"), make([]string, 0))
	addExportOptions(&tm, searchNode(contentNode, "export_options"))
	addOverride(&tm, searchNode(contentNode, "override"))
	if searchNode(contentNode, "plugins") != nil {
		if err := readPlugins(data, &tm); err != nil {
			return tm, err
		}
	}

	tm.metrics = metrics
	return tm, nil
}

func addOverride(tm *Model, n ast.Node) {
	if n == nil {
		return
	}

	if tm.Override == nil {
		tm.Override = make(map[string]string)
	}
	sn, ok := n.(*ast.SequenceNode)
	if ok {
		for _, child := range sn.Values {
			mn, ok := child.(*ast.MappingNode)
			if ok {
				if len(mn.Values) == 0 {
					continue
				}
				key := node.ToString(mn.Values[0].Key)
				val := node.ToString(mn.Values[0].Value)
				tm.Override[key] = val
			}
		}
	}
}

type metricProvider interface {
	NewMetrics() []plugin.DerivedMetric
}

func readPlugins(data []byte, model *Model) error {
	template, err := tree.LoadYaml(data)
	if err != nil {
		return fmt.Errorf("failed to LoadYaml err: %w", err)
	}
	template.PreprocessTemplate()

	opts := options.New()
	var ee []error
	for _, params := range template.GetChildS("plugins").GetChildren() {
		name := params.GetNameS()
		if name == "" {
			name = params.GetContentS()
			params.SetNameS(name)
		}
		abc := plugin.New("", opts, params, template, model.Object, nil)
		p := collector.GetBuiltinPlugin(name, abc)
		if p == nil {
			model.customPlugins = append(model.customPlugins, params)
			continue
		}
		if err := p.Init(conf.Remote{}); err != nil {
			ee = append(ee, err)
			continue
		}
		if lp, ok := p.(plugin.LabelProvider); ok {
			model.pluginLabels = append(model.pluginLabels, lp.NewLabels()...)
		}
		if mp, ok := p.(metricProvider); ok {
			if name == "MetricAgent" {
				model.PluginMetrics = append(model.PluginMetrics, mp.NewMetrics()...)
			} else {
				model.MultiplierMetrics = append(model.MultiplierMetrics, mp.NewMetrics()...)
			}
		}
	}
	return errors.Join(ee...)
}

func readNameQueryObject(tm *Model, root ast.Node) error {
	nameNode := searchNode(root, "name")
	if nameNode != nil {
		tm.Name = node.ToString(nameNode)
	}
	queryNode := searchNode(root, "query")
	if queryNode != nil {
		tm.Query = node.ToString(queryNode)
	}
	objectNode := searchNode(root, "object")
	if objectNode != nil {
		tm.Object = node.ToString(objectNode)
	}
	if tm.Name == "" {
		return errors.New("template has no name")
	}
	if tm.Query == "" {
		return errors.New("template has no query")
	}
	// A template with query=prometheus is allowed to have no object
	if tm.Object == "" && tm.Query != "prometheus" {
		return errors.New("template has no object")
	}
	return nil
}

func addEndpoints(tm *Model, n ast.Node, parents []string) {
	if n == nil {
		return
	}
	sn, ok := n.(*ast.SequenceNode)
	if ok {
		for _, ikn := range sn.Values {
			mn, ok := ikn.(*ast.MappingNode)
			if ok {
				query := node.ToString(mn.Values[0].Key)
				metrics := make([]Metric, 0)
				countersNode := searchNode(mn, "counters")
				flattenCounters(countersNode, &metrics, parents)
				ep := &Endpoint{Query: query, Metrics: metrics}
				tm.Endpoints = append(tm.Endpoints, ep)
			}
		}
	}
}

func searchNode(r ast.Node, key string) ast.Node {
	if mn, ok := r.(*ast.MappingNode); ok {
		for _, child := range mn.Values {
			if node.ToString(child.Key) == key {
				return child.Value
			}
		}
	}

	return nil
}

func addExportOptions(tm *Model, n ast.Node) {
	if n == nil {
		return
	}
	instanceKeys := searchNode(n, "instance_keys")
	if instanceKeys != nil {
		sn, ok := instanceKeys.(*ast.SequenceNode)
		if ok {
			for _, ikn := range sn.Values {
				tm.ExportOptions.InstanceKeys = append(tm.ExportOptions.InstanceKeys, node.ToString(ikn))
			}
		}
	}
	instanceLabels := searchNode(n, "instance_labels")
	if instanceLabels != nil {
		sn, ok := instanceLabels.(*ast.SequenceNode)
		if ok {
			for _, ikn := range sn.Values {
				tm.ExportOptions.InstanceLabels = append(tm.ExportOptions.InstanceLabels, node.ToString(ikn))
			}
		}
	}
}

func flattenCounters(n ast.Node, metrics *[]Metric, parents []string) {
	switch n.Type() { //nolint:exhaustive
	case ast.MappingType:
		mn := n.(*ast.MappingNode)
		key := node.ToString(mn.Values[0].Key)
		if key == "hidden_fields" || key == "filter" {
			return
		}
		parents = append(parents, key)
		flattenCounters(mn.Values[0].Value, metrics, parents)
	case ast.SequenceType:
		sn := n.(*ast.SequenceNode)
		for _, c := range sn.Values {
			flattenCounters(c, metrics, parents)
		}
	case ast.StringType:
		*metrics = append(*metrics, newMetric(n, parents))
	default:
		// ignore
	}
}

var sigilReplacer = strings.NewReplacer("^", "", "- ", "")

func newMetric(n ast.Node, parents []string) Metric {
	// separate left and right and remove all sigils
	text := node.ToString(n)
	noSigils := sigilReplacer.Replace(text)
	before, after, found := strings.Cut(noSigils, "=>")
	column := n.GetToken().Position.Column
	m := Metric{
		line:     text,
		left:     strings.TrimSpace(noSigils),
		hasSigil: strings.Contains(text, "^"),
		column:   column,
		parents:  parents,
	}
	if found {
		m.left = strings.TrimSpace(before)
		m.right = trimComment(after)
		m.renameColumn = strings.Index(text, "=>") + column
	}
	return m
}

func trimComment(text string) string {
	before, _, found := strings.Cut(text, "#")
	if found {
		return strings.TrimSpace(before)
	}
	return strings.TrimSpace(text)
}
