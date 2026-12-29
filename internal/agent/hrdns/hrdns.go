// Package hrdns detects and parses HydraRoute DNS (`hrdns`, SmartDNS-compatible)
// configuration and service state on Keenetic/Entware routers.
package hrdns

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Jkaotlic/wg-monitor/internal/agent/dnsref"
	"github.com/Jkaotlic/wg-monitor/internal/agent/keenetic"
)

const (
	defaultConfigPath = "/opt/etc/HydraRoute/dns/hrdns.conf"
	defaultInitScript = "/opt/etc/init.d/S09hrdns"
	defaultBinaryPath = "/opt/sbin/hrdns"
	defaultProcDir    = "/proc"

	maxConfigBytes   = 2 << 20
	maxIncludeDepth  = 4
	maxDomainSetSize = 2 << 20
)

// Status describes local HydraRoute DNS installation and runtime state.
type Status struct {
	Installed    bool
	Running      bool
	ConfigExists bool
}

// GroupSummary summarizes a non-default or interface-bound DNS group without
// exposing raw private server URLs or IPs.
type GroupSummary struct {
	Name        string
	Providers   []string
	Transport   string
	Interface   string
	Interfaces  []string
	HRNeoTarget string
	Domains     int
}

// ParsedConfig holds DNSEndpoints projected for monitoring plus group summaries.
type ParsedConfig struct {
	Endpoints []keenetic.DNSEndpoint
	Groups    []GroupSummary
	Warnings  []string
}

// Detector locates and parses local HydraRoute DNS (`hrdns`) configuration.
type Detector struct {
	ConfigPath string
	InitScript string
	BinaryPath string
	ProcDir    string
	IsRunning  func() bool
}

// NewDefault returns a Detector pointed at standard HydraRoute DNS Entware paths.
func NewDefault() *Detector {
	return &Detector{
		ConfigPath: defaultConfigPath,
		InitScript: defaultInitScript,
		BinaryPath: defaultBinaryPath,
		ProcDir:    defaultProcDir,
	}
}

func (d *Detector) configPath() string {
	if d != nil && strings.TrimSpace(d.ConfigPath) != "" {
		return d.ConfigPath
	}
	return defaultConfigPath
}

func (d *Detector) initScript() string {
	if d != nil && strings.TrimSpace(d.InitScript) != "" {
		return d.InitScript
	}
	return defaultInitScript
}

func (d *Detector) binaryPath() string {
	if d != nil && strings.TrimSpace(d.BinaryPath) != "" {
		return d.BinaryPath
	}
	return defaultBinaryPath
}

func (d *Detector) procDir() string {
	if d != nil && strings.TrimSpace(d.ProcDir) != "" {
		return d.ProcDir
	}
	return defaultProcDir
}

// Status reports whether hrdns is installed, configured, and currently running.
func (d *Detector) Status() Status {
	if d == nil {
		return Status{}
	}
	cfgExists := fileExists(d.configPath())
	installed := fileExists(d.initScript()) || fileExists(d.binaryPath()) || cfgExists
	running := false
	if installed {
		if d.IsRunning != nil {
			running = d.IsRunning()
		} else {
			running = procHasComm(d.procDir(), "hrdns")
		}
	}
	return Status{
		Installed:    installed,
		Running:      running,
		ConfigExists: cfgExists,
	}
}

type parsedServer struct {
	endpoint       keenetic.DNSEndpoint
	groups         []string
	excludeDefault bool
	bootstrap      bool
}

type rawState struct {
	servers      []parsedServer
	domainSets   map[string][]string
	groupRules   map[string][]string // groupName (lower) -> domain patterns mapped to this group
	hrneoTargets map[string]string   // groupName (lower) -> hrneo policy name
	warnings     []string
}

func (st *rawState) addWarning(code string) {
	if code != "" && !slices.Contains(st.warnings, code) {
		st.warnings = append(st.warnings, code)
	}
}

// ParseConfig reads and parses hrdns.conf (including bounded `conf-file` and
// `domain-set` references) and projects it into DNSEndpoints + GroupSummaries.
func (d *Detector) ParseConfig() (ParsedConfig, error) {
	if d == nil {
		return ParsedConfig{}, nil
	}
	st := &rawState{
		domainSets:   make(map[string][]string),
		groupRules:   make(map[string][]string),
		hrneoTargets: make(map[string]string),
	}
	visited := make(map[string]bool)
	if err := st.parseFile(d.configPath(), "", 0, visited); err != nil {
		return ParsedConfig{}, err
	}
	return st.project(), nil
}

func (st *rawState) parseFile(path, curGroup string, depth int, visited map[string]bool) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("hrdns conf-file include depth exceeds %d", maxIncludeDepth)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	content, exists, err := readLimited(path, maxConfigBytes)
	if err != nil || !exists {
		return err
	}
	baseDir := filepath.Dir(path)
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		tokens := splitConfTokens(line)
		if len(tokens) == 0 {
			continue
		}
		key := strings.ToLower(tokens[0])
		switch key {
		case "conf-file":
			if len(tokens) >= 2 {
				inc := resolveRelative(baseDir, tokens[1])
				if err := st.parseFile(inc, curGroup, depth+1, visited); err != nil {
					return err
				}
			}
		case "group-begin":
			if len(tokens) >= 2 {
				curGroup = strings.TrimSpace(tokens[1])
			}
		case "group-end":
			curGroup = ""
		case "domain-set":
			st.parseDomainSet(tokens[1:], baseDir)
		case "nameserver":
			st.parseNameserver(tokens[1:])
		case "domain-rules":
			st.parseDomainRules(tokens[1:])
		case "hrneo-target":
			if len(tokens) >= 3 {
				policy := strings.TrimSpace(tokens[1])
				group := strings.ToLower(strings.TrimSpace(tokens[2]))
				if policy != "" && group != "" {
					st.hrneoTargets[group] = policy
				}
			}
		case "force-qtype-soa":
			for _, arg := range tokens[1:] {
				if strings.TrimSpace(arg) == "65" {
					st.addWarning("force_qtype_soa_65")
					break
				}
			}
		case "rr-ttl-max":
			if len(tokens) >= 2 {
				if v, err := strconv.Atoi(strings.TrimSpace(tokens[1])); err == nil && v > 0 && v <= 60 {
					st.addWarning("rr_ttl_max_low")
				}
			}
		case "server", "server-tcp", "server-tls", "server-https", "server-quic":
			if srv, ok := parseServerLine(key, tokens[1:], curGroup); ok {
				prov := dnsref.IdentifyProvider(srv.endpoint.Host, srv.endpoint.SNI, srv.endpoint.URL)
				if srv.bootstrap && srv.endpoint.Type == "plain" && prov != "" && prov != "yandex" && prov != "custom" {
					st.addWarning("foreign_plain_bootstrap")
				}
				if !srv.bootstrap && prov == "adguard" {
					st.addWarning("adguard_upstream")
				}
				st.servers = append(st.servers, srv)
			}
		}
	}
	return nil
}

func (st *rawState) parseDomainSet(args []string, baseDir string) {
	var name, filePath string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-name", "-n":
			if i+1 < len(args) {
				name = strings.ToLower(strings.TrimSpace(args[i+1]))
				i++
			}
		case "-file", "-f":
			if i+1 < len(args) {
				filePath = resolveRelative(baseDir, args[i+1])
				i++
			}
		}
	}
	if name == "" || filePath == "" {
		return
	}
	body, exists, err := readLimited(filePath, maxDomainSetSize)
	if err != nil || !exists {
		return
	}
	var domains []string
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line != "" {
			domains = append(domains, normDomainPattern(line))
		}
	}
	if len(domains) > 0 {
		st.domainSets[name] = append(st.domainSets[name], domains...)
	}
}

func (st *rawState) parseNameserver(args []string) {
	if len(args) == 0 {
		return
	}
	spec := strings.TrimSpace(args[0])
	if !strings.HasPrefix(spec, "/") {
		return
	}
	parts := strings.Split(strings.Trim(spec, "/"), "/")
	if len(parts) < 2 {
		return
	}
	group := strings.ToLower(strings.TrimSpace(parts[len(parts)-1]))
	if group == "" || group == "-" {
		return
	}
	pattern := strings.TrimSpace(parts[0])
	if pattern == "" {
		return
	}
	st.addGroupPattern(group, pattern)
}

func (st *rawState) parseDomainRules(args []string) {
	if len(args) < 2 {
		return
	}
	spec := strings.TrimSpace(args[0])
	if !strings.HasPrefix(spec, "/") {
		return
	}
	pattern := strings.Trim(spec, "/")
	if pattern == "" {
		return
	}
	var group string
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "-nameserver" || args[i] == "-n" || args[i] == "-g" {
			group = strings.ToLower(strings.TrimSpace(args[i+1]))
			break
		}
	}
	if group == "" || group == "-" {
		return
	}
	st.addGroupPattern(group, pattern)
}

func (st *rawState) addGroupPattern(group, pattern string) {
	low := strings.ToLower(strings.TrimSpace(pattern))
	if low != "" {
		st.groupRules[group] = append(st.groupRules[group], low)
	}
}

func parseServerLine(directive string, args []string, curGroup string) (parsedServer, bool) {
	if len(args) == 0 {
		return parsedServer{}, false
	}
	target := strings.TrimSpace(args[0])
	if target == "" {
		return parsedServer{}, false
	}
	var ep keenetic.DNSEndpoint
	switch directive {
	case "server", "server-tcp":
		host, port := splitHostPortDefault(target, 53)
		if host == "" {
			return parsedServer{}, false
		}
		ep = keenetic.DNSEndpoint{Type: "plain", Host: host, Port: port}
	case "server-tls":
		host, port := splitHostPortDefault(target, 853)
		if host == "" {
			return parsedServer{}, false
		}
		ep = keenetic.DNSEndpoint{Type: "dot", Host: host, Port: port}
	case "server-quic":
		host, port := splitHostPortDefault(target, 853)
		if host == "" {
			return parsedServer{}, false
		}
		ep = keenetic.DNSEndpoint{Type: "doq", Host: host, Port: port}
	case "server-https":
		u, err := url.Parse(target)
		if err != nil || u.Hostname() == "" {
			return parsedServer{}, false
		}
		ep = keenetic.DNSEndpoint{Type: "doh", URL: target}
	default:
		return parsedServer{}, false
	}

	srv := parsedServer{endpoint: ep}
	if curGroup != "" {
		srv.groups = append(srv.groups, strings.ToLower(curGroup))
	}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "-exclude-default-group", "-e":
			srv.excludeDefault = true
		case "-bootstrap-dns", "-b":
			srv.bootstrap = true
		case "-group", "-g":
			if i+1 < len(args) {
				g := strings.ToLower(strings.TrimSpace(args[i+1]))
				if g != "" && !slices.Contains(srv.groups, g) {
					srv.groups = append(srv.groups, g)
				}
				i++
			}
		case "-host-name", "-hn", "-tls-host-verify":
			if i+1 < len(args) {
				if srv.endpoint.SNI == "" {
					srv.endpoint.SNI = strings.TrimSpace(args[i+1])
				}
				i++
			}
		case "-interface", "-if":
			if i+1 < len(args) {
				srv.endpoint.NDMSName = strings.TrimSpace(args[i+1])
				i++
			}
		}
	}
	return srv, true
}

func (st *rawState) project() ParsedConfig {
	var out ParsedConfig
	ruSet := make(map[string]bool)
	for _, z := range dnsref.RUZones() {
		ruSet[strings.ToLower(z)] = true
	}

	groupRUZones := make(map[string][]string)
	groupCustomCount := make(map[string]int)
	for group, patterns := range st.groupRules {
		seenDom := make(map[string]bool)
		addDom := func(pat string) {
			dom := normDomainPattern(pat)
			if dom == "" || seenDom[dom] {
				return
			}
			seenDom[dom] = true
			if ruSet[dom] {
				groupRUZones[group] = append(groupRUZones[group], dom)
			} else {
				groupCustomCount[group]++
			}
		}
		for _, pat := range patterns {
			if strings.HasPrefix(pat, "domain-set:") {
				setName := strings.TrimPrefix(pat, "domain-set:")
				for _, dom := range st.domainSets[setName] {
					addDom(dom)
				}
				continue
			}
			addDom(pat)
		}
	}

	type groupAccum struct {
		providers   []string
		transport   string
		iface       string
		interfaces  []string
		hrneoTarget string
		domains     int
	}
	groups := make(map[string]*groupAccum)

	for _, srv := range st.servers {
		if srv.bootstrap && !hasClientGroup(srv.groups) {
			continue
		}
		// Default (global/foreign) membership: SmartDNS puts every non-excluded
		// server into the default group unless -exclude-default-group is set.
		if !srv.excludeDefault {
			ep := srv.endpoint
			ep.Zone = ""
			out.Endpoints = append(out.Endpoints, ep)
		} else if srv.endpoint.NDMSName != "" && !srv.bootstrap {
			// Ensure VPN-bound hrdns 3.0 group upstreams (which carry
			// -exclude-default-group -interface nwgX) are actually probed by
			// checks/dns instead of being silently dropped.
			ep := srv.endpoint
			ep.Zone = ""
			out.Endpoints = append(out.Endpoints, ep)
		}

		// RU-zone scoped endpoints for every group mapped to RU TLDs.
		emittedRU := make(map[string]bool)
		for _, g := range srv.groups {
			for _, z := range groupRUZones[g] {
				if emittedRU[z] {
					continue
				}
				emittedRU[z] = true
				ep := srv.endpoint
				ep.Zone = z
				out.Endpoints = append(out.Endpoints, ep)
			}

			// Collect privacy-safe group summary for non-pure-RU groups,
			// HR-Neo-targeted groups, or VPN-bound groups.
			customN := groupCustomCount[g]
			hrTarget := st.hrneoTargets[g]
			if customN == 0 && hrTarget == "" && srv.endpoint.NDMSName == "" {
				continue
			}
			acc := groups[g]
			if acc == nil {
				acc = &groupAccum{domains: customN, hrneoTarget: hrTarget}
				groups[g] = acc
			}
			if acc.hrneoTarget == "" && hrTarget != "" {
				acc.hrneoTarget = hrTarget
			}
			prov := dnsref.IdentifyProvider(srv.endpoint.Host, srv.endpoint.SNI, srv.endpoint.URL)
			if !slices.Contains(acc.providers, prov) {
				acc.providers = append(acc.providers, prov)
			}
			if srv.endpoint.NDMSName != "" {
				if acc.iface == "" {
					acc.iface = srv.endpoint.NDMSName
				}
				if !slices.Contains(acc.interfaces, srv.endpoint.NDMSName) {
					acc.interfaces = append(acc.interfaces, srv.endpoint.NDMSName)
				}
			}
			acc.transport = mergeTransportLabel(acc.transport, srv.endpoint.Type)
		}
	}

	groupNames := make([]string, 0, len(groups))
	for name := range groups {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)
	for _, name := range groupNames {
		acc := groups[name]
		sort.Strings(acc.providers)
		sort.Strings(acc.interfaces)
		out.Groups = append(out.Groups, GroupSummary{
			Name:        name,
			Providers:   acc.providers,
			Transport:   acc.transport,
			Interface:   acc.iface,
			Interfaces:  acc.interfaces,
			HRNeoTarget: acc.hrneoTarget,
			Domains:     acc.domains,
		})
	}
	if len(st.warnings) > 0 {
		out.Warnings = append([]string(nil), st.warnings...)
		sort.Strings(out.Warnings)
	}
	return out
}

func hasClientGroup(groups []string) bool {
	for _, g := range groups {
		if g != "" && g != "bootstrap" {
			return true
		}
	}
	return false
}

func mergeTransportLabel(cur, next string) string {
	if cur == "" || cur == next {
		return next
	}
	if cur == "mixed" {
		return cur
	}
	return "mixed"
}

func splitHostPortDefault(raw string, def int) (string, int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0
	}
	if h, p, err := net.SplitHostPort(s); err == nil {
		port, perr := strconv.Atoi(p)
		if perr != nil || port < 1 || port > 65535 {
			return "", 0
		}
		return strings.Trim(h, "[]"), port
	}
	return strings.Trim(s, "[]"), def
}

func normDomainPattern(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "*.")
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, ".")
	return s
}

func resolveRelative(baseDir, p string) string {
	p = strings.Trim(strings.TrimSpace(p), `"'`)
	if p == "" || filepath.IsAbs(p) || baseDir == "" {
		return p
	}
	return filepath.Join(baseDir, p)
}

func splitConfTokens(line string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' {
			break
		}
		if c == ' ' || c == '\t' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func readLimited(path string, maxBytes int64) (string, bool, error) {
	// #nosec G304 -- config path comes from local Entware Detector config.
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", true, err
	}
	if int64(len(body)) > maxBytes {
		return "", true, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return string(body), true, nil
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
		// #nosec G304 -- reading local /proc/<pid>/comm for process detection.
		b, err := os.ReadFile(filepath.Join(procDir, entry.Name(), "comm"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(b)) == target {
			return true
		}
	}
	return false
}
