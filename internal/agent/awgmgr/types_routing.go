package awgmgr

import (
	"encoding/json"
	"strings"
)

// DNSRouteEntry is one element of DNSRoute.Routes — explicit tunnel binding.
// `Interface` is the fresh kernel iface from /api/routing/tunnels (e.g.
// "nwg1", "eth3"). For managed tunnels `TunnelID` must use the stable
// AWG Manager routing/NDMS id when available; iface-only tunnelId values can
// be rejected by AWG Manager even when Interface itself is correct.
type DNSRouteEntry struct {
	Interface string `json:"interface"`
	TunnelID  string `json:"tunnelId"`
	Fallback  string `json:"fallback,omitempty"`
}

// DNSRoute mirrors one entry of /api/dns-routes/list .data[]. A rule with
// Routes=nil falls through to the global engine policy (HRPolicyName for
// hydraroute). Setting an explicit Routes converts it to direct routing.
//
// All fields are preserved verbatim on update (awg-manager treats update
// as full-replace) — never drop unknown fields.
type DNSRoute struct {
	ID                 string          `json:"id"`
	Name               string          `json:"name"`
	Domains            []string        `json:"domains"`
	Subnets            []string        `json:"subnets,omitempty"`
	ManualDomains      []string        `json:"manualDomains"`
	ManualText         string          `json:"manualText,omitempty"`
	Routes             []DNSRouteEntry `json:"routes"`
	Enabled            bool            `json:"enabled"`
	CreatedAt          string          `json:"createdAt"`
	UpdatedAt          string          `json:"updatedAt"`
	Backend            string          `json:"backend"` // "hydraroute" | "ndms" — engine, not tunnel
	HRRouteMode        string          `json:"hrRouteMode,omitempty"`
	HRPolicyName       string          `json:"hrPolicyName,omitempty"`
	HRPolicyInterfaces []string        `json:"hrPolicyInterfaces,omitempty"`
	ReadOnly           bool            `json:"-"` // Projected from local HR Neo files, without an API rule ID.
}

func (r *DNSRoute) UnmarshalJSON(data []byte) error {
	type alias DNSRoute
	var raw struct {
		alias
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = DNSRoute(raw.alias)
	r.Enabled = true
	if raw.Enabled != nil {
		r.Enabled = *raw.Enabled
	}
	return nil
}

// StaticRoute mirrors one entry of /api/static-routes/list .data[].
// CRITICAL: bind field is `tunnelID` with CAPITAL D (different from DNS).
type StaticRoute struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	TunnelID string   `json:"tunnelID"`
	Subnets  []string `json:"subnets"`
	Fallback string   `json:"fallback,omitempty"`
	Enabled  bool     `json:"enabled"`
}

func (r *StaticRoute) UnmarshalJSON(data []byte) error {
	type alias StaticRoute
	var raw struct {
		alias
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = StaticRoute(raw.alias)
	r.Enabled = true
	if raw.Enabled != nil {
		r.Enabled = *raw.Enabled
	}
	return nil
}

// RoutingTunnel mirrors one entry of /api/routing/tunnels .data[].
// `Iface` is the canonical bind value used in DNSRoute.Routes and StaticRoute.TunnelID.
type RoutingTunnel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Iface     string `json:"iface"`
	Type      string `json:"type"`   // "managed" | "system" | "wan"
	Status    string `json:"status"` // "running" | "up" | "down" | …
	Available bool   `json:"available"`
}

type PresetsListResponse struct {
	Presets []Preset `json:"presets"`
}

type Preset struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Category string        `json:"category"`
	Engines  PresetEngines `json:"engines"`
}

type PresetEngines struct {
	DNS        PresetDNSEngine        `json:"dns"`
	HydraRoute PresetHydraRouteEngine `json:"hydraroute"`
}

type PresetDNSEngine struct {
	Domains []string `json:"domains"`
}

type PresetHydraRouteEngine struct {
	GeoTags []string `json:"geoTags"`
}

// AccessPolicy mirrors one entry of /api/routing/access-policies .data[].
//
// The interface chain here IS the binding for every DNS rule with
// hrRouteMode=="policy": awg-manager keeps it on the policy, not on the rule.
// A rule's own hrPolicyInterfaces field belongs to hrRouteMode=="interface"
// and is empty for policy-mode rules — reading it for them yields nothing,
// which is exactly the bug this type exists to fix.
type AccessPolicy struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description"`
	Standalone  bool                    `json:"standalone"`
	Interfaces  []AccessPolicyInterface `json:"interfaces"`
	DeviceCount int                     `json:"deviceCount"`
	IsStandard  bool                    `json:"isStandard"`
}

// AccessPolicyInterface is one link of a policy's priority chain.
//
// Name is the NDMS/RCI interface name ("OpkgTun11", "Wireguard0",
// "GigabitEthernet1") — NOT the kernel iface ("opkgtun11", "nwg0", "eth3")
// that /api/routing/tunnels and DNS route bindings use. Label is the human
// name and equals the tunnel's name for managed tunnels.
//
// Order is the priority: lower wins, and the first link that is up carries the
// policy's traffic.
type AccessPolicyInterface struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Order int    `json:"order"`
}

// PolicyInterface mirrors /api/routing/policy-interfaces .data[] — the
// catalogue of interfaces a policy may reference, with live up/down state.
// It is also the only authoritative source of the exact interface name
// /api/access-policies/permit accepts.
type PolicyInterface struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Up    bool   `json:"up"`
}

// ClientRoute mirrors one entry of GET /api/client-routes .data[].
type ClientRoute struct {
	ID             string `json:"id"`
	ClientIP       string `json:"clientIp"`
	ClientHostname string `json:"clientHostname"`
	TunnelID       string `json:"tunnelId"`
	Fallback       string `json:"fallback,omitempty"`
	Enabled        bool   `json:"enabled"`
}

func (r *ClientRoute) UnmarshalJSON(data []byte) error {
	type alias ClientRoute
	var raw struct {
		alias
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = ClientRoute(raw.alias)
	r.Enabled = true
	if raw.Enabled != nil {
		r.Enabled = *raw.Enabled
	}
	return nil
}

// AutolistStatus mirrors /api/autolist/status .data.autolistStatus.
type AutolistStatus struct {
	Installed     bool   `json:"installed"`
	Enabled       bool   `json:"enabled"`
	Running       bool   `json:"running"`
	CaptureActive bool   `json:"captureActive"`
	CapturePaused bool   `json:"capturePaused"`
	AddsUsedHour  int    `json:"addsUsedHour"`
	LastError     string `json:"lastError"`
}

type autolistStatusEnvelope struct {
	AutolistStatus AutolistStatus `json:"autolistStatus"`
}

// AWGMRouteStatus mirrors /api/firc/status and /api/awgm-route/status .data
// introduced in awg-manager v2.21.x+ (AWGM Route / firc).
type AWGMRouteStatus struct {
	State            string   `json:"state,omitempty"`
	Installed        bool     `json:"installed"`
	Enabled          bool     `json:"enabled"`
	Selected         bool     `json:"selected"`
	Active           bool     `json:"active"`
	Running          bool     `json:"running"`
	Mode             string   `json:"mode,omitempty"`
	Version          string   `json:"version,omitempty"`
	RuleCount        int      `json:"ruleCount,omitempty"`
	GroupsCount      int      `json:"groupsCount,omitempty"`
	DNSProxyEndpoint string   `json:"dnsProxyEndpoint,omitempty"`
	Policies         []string `json:"policies,omitempty"`
}

// IsInstalled reports whether AWGM Route (firc) is installed, handling both
// legacy `installed: true` and awg-manager 2.22+ `state: "ready"` payloads.
func (s *AWGMRouteStatus) IsInstalled() bool {
	return s != nil && (s.Installed || s.IsActive() || s.IsEnabled() || strings.EqualFold(strings.TrimSpace(s.State), "ready"))
}

// IsEnabled reports whether AWGM Route (firc) is enabled or selected as the
// router's active routing engine.
func (s *AWGMRouteStatus) IsEnabled() bool {
	return s != nil && (s.Enabled || s.Selected)
}

// IsActive reports whether AWGM Route (firc) is actively routing traffic.
func (s *AWGMRouteStatus) IsActive() bool {
	return s != nil && (s.Active || s.Running)
}

// EffectiveRuleCount returns ruleCount when reported, otherwise groupsCount
// from /api/firc/status.
func (s *AWGMRouteStatus) EffectiveRuleCount() int {
	if s == nil {
		return 0
	}
	if s.RuleCount > 0 {
		return s.RuleCount
	}
	return s.GroupsCount
}

// FircGroup mirrors one entry of GET /api/firc/groups .data[].
type FircGroup struct {
	ID         string
	Name       string
	Interfaces []string
	Enable     bool
	Live       bool
	Active     bool
}

func (g *FircGroup) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Interface json.RawMessage `json:"interface"`
		Enable    bool            `json:"enable"`
		Live      bool            `json:"live"`
		Active    bool            `json:"active"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	g.ID = raw.ID
	g.Name = raw.Name
	g.Enable = raw.Enable
	g.Live = raw.Live
	g.Active = raw.Active
	g.Interfaces = parseFlexInterfaces(raw.Interface)
	return nil
}

func parseFlexInterfaces(raw json.RawMessage) []string {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return splitInterfaceChain(single)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		var out []string
		for _, item := range list {
			out = append(out, splitInterfaceChain(item)...)
		}
		return out
	}
	return nil
}

func splitInterfaceChain(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	}) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// AWGOutboundTag mirrors one entry of GET /api/singbox/awg-outbounds/tags.
type AWGOutboundTag struct {
	Tag             string `json:"tag"`
	Iface           string `json:"iface"`
	Kind            string `json:"kind"`
	Label           string `json:"label"`
	DNSViaInterface bool   `json:"dnsViaInterface"`
}
