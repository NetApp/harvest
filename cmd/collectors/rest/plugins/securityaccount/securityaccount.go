/*
 * Copyright NetApp Inc, 2023 All rights reserved
 */

package securityaccount

import (
	"fmt"
	"github.com/netapp/harvest/v2/cmd/collectors"
	"github.com/netapp/harvest/v2/cmd/poller/plugin"
	"github.com/netapp/harvest/v2/cmd/tools/rest"
	"github.com/netapp/harvest/v2/pkg/collector"
	"github.com/netapp/harvest/v2/pkg/conf"
	"github.com/netapp/harvest/v2/pkg/errs"
	"github.com/netapp/harvest/v2/pkg/matrix"
	"github.com/netapp/harvest/v2/third_party/tidwall/gjson"
	"log/slog"
	"time"
)

type SecurityAccount struct {
	*plugin.AbstractPlugin
	client *rest.Client
	query  string
}

func New(p *plugin.AbstractPlugin) plugin.Plugin {
	return &SecurityAccount{AbstractPlugin: p}
}

func (s *SecurityAccount) Init(remote conf.Remote) error {
	var err error

	if err := s.InitAbc(); err != nil {
		return err
	}

	clientTimeout := s.ParentParams.GetChildContentS("client_timeout")
	if clientTimeout == "" {
		clientTimeout = rest.DefaultTimeout
	}
	timeout, err := time.ParseDuration(clientTimeout)
	if err != nil {
		s.SLogger.Info("Using default timeout", slog.String("timeout", rest.DefaultTimeout))
	}
	if s.client, err = rest.New(conf.ZapiPoller(s.ParentParams), timeout, s.Auth); err != nil {
		return fmt.Errorf("failed to connect err=%w", err)
	}

	if _, err := s.client.Init(5, remote); err != nil {
		return err
	}

	s.query = "api/security/accounts"
	return nil
}

func (s *SecurityAccount) Run(dataMap map[string]*matrix.Matrix) ([]*matrix.Matrix, *collector.Metadata, error) {
	var (
		result                  []gjson.Result
		err                     error
		applicationToMethodMap  map[string][]string
		applicationToDetailsMap map[string]gjson.Result
	)

	data := dataMap[s.Object]
	href := rest.NewHrefBuilder().
		APIPath(s.query).
		Fields([]string{"applications"}).
		MaxRecords(collectors.DefaultBatchSize).
		Build()

	s.RequestMetadata.Reset()
	if result, err = collectors.InvokeRestCall(s.client, href); err != nil {
		return nil, nil, err
	}

	for _, securityAccount := range result {
		username := securityAccount.Get("name").ClonedString()
		svm := securityAccount.Get("owner.name").ClonedString()

		if !securityAccount.IsObject() {
			return nil, nil, errs.New(errs.ErrNoInstance, "security account is not an object. type="+securityAccount.Type.String())
		}

		// reset applicationToMethodMap map
		applicationToMethodMap = make(map[string][]string)
		applicationToDetailsMap = make(map[string]gjson.Result)
		// Parse application object and cache the details
		if applications := securityAccount.Get("applications"); applications.Exists() {
			for _, applicationDetail := range applications.Array() {
				application := applicationDetail.Get("application").ClonedString()
				applicationToDetailsMap[application] = applicationDetail
				if methodList := applicationDetail.Get("authentication_methods"); methodList.Exists() {
					for _, method := range methodList.Array() {
						applicationToMethodMap[application] = append(applicationToMethodMap[application], method.ClonedString())
					}
				}
			}
		}

		securityAccountKey := svm + username
		if securityAccountInstance := data.GetInstance(securityAccountKey); securityAccountInstance != nil {
			securityAccountInstance.SetExportable(false)

			for application, methods := range applicationToMethodMap {
				applicationDetail := applicationToDetailsMap[application]
				for _, method := range methods {
					var securityAccountNewInstance *matrix.Instance
					securityAccountNewKey := securityAccountKey + application + method
					if securityAccountNewInstance, err = data.NewInstance(securityAccountNewKey); err != nil {
						return nil, nil, fmt.Errorf("add instance failed for instance key %s err: %w", securityAccountNewKey, err)
					}

					for k, v := range securityAccountInstance.GetLabels() {
						securityAccountNewInstance.SetLabel(k, v)
					}
					securityAccountNewInstance.SetLabel("applications", application)
					securityAccountNewInstance.SetLabel("methods", method)

					if value := applicationDetail.Get("is_ns_switch_group"); value.Type == gjson.True || value.Type == gjson.False {
						securityAccountNewInstance.SetLabel("is_ns_switch_group", value.Raw)
					}

					if value := applicationDetail.Get("second_authentication_method"); value.Type == gjson.String {
						securityAccountNewInstance.SetLabel("second_authentication_method", value.ClonedString())
					}
				}
			}
		}
	}

	return []*matrix.Matrix{data}, &s.RequestMetadata, nil
}
