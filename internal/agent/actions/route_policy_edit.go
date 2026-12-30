package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

// RoutePolicyEditRequest specifies interfaces to remove from and managed
// tunnels to append to a single Keenetic access policy via awg-manager.
type RoutePolicyEditRequest struct {
	PolicyName   string   `json:"policy_name"`
	RemoveIfaces []string `json:"remove_ifaces,omitempty"`
	AddTunnelIDs []string `json:"add_tunnel_ids,omitempty"`
}

type routePolicyEditResult struct {
	Policy     string   `json:"policy"`
	Removed    []string `json:"removed,omitempty"`
	Added      []string `json:"added,omitempty"`
	Interfaces []string `json:"interfaces"`
	Warnings   []string `json:"warnings,omitempty"`
}

func readPoliciesPreferFresh(ctx context.Context, c *awgmgr.Client) ([]awgmgr.AccessPolicy, error) {
	policies, err := c.AccessPoliciesFresh(ctx)
	if err != nil && awgmgr.IsEndpointMissing(err) {
		policies, err = c.AccessPolicies(ctx)
	}
	return policies, err
}

// RoutePolicyEditJSON removes dead/unwanted NDMS interface slots and/or appends
// managed tunnels to a named Keenetic access policy.
func RoutePolicyEditJSON(ctx context.Context, c *awgmgr.Client, req RoutePolicyEditRequest) (string, error) {
	if c == nil {
		return "", fmt.Errorf("route_policy_edit: awg-manager client is required")
	}
	policyName := strings.TrimSpace(req.PolicyName)
	if policyName == "" {
		return "", fmt.Errorf("route_policy_edit: policy_name is required")
	}
	if len(req.RemoveIfaces) == 0 && len(req.AddTunnelIDs) == 0 {
		return "", fmt.Errorf("route_policy_edit: at least one of remove_ifaces or add_tunnel_ids is required")
	}

	policies, err := readPoliciesPreferFresh(ctx, c)
	if err != nil {
		return "", fmt.Errorf("route_policy_edit: read policies: %w", err)
	}
	policy, ok := findAccessPolicy(policies, policyName)
	if !ok {
		return "", fmt.Errorf("route_policy_edit: policy %q not found", policyName)
	}

	res := routePolicyEditResult{Policy: policy.Name}

	for _, raw := range req.RemoveIfaces {
		iface := strings.TrimSpace(raw)
		if !safeNDMSName(iface) {
			return "", fmt.Errorf("route_policy_edit: invalid interface name %q", iface)
		}
		exactName := ""
		for _, link := range policy.Interfaces {
			if strings.EqualFold(strings.TrimSpace(link.Name), iface) {
				exactName = strings.TrimSpace(link.Name)
				break
			}
		}
		if exactName == "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("interface %q not present in policy %q", iface, policy.Name))
			continue
		}
		if err := c.DenyPolicyInterface(ctx, policy.Name, exactName); err != nil {
			return "", fmt.Errorf("route_policy_edit: deny %s/%s: %w", policy.Name, exactName, err)
		}
		res.Removed = append(res.Removed, exactName)
	}

	if len(req.AddTunnelIDs) > 0 {
		if len(res.Removed) > 0 {
			if refreshed, rerr := readPoliciesPreferFresh(ctx, c); rerr == nil {
				if p, found := findAccessPolicy(refreshed, policy.Name); found {
					policy = p
				}
			} else {
				res.Warnings = append(res.Warnings, "refresh policies after remove failed: "+rerr.Error())
			}
		}
		all, err := c.TunnelsAll(ctx)
		if err != nil {
			return "", fmt.Errorf("route_policy_edit: read tunnels: %w", err)
		}
		polIfaces, err := c.PolicyInterfaces(ctx)
		if err != nil {
			return "", fmt.Errorf("route_policy_edit: read policy interfaces: %w", err)
		}
		resolver := newPolicyIfaceResolver(nil, polIfaces)
		curLen := len(policy.Interfaces)
		for _, rawID := range req.AddTunnelIDs {
			tid := strings.TrimSpace(rawID)
			if !safeTunnelID(tid) {
				return "", fmt.Errorf("route_policy_edit: invalid tunnel_id %q", tid)
			}
			var found *awgmgr.Tunnel
			for i := range all.Tunnels {
				if all.Tunnels[i].ID == tid {
					t := all.Tunnels[i]
					found = &t
					break
				}
			}
			if found == nil {
				return "", fmt.Errorf("route_policy_edit: tunnel %q not found", tid)
			}
			permitName, ok := resolver.permitName(found.NDMSName, found.InterfaceName, found.Name, found.ID)
			if !ok {
				return "", fmt.Errorf("route_policy_edit: tunnel %q has no selectable policy interface", tid)
			}
			if policyChainHasInterface(policy, permitName) {
				continue
			}
			if err := c.PermitPolicyInterface(ctx, policy.Name, permitName, curLen); err != nil {
				return "", fmt.Errorf("route_policy_edit: permit %s/%s (order %d): %w", policy.Name, permitName, curLen, err)
			}
			policy.Interfaces = append(policy.Interfaces, awgmgr.AccessPolicyInterface{Name: permitName, Order: curLen})
			curLen++
			res.Added = append(res.Added, permitName)
		}
	}

	afterPolicies, err := readPoliciesPreferFresh(ctx, c)
	if err != nil {
		res.Warnings = append(res.Warnings, "verify policies failed: "+err.Error())
	} else if after, ok := findAccessPolicy(afterPolicies, policy.Name); ok {
		for _, link := range after.Interfaces {
			res.Interfaces = append(res.Interfaces, strings.TrimSpace(link.Name))
		}
	}
	if res.Interfaces == nil {
		res.Interfaces = []string{}
	}

	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
