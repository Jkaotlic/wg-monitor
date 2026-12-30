package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/awgmgr"
)

// TunnelDetachRefsRequest detaches active references blocking deletion of a
// legacy tunnel: switching awg-manager's active default egress and/or removing
// orphaned 15-awg.json sing-box outbounds when sing-box router is inactive.
type TunnelDetachRefsRequest struct {
	TunnelID               string `json:"tunnel_id"`
	NewDefaultTunnelID     string `json:"new_default_tunnel_id,omitempty"`
	RemoveSingboxOutbounds bool   `json:"remove_singbox_outbounds,omitempty"`
}

type tunnelDetachRefsResult struct {
	TunnelID           string   `json:"tunnel_id"`
	DefaultSwitchedTo  string   `json:"default_switched_to,omitempty"`
	RemovedSingboxTags []string `json:"removed_singbox_tags,omitempty"`
	Warnings           []string `json:"warnings,omitempty"`
}

// TunnelDetachRefsJSON detaches external references blocking removal of a
// managed tunnel without modifying active sing-box routing.
func TunnelDetachRefsJSON(ctx context.Context, c *awgmgr.Client, req TunnelDetachRefsRequest) (string, error) {
	if c == nil {
		return "", fmt.Errorf("tunnel_detach_refs: awg-manager client is required")
	}
	tunnelID := strings.TrimSpace(req.TunnelID)
	newDefaultID := strings.TrimSpace(req.NewDefaultTunnelID)
	if !safeTunnelID(tunnelID) {
		return "", fmt.Errorf("tunnel_detach_refs: invalid tunnel_id %q", tunnelID)
	}
	if newDefaultID == "" && !req.RemoveSingboxOutbounds {
		return "", fmt.Errorf("tunnel_detach_refs: specify new_default_tunnel_id or remove_singbox_outbounds")
	}
	if newDefaultID != "" {
		if !safeTunnelID(newDefaultID) {
			return "", fmt.Errorf("tunnel_detach_refs: invalid new_default_tunnel_id %q", newDefaultID)
		}
		if strings.EqualFold(newDefaultID, tunnelID) {
			return "", fmt.Errorf("tunnel_detach_refs: new_default_tunnel_id must differ from tunnel_id")
		}
	}

	all, err := c.TunnelsAll(ctx)
	if err != nil {
		return "", fmt.Errorf("tunnel_detach_refs: read tunnels: %w", err)
	}
	var oldTun, dstTun *awgmgr.Tunnel
	for i := range all.Tunnels {
		t := all.Tunnels[i]
		if strings.EqualFold(t.ID, tunnelID) {
			cp := t
			oldTun = &cp
		}
		if newDefaultID != "" && strings.EqualFold(t.ID, newDefaultID) {
			cp := t
			dstTun = &cp
		}
	}
	oldIface := ""
	if oldTun != nil {
		oldIface = strings.TrimSpace(oldTun.InterfaceName)
	}

	res := tunnelDetachRefsResult{TunnelID: tunnelID}

	if newDefaultID != "" {
		if dstTun == nil {
			return "", fmt.Errorf("tunnel_detach_refs: destination tunnel %q not found", newDefaultID)
		}
		if !tunnelLooksStarted(*dstTun) {
			return "", fmt.Errorf("tunnel_detach_refs: destination tunnel %q is not running (status=%s)", dstTun.ID, dstTun.Status)
		}
		if !dstTun.DefaultRoute {
			if err := c.ToggleDefaultRoute(ctx, dstTun.ID); err != nil {
				return "", fmt.Errorf("tunnel_detach_refs: enable defaultRoute on %s: %w", dstTun.ID, err)
			}
		}
		if err := c.UpdateDownloadRoute(ctx, "awg", dstTun.ID); err != nil {
			if strings.Contains(err.Error(), "INVALID_DOWNLOAD_ROUTE") && strings.TrimSpace(dstTun.InterfaceName) != "" {
				if fbErr := c.UpdateDownloadRoute(ctx, "iface", dstTun.InterfaceName); fbErr != nil {
					return "", fmt.Errorf("tunnel_detach_refs: update download route to %s (fallback iface %s): %w", dstTun.ID, dstTun.InterfaceName, fbErr)
				}
			} else {
				return "", fmt.Errorf("tunnel_detach_refs: update download route to %s: %w", dstTun.ID, err)
			}
		}
		after, serr := c.Settings(ctx)
		if serr != nil {
			return "", fmt.Errorf("tunnel_detach_refs: verify settings after default switch: %w", serr)
		}
		got := ""
		if after != nil {
			got = after.ActiveDefaultTunnelID()
		}
		if !strings.EqualFold(got, dstTun.ID) && (dstTun.InterfaceName == "" || !strings.EqualFold(got, dstTun.InterfaceName)) {
			return "", fmt.Errorf("tunnel_detach_refs: default_egress did not switch to %s (got %q)", dstTun.ID, got)
		}
		res.DefaultSwitchedTo = dstTun.ID
	}

	if req.RemoveSingboxOutbounds {
		sb, sbErr := c.EffectiveSingboxRouter(ctx)
		if sbErr != nil {
			return "", fmt.Errorf("tunnel_detach_refs: read sing-box status: %w", sbErr)
		}
		if sb != nil && sb.Active {
			return "", fmt.Errorf("tunnel_detach_refs: sing-box router is active — refusing to remove 15-awg.json outbound automatically")
		}
		tags, err := c.SingboxAWGOutboundTags(ctx)
		if err != nil {
			return "", fmt.Errorf("tunnel_detach_refs: read 15-awg.json outbounds: %w", err)
		}
		matched := matchingSingboxAWGOutboundTags(tags, tunnelID, oldIface)
		for _, tag := range matched {
			if err := c.DeleteSingboxAWGOutbound(ctx, tag); err != nil {
				return "", fmt.Errorf("tunnel_detach_refs: delete 15-awg.json outbound %q: %w", tag, err)
			}
			res.RemovedSingboxTags = append(res.RemovedSingboxTags, tag)
		}
		if len(matched) == 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("no 15-awg.json outbound matched %s", tunnelID))
		}
	}

	if err := c.RoutingRefresh(ctx); err != nil {
		res.Warnings = append(res.Warnings, "routing/refresh: "+err.Error())
	}

	b, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
