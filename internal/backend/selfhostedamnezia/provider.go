package selfhostedamnezia

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/ssh"

	"github.com/Jkaotlic/wg-monitor/internal/backend/sealedfile"
)

type Config struct {
	Enabled       bool     `yaml:"enabled"`
	StorePath     string   `yaml:"store_path"`
	Container     string   `yaml:"container"`
	Interface     string   `yaml:"interface"`
	EndpointHost  string   `yaml:"endpoint_host"`
	EndpointPort  int      `yaml:"endpoint_port"`
	ConfigPath    string   `yaml:"config_path"`
	ClientsPath   string   `yaml:"clients_path"`
	ServerPubPath string   `yaml:"server_public_key_path"`
	PSKPath       string   `yaml:"preshared_key_path"`
	DNS           []string `yaml:"dns"`
	SSHHost       string   `yaml:"ssh_host"`
	SSHPort       int      `yaml:"ssh_port"`
	SSHUser       string   `yaml:"ssh_user"`
	SSHPassword   string   `yaml:"ssh_password"`
}

type Instance struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Enabled       bool     `json:"enabled"`
	Container     string   `json:"container,omitempty"`
	Interface     string   `json:"interface,omitempty"`
	EndpointHost  string   `json:"endpoint_host"`
	EndpointPort  int      `json:"endpoint_port"`
	ConfigPath    string   `json:"config_path,omitempty"`
	ClientsPath   string   `json:"clients_path,omitempty"`
	ServerPubPath string   `json:"server_public_key_path,omitempty"`
	PSKPath       string   `json:"preshared_key_path,omitempty"`
	DNS           []string `json:"dns,omitempty"`
	SSHHost       string   `json:"ssh_host,omitempty"`
	SSHPort       int      `json:"ssh_port,omitempty"`
	SSHUser       string   `json:"ssh_user,omitempty"`
	SSHPassword   string   `json:"ssh_password,omitempty"`
	// SSHHostKey -- отпечаток ключа хоста (ssh.FingerprintSHA256, «SHA256:…»),
	// запомненный при первом удачном входе (v0.55, B2) или подтверждённый
	// админом (v0.56, C1). Пусто -- ещё не входили. Из формы не приходит.
	SSHHostKey string `json:"ssh_host_key,omitempty"`
	// SSHHostKeyPending -- отпечаток, который сервер предъявил вместо
	// доверенного и получил отказ (v0.56, C1), и когда это было. Доверенным он
	// становится только подтверждением админа именно этого отпечатка. Из
	// формы не приходит; смена адреса или порта SSH стирает его.
	SSHHostKeyPending   string    `json:"ssh_host_key_pending,omitempty"`
	SSHHostKeyPendingAt time.Time `json:"ssh_host_key_pending_at,omitzero"`
}

type Store struct {
	Version   int        `json:"version"`
	ActiveID  string     `json:"active_id,omitempty"`
	Instances []Instance `json:"instances"`
}

const DefaultStorePath = "/var/lib/wg-monitor/amnezia-selfhosted.json"

var instanceIDRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,15}$`)

func (c Config) withDefaults() Config {
	if c.Container == "" {
		c.Container = "amnezia-awg2"
	}
	if c.Interface == "" {
		c.Interface = "awg0"
	}
	if c.ConfigPath == "" {
		c.ConfigPath = "/opt/amnezia/awg/awg0.conf"
	}
	if c.ClientsPath == "" {
		c.ClientsPath = "/opt/amnezia/awg/clientsTable"
	}
	if c.ServerPubPath == "" {
		c.ServerPubPath = "/opt/amnezia/awg/wireguard_server_public_key.key"
	}
	if c.PSKPath == "" {
		c.PSKPath = "/opt/amnezia/awg/wireguard_psk.key"
	}
	if len(c.DNS) == 0 {
		c.DNS = []string{"1.1.1.1"}
	}
	c.SSHHost = strings.TrimSpace(c.SSHHost)
	if c.SSHHost != "" {
		if c.SSHPort == 0 {
			c.SSHPort = 22
		}
		if strings.TrimSpace(c.SSHUser) == "" {
			c.SSHUser = "root"
		}
	}
	return c
}

func (c Config) StorePathOrDefault() string {
	if strings.TrimSpace(c.StorePath) != "" {
		return strings.TrimSpace(c.StorePath)
	}
	return DefaultStorePath
}

func (c Config) ProviderConfig(inst Instance) Config {
	out := c
	out.Enabled = inst.Enabled
	if inst.Container != "" {
		out.Container = inst.Container
	}
	if inst.Interface != "" {
		out.Interface = inst.Interface
	}
	if inst.EndpointHost != "" {
		out.EndpointHost = inst.EndpointHost
	}
	if inst.EndpointPort != 0 {
		out.EndpointPort = inst.EndpointPort
	}
	if inst.ConfigPath != "" {
		out.ConfigPath = inst.ConfigPath
	}
	if inst.ClientsPath != "" {
		out.ClientsPath = inst.ClientsPath
	}
	if inst.ServerPubPath != "" {
		out.ServerPubPath = inst.ServerPubPath
	}
	if inst.PSKPath != "" {
		out.PSKPath = inst.PSKPath
	}
	if len(inst.DNS) > 0 {
		out.DNS = append([]string{}, inst.DNS...)
	}
	if inst.SSHHost != "" {
		out.SSHHost = inst.SSHHost
	}
	if inst.SSHPort != 0 {
		out.SSHPort = inst.SSHPort
	}
	if inst.SSHUser != "" {
		out.SSHUser = inst.SSHUser
	}
	if inst.SSHPassword != "" {
		out.SSHPassword = inst.SSHPassword
	}
	return out.withDefaults()
}

func (c Config) LegacyInstance() (Instance, bool) {
	cfg := c.withDefaults()
	if !cfg.Ready() {
		return Instance{}, false
	}
	return Instance{
		ID:            "default",
		Label:         "Self-hosted VPS",
		Enabled:       true,
		Container:     cfg.Container,
		Interface:     cfg.Interface,
		EndpointHost:  cfg.EndpointHost,
		EndpointPort:  cfg.EndpointPort,
		ConfigPath:    cfg.ConfigPath,
		ClientsPath:   cfg.ClientsPath,
		ServerPubPath: cfg.ServerPubPath,
		PSKPath:       cfg.PSKPath,
		DNS:           append([]string{}, cfg.DNS...),
		SSHHost:       cfg.SSHHost,
		SSHPort:       cfg.SSHPort,
		SSHUser:       cfg.SSHUser,
		SSHPassword:   cfg.SSHPassword,
	}, true
}

func (c Config) Ready() bool {
	c = c.withDefaults()
	return c.Enabled && c.Container != "" && c.Interface != "" && c.EndpointHost != "" && c.EndpointPort > 0
}

func LoadStore(path string, legacy Config) (Store, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		path = legacy.StorePathOrDefault()
	}
	body, err := sealedfile.ReadFile(path, sealedfile.DomainSelfHosted)
	if os.IsNotExist(err) {
		st := Store{Version: 1}
		if inst, ok := legacy.LegacyInstance(); ok {
			st.Instances = []Instance{inst}
			st.ActiveID = inst.ID
		}
		return st, nil
	}
	if err != nil {
		return Store{}, fmt.Errorf("read self-hosted Amnezia store: %w", err)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return Store{Version: 1}, nil
	}
	var st Store
	if err := json.Unmarshal(body, &st); err != nil {
		return Store{}, fmt.Errorf("parse self-hosted Amnezia store: %w", err)
	}
	st.normalize()
	return st, nil
}

func SaveStore(path string, st Store) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = DefaultStorePath
	}
	st.normalize()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create self-hosted Amnezia store dir: %w", err)
	}
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal self-hosted Amnezia store: %w", err)
	}
	body = append(body, '\n')
	// Атомарно, 0600, с fsync; с ключом шифрования -- шифр (v0.55, B1).
	if err := sealedfile.WriteFile(path, sealedfile.DomainSelfHosted, body); err != nil {
		return fmt.Errorf("write self-hosted Amnezia store: %w", err)
	}
	return nil
}

func (s *Store) Upsert(inst Instance) error {
	inst.ID = strings.ToLower(strings.TrimSpace(inst.ID))
	if !instanceIDRe.MatchString(inst.ID) {
		return fmt.Errorf("id %q must match ^[a-z][a-z0-9_-]{1,15}$", inst.ID)
	}
	inst.Label = strings.TrimSpace(inst.Label)
	if inst.Label == "" {
		inst.Label = inst.ID
	}
	inst.EndpointHost = strings.TrimSpace(inst.EndpointHost)
	if inst.EndpointHost == "" {
		return errors.New("endpoint_host is required")
	}
	if inst.EndpointPort <= 0 || inst.EndpointPort > 65535 {
		return errors.New("endpoint_port must be 1..65535")
	}
	for i, dns := range inst.DNS {
		inst.DNS[i] = strings.TrimSpace(dns)
	}
	inst.SSHHost = strings.TrimSpace(inst.SSHHost)
	inst.SSHUser = strings.TrimSpace(inst.SSHUser)
	if inst.SSHHost != "" {
		if inst.SSHPort == 0 {
			inst.SSHPort = 22
		}
		if inst.SSHPort < 1 || inst.SSHPort > 65535 {
			return errors.New("ssh_port must be 1..65535")
		}
		if inst.SSHUser == "" {
			inst.SSHUser = "root"
		}
		if strings.TrimSpace(inst.SSHPassword) == "" {
			return errors.New("ssh_password is required when ssh_host is set")
		}
	}
	s.normalize()
	for i := range s.Instances {
		if s.Instances[i].ID == inst.ID {
			if !inst.Enabled {
				inst.Enabled = s.Instances[i].Enabled
			}
			s.Instances[i] = mergeInstance(s.Instances[i], inst)
			if s.ActiveID == "" && s.Instances[i].Enabled {
				s.ActiveID = inst.ID
			}
			s.normalize()
			return nil
		}
	}
	if !inst.Enabled {
		inst.Enabled = true
	}
	s.Instances = append(s.Instances, inst)
	if s.ActiveID == "" {
		s.ActiveID = inst.ID
	}
	s.normalize()
	return nil
}

func (s *Store) Get(id string) (Instance, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	s.normalize()
	if id == "" {
		id = s.ActiveID
	}
	if id == "" && len(s.Instances) == 1 {
		id = s.Instances[0].ID
	}
	for _, inst := range s.Instances {
		if inst.ID == id {
			return inst, true
		}
	}
	return Instance{}, false
}

func (s *Store) EnabledInstances() []Instance {
	s.normalize()
	out := make([]Instance, 0, len(s.Instances))
	for _, inst := range s.Instances {
		if inst.Enabled {
			out = append(out, inst)
		}
	}
	return out
}

func (s *Store) Delete(id string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	next := s.Instances[:0]
	deleted := false
	for _, inst := range s.Instances {
		if inst.ID == id {
			deleted = true
			continue
		}
		next = append(next, inst)
	}
	s.Instances = next
	if s.ActiveID == id {
		s.ActiveID = ""
	}
	s.normalize()
	return deleted
}

func (s *Store) SetEnabled(id string, enabled bool) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	for i := range s.Instances {
		if s.Instances[i].ID == id {
			s.Instances[i].Enabled = enabled
			s.normalize()
			return true
		}
	}
	return false
}

func (s *Store) normalize() {
	if s.Version == 0 {
		s.Version = 1
	}
	seen := map[string]bool{}
	out := s.Instances[:0]
	activeSeen := false
	for _, inst := range s.Instances {
		inst.ID = strings.ToLower(strings.TrimSpace(inst.ID))
		if inst.ID == "" || seen[inst.ID] {
			continue
		}
		seen[inst.ID] = true
		inst.Label = strings.TrimSpace(inst.Label)
		if inst.Label == "" {
			inst.Label = inst.ID
		}
		inst.EndpointHost = strings.TrimSpace(inst.EndpointHost)
		if inst.EndpointHost == "" || inst.EndpointPort <= 0 {
			continue
		}
		inst.SSHHost = strings.TrimSpace(inst.SSHHost)
		inst.SSHUser = strings.TrimSpace(inst.SSHUser)
		// Пароль хранится как введён: пробел по краям -- его часть (BACK-06).
		inst.SSHHostKey = strings.TrimSpace(inst.SSHHostKey)
		inst.SSHHostKeyPending = strings.TrimSpace(inst.SSHHostKeyPending)
		if inst.SSHHostKeyPending == "" {
			inst.SSHHostKeyPendingAt = time.Time{}
		}
		if inst.SSHHost != "" {
			if inst.SSHPort == 0 {
				inst.SSHPort = 22
			}
			if inst.SSHUser == "" {
				inst.SSHUser = "root"
			}
		} else {
			inst.SSHHostKey, inst.SSHHostKeyPending, inst.SSHHostKeyPendingAt = "", "", time.Time{}
		}
		if inst.ID == s.ActiveID && inst.Enabled {
			activeSeen = true
		}
		out = append(out, inst)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	s.Instances = out
	if len(s.Instances) == 0 {
		s.ActiveID = ""
		return
	}
	if s.ActiveID == "" || !activeSeen {
		s.ActiveID = ""
		for _, inst := range s.Instances {
			if inst.Enabled {
				s.ActiveID = inst.ID
				return
			}
		}
	}
}

func mergeInstance(old, next Instance) Instance {
	if next.Label == "" {
		next.Label = old.Label
	}
	if next.Container == "" {
		next.Container = old.Container
	}
	if next.Interface == "" {
		next.Interface = old.Interface
	}
	if next.EndpointHost == "" {
		next.EndpointHost = old.EndpointHost
	}
	if next.EndpointPort == 0 {
		next.EndpointPort = old.EndpointPort
	}
	if next.ConfigPath == "" {
		next.ConfigPath = old.ConfigPath
	}
	if next.ClientsPath == "" {
		next.ClientsPath = old.ClientsPath
	}
	if next.ServerPubPath == "" {
		next.ServerPubPath = old.ServerPubPath
	}
	if next.PSKPath == "" {
		next.PSKPath = old.PSKPath
	}
	if len(next.DNS) == 0 {
		next.DNS = old.DNS
	}
	if next.SSHHost == "" {
		next.SSHHost = old.SSHHost
	}
	if next.SSHPort == 0 {
		next.SSHPort = old.SSHPort
	}
	if next.SSHUser == "" {
		next.SSHUser = old.SSHUser
	}
	if next.SSHPassword == "" {
		next.SSHPassword = old.SSHPassword
	}
	// Отпечаток ключа -- только для того же адреса SSH.
	if next.SSHHostKey == "" && next.SSHHost == old.SSHHost && next.SSHPort == old.SSHPort {
		next.SSHHostKey = old.SSHHostKey
		next.SSHHostKeyPending, next.SSHHostKeyPendingAt = old.SSHHostKeyPending, old.SSHHostKeyPendingAt
	}
	return next
}

type Runner interface {
	Run(ctx context.Context, args []string, stdin []byte) ([]byte, error)
}

type DockerRunner struct {
	Container string
}

const (
	maxDockerStdout = 8 << 20 // Configuration and the complete client table.
	maxDockerStderr = 64 << 10
)

var errDockerOutputLimit = errors.New("docker command exceeded its output limit")

type dockerOutput struct {
	buffer   bytes.Buffer
	limit    int
	cancel   context.CancelFunc
	exceeded bool
}

func (out *dockerOutput) Write(p []byte) (int, error) {
	if len(p) > out.limit-out.buffer.Len() {
		out.exceeded = true
		out.cancel()
		return 0, errDockerOutputLimit
	}
	return out.buffer.Write(p)
}

func dockerResult(args []string, stdout, stderr *dockerOutput, err error) ([]byte, error) {
	if stdout.exceeded || stderr.exceeded {
		return nil, errDockerOutputLimit
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.buffer.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.buffer.Bytes(), fmt.Errorf("docker %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.buffer.Bytes(), nil
}

func (r DockerRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	base := []string{"exec", "-i", r.Container}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.WaitDelay = 2 * time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout := dockerOutput{limit: maxDockerStdout, cancel: cancel}
	stderr := dockerOutput{limit: maxDockerStderr, cancel: cancel}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	return dockerResult(args, &stdout, &stderr, cmd.Run())
}

type RemoteDockerRunner struct {
	Host      string
	Port      int
	User      string
	Password  string
	Container string
	// HostKey -- проверка ключа хоста (v0.55, B2). Пустая политика -- вход
	// отказан: без проверки ключа пароль не уходит.
	HostKey HostKeyPolicy
}

func (r RemoteDockerRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	port := r.Port
	if port == 0 {
		port = 22
	}
	user := strings.TrimSpace(r.User)
	if user == "" {
		user = "root"
	}
	addr := net.JoinHostPort(strings.TrimSpace(r.Host), strconv.Itoa(port))
	rawConn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}
	stopRaw := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	_ = rawConn.SetDeadline(time.Now().Add(20 * time.Second))
	hk := &hostKeyCheck{policy: r.HostKey}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.Password(r.Password)},
		HostKeyCallback: hk.callback,
		Timeout:         15 * time.Second,
	}
	conn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	stopRaw()
	if err != nil {
		_ = rawConn.Close()
		switch {
		case hk.changed:
			// Отказанный ключ -- в ожидающие, чтобы админ увидел и подтвердил
			// именно его. Не записался -- отказ всё равно отказ.
			if r.HostKey.Refused != nil {
				_ = r.HostKey.Refused(hk.offered)
			}
			return nil, fmt.Errorf("ssh host key %s: %w", addr, ErrHostKeyChanged)
		case hk.refused:
			return nil, fmt.Errorf("ssh refused %s: %w", addr, errNoHostKeyPolicy)
		}
		return nil, fmt.Errorf("ssh auth %s: %w", addr, err)
	}
	_ = rawConn.SetDeadline(time.Time{})
	client := ssh.NewClient(conn, chans, reqs)
	stopClient := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopClient()
	defer client.Close()
	// Вход удался -- первый ключ запоминается до любой команды. Не записался --
	// команды нет: иначе следующий вход снова поверил бы любому ключу.
	if err := hk.remember(); err != nil {
		return nil, fmt.Errorf("ssh host key save %s: %w", addr, err)
	}
	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session %s: %w", addr, err)
	}
	defer session.Close()
	if stdin != nil {
		session.Stdin = bytes.NewReader(stdin)
	}
	stdout := dockerOutput{limit: maxDockerStdout, cancel: cancel}
	stderr := dockerOutput{limit: maxDockerStderr, cancel: cancel}
	session.Stdout, session.Stderr = &stdout, &stderr
	cmd := "docker exec -i " + shellQuote(r.Container) + " " + shellJoin(args)
	output, err := dockerResult(args, &stdout, &stderr, session.Run(cmd))
	if err != nil {
		return output, fmt.Errorf("remote %w", err)
	}
	return output, nil
}

func runnerForConfig(cfg Config, hostKey HostKeyPolicy) Runner {
	cfg = cfg.withDefaults()
	if cfg.SSHHost != "" && cfg.SSHPassword != "" {
		return RemoteDockerRunner{
			Host: cfg.SSHHost, Port: cfg.SSHPort, User: cfg.SSHUser,
			Password: cfg.SSHPassword, Container: cfg.Container, HostKey: hostKey,
		}
	}
	return DockerRunner{Container: cfg.Container}
}

func shellJoin(args []string) string {
	parts := make([]string, 0, len(args))
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

type IssuedConfig struct {
	Name       string
	Address    string
	PublicKey  string
	Config     []byte
	ServerConf []byte
	Clients    []byte
}

func IssueWithRunner(ctx context.Context, cfg Config, runner Runner, name string, now time.Time) (IssuedConfig, error) {
	cfg = cfg.withDefaults()
	name = sanitizeName(name)
	if name == "" {
		name = "router"
	}
	serverConfB, err := runner.Run(ctx, []string{"cat", cfg.ConfigPath}, nil)
	if err != nil {
		return IssuedConfig{}, err
	}
	clientsB, err := runner.Run(ctx, []string{"cat", cfg.ClientsPath}, nil)
	if err != nil {
		return IssuedConfig{}, err
	}
	serverPubB, err := runner.Run(ctx, []string{"cat", cfg.ServerPubPath}, nil)
	if err != nil {
		return IssuedConfig{}, err
	}
	pskB, err := runner.Run(ctx, []string{"cat", cfg.PSKPath}, nil)
	if err != nil {
		return IssuedConfig{}, err
	}

	params, err := parseServerConfig(string(serverConfB))
	if err != nil {
		return IssuedConfig{}, err
	}
	address, err := allocateAddress(params.Prefix, params.Used)
	if err != nil {
		return IssuedConfig{}, err
	}
	priv, pub, err := generateKeypair()
	if err != nil {
		return IssuedConfig{}, err
	}
	serverPub := strings.TrimSpace(string(serverPubB))
	psk := strings.TrimSpace(string(pskB))
	clientConf := buildClientConfig(cfg, params, priv, serverPub, psk, address)
	nextServerConf := appendPeerBlock(strings.TrimRight(string(serverConfB), "\n"), pub, psk, address)
	nextClients, err := appendClient(clientsB, pub, name, address, now)
	if err != nil {
		return IssuedConfig{}, err
	}

	if err := writeAtomic(ctx, runner, cfg.ConfigPath, []byte(nextServerConf)); err != nil {
		return IssuedConfig{}, err
	}
	if err := writeAtomic(ctx, runner, cfg.ClientsPath, nextClients); err != nil {
		return IssuedConfig{}, err
	}
	if err := runWGSet(ctx, runner, "set", cfg.Interface, "peer", pub, "preshared-key", cfg.PSKPath, "allowed-ips", address.String()+"/32"); err != nil {
		return IssuedConfig{}, err
	}

	return IssuedConfig{
		Name:       name,
		Address:    address.String() + "/32",
		PublicKey:  pub,
		Config:     []byte(clientConf),
		ServerConf: []byte(nextServerConf),
		Clients:    nextClients,
	}, nil
}

type serverParams struct {
	Prefix netip.Prefix
	Fields map[string]string
	Used   map[netip.Addr]bool
}

func parseServerConfig(conf string) (serverParams, error) {
	out := serverParams{Fields: make(map[string]string), Used: make(map[netip.Addr]bool)}
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "Address":
			var foundV4 bool
			for _, part := range strings.Split(val, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				p, err := netip.ParsePrefix(part)
				if err != nil {
					continue
				}
				out.Used[p.Addr()] = true
				if !foundV4 && p.Addr().Is4() {
					out.Prefix = p
					foundV4 = true
				}
			}
			if !foundV4 {
				p, err := netip.ParsePrefix(strings.TrimSpace(strings.Split(val, ",")[0]))
				if err != nil {
					return out, fmt.Errorf("parse server Address: %w", err)
				}
				out.Prefix = p
				out.Used[p.Addr()] = true
			}
		case "AllowedIPs":
			for _, part := range strings.Split(val, ",") {
				p, err := netip.ParsePrefix(strings.TrimSpace(part))
				if err == nil {
					out.Used[p.Addr()] = true
				}
			}
		default:
			if canonical, ok := amneziaClientField(key); ok {
				out.Fields[canonical] = val
			}
		}
	}
	if !out.Prefix.IsValid() {
		return out, errors.New("server config missing Address")
	}
	return out, nil
}

func allocateAddress(prefix netip.Prefix, used map[netip.Addr]bool) (netip.Addr, error) {
	if !prefix.Addr().Is4() {
		return netip.Addr{}, errors.New("only IPv4 self-hosted Amnezia pools are supported")
	}
	base := ipv4ToUint32(prefix.Masked().Addr())
	bits := prefix.Bits()
	hostBits := 32 - bits
	if hostBits <= 1 {
		//lint:ignore ST1005 "Amnezia" is a proper noun (product name), not a capitalized
		// sentence start.
		return netip.Addr{}, errors.New("Amnezia IPv4 pool is too small")
	}
	broadcast := base | ((uint32(1) << hostBits) - 1)
	max := base
	for addr := range used {
		if !prefix.Contains(addr) || !addr.Is4() {
			continue
		}
		v := ipv4ToUint32(addr)
		if v > max {
			max = v
		}
	}
	for i := max + 1; i < broadcast; i++ {
		candidate := uint32ToIPv4(i)
		if prefix.Contains(candidate) && !used[candidate] {
			return candidate, nil
		}
	}
	for i := base + 1; i <= max && i < broadcast; i++ {
		candidate := uint32ToIPv4(i)
		if prefix.Contains(candidate) && !used[candidate] {
			return candidate, nil
		}
	}
	return netip.Addr{}, errors.New("no free IPv4 address in Amnezia pool")
}

func ipv4ToUint32(addr netip.Addr) uint32 {
	a := addr.As4()
	return uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
}

func uint32ToIPv4(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{
		byte((v >> 24) & 0xff),
		byte((v >> 16) & 0xff),
		byte((v >> 8) & 0xff),
		byte(v & 0xff),
	})
}

func generateKeypair() (privateKey, publicKey string, err error) {
	var priv [32]byte
	if _, err := rand.Read(priv[:]); err != nil {
		return "", "", err
	}
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64
	pub, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv[:]), base64.StdEncoding.EncodeToString(pub), nil
}

func buildClientConfig(cfg Config, params serverParams, privateKey, serverPublicKey, psk string, address netip.Addr) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Interface]\nPrivateKey = %s\nAddress = %s/32\n", privateKey, address)
	if len(cfg.DNS) > 0 {
		fmt.Fprintf(&b, "DNS = %s\n", strings.Join(cfg.DNS, ", "))
	}
	keys := []string{
		"MTU",
		"Jc", "Jmin", "Jmax",
		"S1", "S2", "S3", "S4",
		"H1", "H2", "H3", "H4",
		"I1", "I2", "I3", "I4", "I5",
		"HeaderProtectionKey", "RandomTrailers", "ContentPaddingAddition", "DisableCookies",
	}
	for _, key := range keys {
		if value := params.Fields[key]; value != "" {
			fmt.Fprintf(&b, "%s = %s\n", key, value)
		}
	}
	fmt.Fprintf(&b, "\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nEndpoint = %s:%d\nAllowedIPs = 0.0.0.0/0, ::/0\nPersistentKeepalive = 25\n", serverPublicKey, psk, cfg.EndpointHost, cfg.EndpointPort)
	return b.String()
}

var amneziaClientFieldMap = map[string]string{
	"jc":                     "Jc",
	"jmin":                   "Jmin",
	"jmax":                   "Jmax",
	"s1":                     "S1",
	"s2":                     "S2",
	"s3":                     "S3",
	"s4":                     "S4",
	"h1":                     "H1",
	"h2":                     "H2",
	"h3":                     "H3",
	"h4":                     "H4",
	"i1":                     "I1",
	"i2":                     "I2",
	"i3":                     "I3",
	"i4":                     "I4",
	"i5":                     "I5",
	"mtu":                    "MTU",
	"headerprotectionkey":    "HeaderProtectionKey",
	"randomtrailers":         "RandomTrailers",
	"contentpaddingaddition": "ContentPaddingAddition",
	"disablecookies":         "DisableCookies",
}

func amneziaClientField(key string) (string, bool) {
	canonical, ok := amneziaClientFieldMap[strings.ToLower(strings.TrimSpace(key))]
	return canonical, ok
}

// runWGSet выполняет wg <args>, а при ошибке пробует awg <args> (актуально для AWG 2.0/3.x контейнеров).
func runWGSet(ctx context.Context, runner Runner, args ...string) error {
	wgCmd := append([]string{"wg"}, args...)
	if _, err := runner.Run(ctx, wgCmd, nil); err == nil {
		return nil
	} else {
		awgCmd := append([]string{"awg"}, args...)
		if _, awgErr := runner.Run(ctx, awgCmd, nil); awgErr == nil {
			return nil
		}
		return err
	}
}

func appendPeerBlock(conf, pub, psk string, address netip.Addr) string {
	return fmt.Sprintf("%s\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nAllowedIPs = %s/32\n", conf, pub, psk, address)
}

type clientsTableEntry struct {
	ClientID string         `json:"clientId"`
	UserData map[string]any `json:"userData"`
}

func appendClient(raw []byte, pub, name string, address netip.Addr, now time.Time) ([]byte, error) {
	var entries []clientsTableEntry
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, err
		}
	}
	entries = append(entries, clientsTableEntry{
		ClientID: pub,
		UserData: map[string]any{
			"allowedIps":      address.String() + "/32",
			"clientName":      name,
			"creationDate":    now.Format("Mon Jan 02 15:04:05 2006"),
			"dataReceived":    "0 B",
			"dataSent":        "0 B",
			"latestHandshake": "never",
		},
	})
	return json.MarshalIndent(entries, "", "    ")
}

func writeAtomic(ctx context.Context, runner Runner, path string, data []byte) error {
	tmp := path + ".wgmon.tmp"
	if _, err := runner.Run(ctx, []string{"sh", "-c", "cat > \"$1\"", "sh", tmp}, data); err != nil {
		return err
	}
	if _, err := runner.Run(ctx, []string{"chmod", "600", tmp}, nil); err != nil {
		return err
	}
	if _, err := runner.Run(ctx, []string{"cp", "-p", path, path + ".wgmon.bak"}, nil); err != nil {
		return err
	}
	if _, err := runner.Run(ctx, []string{"mv", "-f", tmp, path}, nil); err != nil {
		return err
	}
	return nil
}

var unsafeNameRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func sanitizeName(name string) string {
	name = strings.TrimSpace(name)
	name = unsafeNameRe.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-_")
	if len(name) > 32 {
		name = name[:32]
	}
	return name
}
