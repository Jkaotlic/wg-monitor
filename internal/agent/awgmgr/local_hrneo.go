package awgmgr

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	defaultHRNeoConfigDir  = "/opt/etc/HydraRoute"
	defaultHRNeoInitScript = "/opt/etc/init.d/S99hrneo"
	defaultHRNeoBinaryPath = "/opt/bin/hrneo"
	defaultHRNeoProcDir    = "/proc"

	maxHRNeoDomainConfBytes = 8 << 20
	maxHRNeoIPListBytes     = 4 << 20
)

// LocalHRNeoFallback reads HydraRoute Neo state and rules directly from Entware
// when awg-manager (2.21.x+) no longer exposes /api/system/hydraroute-status,
// /api/system/hydraroute-control, or HydraRoute entries in /api/dns-routes/list.
type LocalHRNeoFallback struct {
	ConfigDir  string
	InitScript string
	BinaryPath string
	ProcDir    string

	// Optional hooks for unit testing without touching the host OS.
	IsRunning  func() bool
	RunControl func(ctx context.Context, action string) error
}

// NewDefaultLocalHRNeo returns a LocalHRNeoFallback pointed at the standard
// Entware / HydraRoute Neo paths on Keenetic routers.
func NewDefaultLocalHRNeo() *LocalHRNeoFallback {
	return &LocalHRNeoFallback{
		ConfigDir:  defaultHRNeoConfigDir,
		InitScript: defaultHRNeoInitScript,
		BinaryPath: defaultHRNeoBinaryPath,
		ProcDir:    defaultHRNeoProcDir,
	}
}

func (f *LocalHRNeoFallback) configDir() string {
	if f != nil && strings.TrimSpace(f.ConfigDir) != "" {
		return f.ConfigDir
	}
	return defaultHRNeoConfigDir
}

func (f *LocalHRNeoFallback) initScript() string {
	if f != nil && strings.TrimSpace(f.InitScript) != "" {
		return f.InitScript
	}
	return defaultHRNeoInitScript
}

func (f *LocalHRNeoFallback) binaryPath() string {
	if f != nil && strings.TrimSpace(f.BinaryPath) != "" {
		return f.BinaryPath
	}
	return defaultHRNeoBinaryPath
}

func (f *LocalHRNeoFallback) procDir() string {
	if f != nil && strings.TrimSpace(f.ProcDir) != "" {
		return f.ProcDir
	}
	return defaultHRNeoProcDir
}

// Status checks locally whether HydraRoute Neo is installed and its hrneo
// daemon process is running.
func (f *LocalHRNeoFallback) Status() *HydraRouteStatus {
	if f == nil {
		return &HydraRouteStatus{}
	}
	installed := fileExists(f.initScript()) ||
		fileExists(f.binaryPath()) ||
		fileExists(filepath.Join(f.configDir(), "hrneo.conf"))
	running := false
	if installed {
		if f.IsRunning != nil {
			running = f.IsRunning()
		} else {
			running = procHasComm(f.procDir(), "hrneo")
		}
	}
	return &HydraRouteStatus{
		Installed: installed,
		Running:   running,
		LocalOnly: true,
	}
}

// ParseDNSRoutes reads HydraRoute Neo domain.conf and ip.list from ConfigDir
// and projects them into the DNSRoute shape consumed by route checks/snapshots.
func (f *LocalHRNeoFallback) ParseDNSRoutes() ([]DNSRoute, error) {
	return f.parseDNSRoutes(false)
}

func (f *LocalHRNeoFallback) parseDNSRoutes(requireComplete bool) ([]DNSRoute, error) {
	if f == nil {
		return nil, nil
	}
	dir := f.configDir()
	rules, err := parseHRNeoDomainConf(filepath.Join(dir, "domain.conf"))
	if err != nil {
		return nil, err
	}
	ipGroups, err := parseHRNeoIPList(filepath.Join(dir, "ip.list"))
	if err != nil {
		if requireComplete {
			return nil, err
		}
		// ip.list is supplementary; domain.conf alone still gives valid routing facts.
	} else {
		rules = mergeHRNeoIPGroups(rules, ipGroups)
	}
	if groupRules, gErr := parseHRNeoGroupsConf(dir); gErr == nil && len(groupRules) > 0 {
		rules = append(rules, groupRules...)
	} else if gErr != nil && requireComplete {
		return nil, gErr
	}
	return rules, nil
}

// Control invokes the local S99hrneo init script for an allowlisted action.
func (f *LocalHRNeoFallback) Control(ctx context.Context, action string) error {
	if f == nil {
		return fmt.Errorf("local hrneo fallback not configured")
	}
	act := strings.ToLower(strings.TrimSpace(action))
	switch act {
	case "start", "stop", "restart", "reload":
	default:
		return fmt.Errorf("unsupported hrneo control action %q", action)
	}
	if f.RunControl != nil {
		return f.RunControl(ctx, act)
	}
	script := f.initScript()
	if !fileExists(script) {
		return fmt.Errorf("hrneo init script not found: %s", script)
	}
	// #nosec G204 -- script is local configuration and act is strictly allowlisted above.
	out, err := exec.CommandContext(ctx, script, act).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s %s: %w (%s)", script, act, err, msg)
		}
		return fmt.Errorf("%s %s: %w", script, act, err)
	}
	return nil
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func procHasComm(procDir, target string) bool {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		commPath := filepath.Join(procDir, entry.Name(), "comm")
		// #nosec G304 -- reading local /proc/<pid>/comm for process detection.
		b, err := os.ReadFile(commPath)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(b)) == target {
			return true
		}
	}
	return false
}

func readFileLimited(path string, maxBytes int64) (string, bool, error) {
	// #nosec G304 -- path comes from local ConfigDir configuration.
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return "", true, err
	}
	if int64(len(body)) > maxBytes {
		return "", true, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return string(body), true, nil
}

func parseHRNeoDomainConf(path string) ([]DNSRoute, error) {
	text, exists, err := readFileLimited(path, maxHRNeoDomainConfBytes)
	if err != nil || !exists {
		return nil, err
	}
	var out []DNSRoute
	seenIDs := make(map[string]int)
	groupName := ""
	hasGroup := false

	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 64*1024), maxHRNeoDomainConfBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "##") {
			groupName = strings.TrimSpace(line[2:])
			hasGroup = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		slash := strings.LastIndex(line, "/")
		if slash <= 0 || slash == len(line)-1 {
			continue
		}
		left := line[:slash]
		target := strings.TrimSpace(line[slash+1:])
		if comma := strings.IndexByte(target, ','); comma >= 0 {
			target = strings.TrimSpace(target[:comma])
		}
		if target == "" {
			continue
		}
		rawDomains := strings.Split(left, ",")
		domains := make([]string, 0, len(rawDomains))
		for _, d := range rawDomains {
			if d = strings.TrimSpace(d); d != "" {
				domains = append(domains, d)
			}
		}
		if len(domains) == 0 {
			continue
		}
		name := groupName
		if !hasGroup || name == "" {
			name = fmt.Sprintf("rule-%d", lineNo)
		}
		baseID := "hr:" + name
		seenIDs[baseID]++
		id := baseID
		if seenIDs[baseID] > 1 {
			id = fmt.Sprintf("%s#%d", baseID, seenIDs[baseID])
		}
		route := DNSRoute{
			ID:       id,
			Name:     name,
			Domains:  domains,
			Enabled:  true,
			Backend:  "hydraroute",
			ReadOnly: true,
		}
		applyHRNeoTarget(&route, target)
		out = append(out, route)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type hrNeoIPGroup struct {
	groupName string
	target    string
	lineNo    int
	entries   []string
}

func parseHRNeoIPList(path string) ([]hrNeoIPGroup, error) {
	text, exists, err := readFileLimited(path, maxHRNeoIPListBytes)
	if err != nil || !exists {
		return nil, err
	}
	var (
		groups   []hrNeoIPGroup
		curGroup string
		curTgt   string
		curIdx   = -1
	)
	type groupKey struct {
		name   string
		target string
	}
	byKey := make(map[groupKey]int)

	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 64*1024), maxHRNeoIPListBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		// Как в HydraRoute (geodat.c): пустая строка, ## и любой # (включая
		// отключённый блок #/Target) немедленно закрывают текущую секцию.
		if line == "" {
			curTgt = ""
			curIdx = -1
			continue
		}
		if strings.HasPrefix(line, "##") {
			curGroup = strings.TrimSpace(line[2:])
			curTgt = ""
			curIdx = -1
			continue
		}
		if strings.HasPrefix(line, "#") {
			curTgt = ""
			curIdx = -1
			continue
		}
		if strings.HasPrefix(line, "/") {
			curTgt = strings.TrimSpace(line[1:])
			curIdx = -1
			if curTgt == "" {
				continue
			}
			if curGroup != "" {
				k := groupKey{name: strings.ToLower(curGroup), target: strings.ToLower(curTgt)}
				if idx, ok := byKey[k]; ok {
					curIdx = idx
					continue
				}
				groups = append(groups, hrNeoIPGroup{
					groupName: curGroup,
					target:    curTgt,
					lineNo:    lineNo,
				})
				curIdx = len(groups) - 1
				byKey[k] = curIdx
			} else {
				groups = append(groups, hrNeoIPGroup{
					groupName: "",
					target:    curTgt,
					lineNo:    lineNo,
				})
				curIdx = len(groups) - 1
			}
			continue
		}
		if curTgt == "" || curIdx < 0 {
			continue
		}
		groups[curIdx].entries = append(groups[curIdx].entries, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return groups, nil
}

func mergeHRNeoIPGroups(rules []DNSRoute, ipGroups []hrNeoIPGroup) []DNSRoute {
	if len(ipGroups) == 0 {
		return rules
	}
	type ruleKey struct {
		name   string
		target string
	}
	byKey := make(map[ruleKey]int, len(rules))
	usedIDs := make(map[string]int, len(rules))
	for i, r := range rules {
		usedIDs[r.ID]++
		tgt := r.HRPolicyName
		if tgt == "" && len(r.Routes) > 0 {
			tgt = r.Routes[0].Interface
		}
		if r.Name != "" && tgt != "" {
			k := ruleKey{name: strings.ToLower(r.Name), target: strings.ToLower(tgt)}
			if _, exists := byKey[k]; !exists {
				byKey[k] = i
			}
		}
	}
	for _, g := range ipGroups {
		if len(g.entries) == 0 || g.target == "" {
			continue
		}
		if g.groupName != "" {
			k := ruleKey{name: strings.ToLower(g.groupName), target: strings.ToLower(g.target)}
			if idx, ok := byKey[k]; ok {
				rules[idx].Subnets = append(rules[idx].Subnets, g.entries...)
				continue
			}
		}
		name := g.groupName
		if name == "" {
			name = fmt.Sprintf("ip-rule-%d", g.lineNo)
		}
		baseID := "hr-ip:" + name
		usedIDs[baseID]++
		id := baseID
		if usedIDs[baseID] > 1 {
			id = fmt.Sprintf("%s#%d", baseID, usedIDs[baseID])
		}
		route := DNSRoute{
			ID:       id,
			Name:     name,
			Subnets:  append([]string(nil), g.entries...),
			Enabled:  true,
			Backend:  "hydraroute",
			ReadOnly: true,
		}
		applyHRNeoTarget(&route, g.target)
		rules = append(rules, route)
	}
	return rules
}

var directIfaceRe = regexp.MustCompile(`(?i)^(nwg\d+|opkgtun\d+|wireguard\d+|wg\d+|awg\d+|tun\d+|isp|ppp\d+|pppoe\d+|openvpn\d+|sstp\d+|l2tp\d+|pptp\d+|proxy\d+|singbox\d+|awgmbox\d+|gigabitethernet\d+|cdcethernet\d+|usblte\d+|usbqmi\d+|bridge\d+|eth\d+|cdc_br\d+)$`)

// parseHRNeoGroupsConf parses HR Neo 4.0 groups.conf (if present) and expands
// referenced group domain list files (e.g. g1.list) into read-only DNSRoute entries.
func parseHRNeoGroupsConf(dir string) ([]DNSRoute, error) {
	path := filepath.Join(dir, "groups.conf")
	text, exists, err := readFileLimited(path, maxHRNeoIPListBytes)
	if err != nil || !exists {
		return nil, err
	}
	var out []DNSRoute
	seenIDs := make(map[string]int)
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 64*1024), maxHRNeoIPListBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		slash := strings.LastIndex(line, "/")
		if slash <= 0 || slash == len(line)-1 {
			continue
		}
		left := strings.TrimSpace(line[:slash])
		target := strings.TrimSpace(line[slash+1:])
		if comma := strings.IndexByte(target, ','); comma >= 0 {
			target = strings.TrimSpace(target[:comma])
		}
		if left == "" || target == "" {
			continue
		}
		var domains []string
		for _, tok := range strings.Split(left, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			// A token referencing a local *.list file expands its entries.
			if strings.HasSuffix(strings.ToLower(tok), ".list") && !strings.Contains(tok, "..") {
				listPath := tok
				if !filepath.IsAbs(listPath) {
					listPath = filepath.Join(dir, listPath)
				}
				if body, ok, lerr := readFileLimited(listPath, maxHRNeoIPListBytes); lerr == nil && ok {
					for _, raw := range strings.Split(body, "\n") {
						d := strings.TrimSpace(raw)
						if d == "" || strings.HasPrefix(d, "#") {
							continue
						}
						domains = append(domains, d)
					}
					continue
				}
			}
			domains = append(domains, tok)
		}
		if len(domains) == 0 {
			continue
		}
		name := fmt.Sprintf("group-%d", lineNo)
		if parts := strings.Split(left, ","); len(parts) == 1 {
			name = strings.TrimSuffix(filepath.Base(strings.TrimSpace(parts[0])), filepath.Ext(strings.TrimSpace(parts[0])))
		}
		baseID := "hr-grp:" + name
		seenIDs[baseID]++
		id := baseID
		if seenIDs[baseID] > 1 {
			id = fmt.Sprintf("%s#%d", baseID, seenIDs[baseID])
		}
		route := DNSRoute{
			ID:       id,
			Name:     name,
			Domains:  domains,
			Enabled:  true,
			Backend:  "hydraroute",
			ReadOnly: true,
		}
		applyHRNeoTarget(&route, target)
		out = append(out, route)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func looksLikeDirectInterface(target string) bool {
	return directIfaceRe.MatchString(strings.TrimSpace(target))
}

func applyHRNeoTarget(r *DNSRoute, target string) {
	if looksLikeDirectInterface(target) {
		r.HRRouteMode = "interface"
		r.HRPolicyName = ""
		r.Routes = []DNSRouteEntry{{Interface: target, TunnelID: target}}
		return
	}
	r.HRRouteMode = "policy"
	r.HRPolicyName = target
}
