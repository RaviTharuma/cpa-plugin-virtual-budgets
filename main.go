package main

/*
#include <stdint.h>

extern int32_t cliproxy_plugin_init_v2(void*, void*);
*/
import "C"

import (
	"fmt"
	"net/http"
	"sync"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var pluginVersion = "0.1.0"

func main() {}

type abiLifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
	PluginDir  string `json:"plugin_dir,omitempty"`
}

type abiRegistration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  abiCapabilities    `json:"capabilities"`
}

type abiCapabilities struct {
	FrontendAuthProvider          bool `json:"frontend_auth_provider"`
	FrontendAuthProviderExclusive bool `json:"frontend_auth_provider_exclusive"`
	FrontendAuthProviderOmitBody  bool `json:"frontend_auth_provider_omit_body"`
	RequestLifecyclePlugin        bool `json:"request_lifecycle_plugin"`
	UsagePlugin                   bool `json:"usage_plugin"`
	ManagementAPI                 bool `json:"management_api"`
}

type v2Instance struct {
	mu           sync.RWMutex
	mgr          *budgetManager
	shuttingDown bool
	inFlight     sync.WaitGroup
}

//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(host, plugin unsafe.Pointer) C.int32_t {
	inst := &v2Instance{}
	return C.int32_t(native.Init(host, plugin, inst.handleCall, inst.shutdown))
}

func (inst *v2Instance) shutdown() {
	inst.mu.Lock()
	inst.shuttingDown = true
	inst.mgr = nil
	inst.mu.Unlock()
	inst.inFlight.Wait()
}

func (inst *v2Instance) beginCall() (*budgetManager, func(), error) {
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	if inst.shuttingDown {
		return nil, nil, fmt.Errorf("%s plugin is shutting down", pluginName)
	}
	if inst.mgr == nil {
		return nil, nil, fmt.Errorf("%s plugin is not registered", pluginName)
	}
	inst.inFlight.Add(1)
	return inst.mgr, inst.inFlight.Done, nil
}

type usagePayload struct {
	APIKey           string `json:"api_key"`
	Model            string `json:"model"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
}

func (inst *v2Instance) handleCall(call *wire.Call) (*wire.Result, error) {
	switch call.Method() {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req abiLifecycleRequest
		if errDecode := call.Borrow(&req); errDecode != nil {
			return nil, errDecode
		}
		cfg, errCfg := parseConfig(req.ConfigYAML)
		if errCfg != nil {
			return nil, errCfg
		}
		inst.mu.Lock()
		if inst.shuttingDown {
			inst.mu.Unlock()
			return nil, fmt.Errorf("%s plugin is shutting down", pluginName)
		}
		inst.mgr = newBudgetManager(cfg)
		exclusive := cfg.Exclusive
		inst.mu.Unlock()
		return &wire.Result{Data: abiRegistration{
			SchemaVersion: pluginabi.SchemaVersion,
			Metadata: pluginapi.Metadata{
				Name:             pluginName,
				Version:          pluginVersion,
				Author:           "RaviTharuma",
				GitHubRepository: "https://github.com/RaviTharuma/cpa-plugin-virtual-budgets",
			},
			Capabilities: abiCapabilities{
				FrontendAuthProvider:          true,
				FrontendAuthProviderExclusive: exclusive,
				FrontendAuthProviderOmitBody:  true, // Opt out of body cloning (#7071).
				RequestLifecyclePlugin:        true,
				UsagePlugin:                   true,
				ManagementAPI:                 true,
			},
		}}, nil
	case pluginabi.MethodPluginQuiesce:
		return nil, nil
	case pluginabi.MethodFrontendAuthIdentifier:
		return &wire.Result{Data: map[string]string{"identifier": pluginName}}, nil
	case pluginabi.MethodFrontendAuthAuthenticate:
		m, done, errBegin := inst.beginCall()
		if errBegin != nil {
			return nil, errBegin
		}
		defer done()
		var req pluginapi.FrontendAuthRequest
		if errDecode := call.Borrow(&req); errDecode != nil {
			return nil, errDecode
		}
		key := extractBearerOrAPIKey(req.Headers)
		if key == "" {
			return &wire.Result{Data: pluginapi.FrontendAuthResponse{Authenticated: false}}, nil
		}
		ok, status, msg, name := m.authorize(key, "", "")
		if !ok {
			if status == http.StatusUnauthorized {
				return &wire.Result{Data: pluginapi.FrontendAuthResponse{Authenticated: false}}, nil
			}
			return nil, pluginabi.NewError("budget_exceeded", msg, status)
		}
		m.release(key)
		return &wire.Result{Data: pluginapi.FrontendAuthResponse{
			Authenticated: true,
			Principal:     name,
		}}, nil
	case pluginabi.MethodUsageHandle:
		m, done, errBegin := inst.beginCall()
		if errBegin != nil {
			return nil, errBegin
		}
		defer done()
		var u usagePayload
		if errDecode := call.Borrow(&u); errDecode == nil && u.APIKey != "" {
			m.recordCost(u.APIKey, u.Model, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
		}
		return &wire.Result{}, nil
	case pluginabi.MethodManagementRegister:
		return &wire.Result{Data: map[string]any{
			"routes": []map[string]string{
				{"method": "GET", "path": "/virtual-budgets/tokens"},
			},
		}}, nil
	case pluginabi.MethodManagementHandle:
		m, done, errBegin := inst.beginCall()
		if errBegin != nil {
			return nil, errBegin
		}
		defer done()
		body, _ := json.Marshal(map[string]any{"tokens": m.snapshots()})
		return &wire.Result{Data: map[string]any{
			"status_code": 200,
			"headers":     map[string][]string{"Content-Type": {"application/json"}},
			"body":        body,
		}}, nil
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown method: "+call.Method())
	}
}
