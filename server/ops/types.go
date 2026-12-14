package ops

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/server/version"
	"net/url"
)

const (
	DefaultDeployEnvPath    = "/etc/audesk/deploy.env"
	DefaultServerBinaryPath = "/usr/local/libexec/audesk-server"
	DefaultOpsPathUnit      = "/etc/systemd/system/audesk-ops.path"
	DefaultReleaseRepo      = "doubleauu/AuDesk"
	DefaultCNBRepo          = "doubleauu/AuDesk"
	maxLogTailBytes         = 16 * 1024
)

var (
	reSlug    = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	reTag     = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)([.-][0-9A-Za-z.-]+)?$`)
	reVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
)

type DeployConfig struct {
	HTTPSMode   string `json:"https_mode"`
	PublicURL   string `json:"public_url"`
	Domain      string `json:"domain,omitempty"`
	HTTPSPort   int    `json:"https_port,omitempty"`
	IPHTTPS     bool   `json:"ip_https,omitempty"`
	HTTPPort    int    `json:"http_port"`
	Mirror      string `json:"mirror"`
	IPv4        string `json:"ipv4"`
	IPv6        string `json:"ipv6"`
	BindIPv6    string `json:"bind_ipv6,omitempty"`
	WGCIDR      string `json:"wg_cidr"`
	WGPort      int    `json:"wg_port"`
	ReleaseRepo string `json:"release_repo"`
	CNBRepo     string `json:"cnb_repo"`
}

type OpsRequest struct {
	ID           string        `json:"id"`
	Action       string        `json:"action"` // "upgrade" | "apply_config"
	CreatedAt    int64         `json:"created_at"`
	TargetTag    string        `json:"target_tag,omitempty"`
	Mirror       string        `json:"mirror,omitempty"`
	DeployConfig *DeployConfig `json:"deploy_config,omitempty"`
}

type OpsStatus struct {
	Sanitized  bool   `json:"sanitized,omitempty"`
	Available  bool   `json:"available"`
	ID         string `json:"id,omitempty"`
	Action     string `json:"action,omitempty"`
	State      string `json:"state"` // "idle" | "pending" | "running" | "succeeded" | "failed"
	TargetTag  string `json:"target_tag,omitempty"`
	Mirror     string `json:"mirror,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	FinishedAt int64  `json:"finished_at,omitempty"`
	Message    string `json:"message,omitempty"`
	Error      string `json:"error,omitempty"`
	LogTail    string `json:"log_tail,omitempty"`
}

type Manager struct {
	mu            sync.Mutex
	dataDir       string
	deployEnvPath string
	opsUnitPath   string
	fallbackCfg   DeployConfig
	Release       *ReleaseClient
}

func NewManager(dataDir, deployEnvPath, opsUnitPath string, fallback DeployConfig) *Manager {
	if deployEnvPath == "" {
		deployEnvPath = DefaultDeployEnvPath
	}
	if opsUnitPath == "" {
		opsUnitPath = DefaultOpsPathUnit
	}
	if fallback.Mirror == "" {
		fallback.Mirror = "auto"
	}
	if fallback.ReleaseRepo == "" {
		fallback.ReleaseRepo = DefaultReleaseRepo
	}
	if fallback.CNBRepo == "" {
		fallback.CNBRepo = DefaultCNBRepo
	}
	return &Manager{
		dataDir:       dataDir,
		deployEnvPath: deployEnvPath,
		opsUnitPath:   opsUnitPath,
		fallbackCfg:   fallback,
		Release:       NewReleaseClient(),
	}
}

func (m *Manager) opsDir() string {
	return filepath.Join(m.dataDir, "ops")
}

func (m *Manager) opsStateDir() string {
	return filepath.Join(m.dataDir, "ops-state")
}

func (m *Manager) requestPath() string {
	return filepath.Join(m.opsDir(), "request.json")
}

func (m *Manager) statusPath() string {
	return filepath.Join(m.opsStateDir(), "status.json")
}

func (m *Manager) logPath() string {
	return filepath.Join(m.opsStateDir(), "ops.log")
}

func (m *Manager) lockPath() string {
	return filepath.Join(m.opsStateDir(), "run.lock")
}

func (m *Manager) Available() bool {
	if m == nil {
		return false
	}
	if _, err := os.Stat(m.deployEnvPath); err != nil {
		return false
	}
	if m.opsUnitPath != "" {
		if _, err := os.Stat(m.opsUnitPath); err != nil {
			return false
		}
	}
	return true
}

func (m *Manager) ReadDeployConfig() (DeployConfig, bool, error) {
	if m == nil {
		return DeployConfig{}, false, nil
	}
	cfg, err := ReadDeployEnv(m.deployEnvPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m.fallbackCfg, false, nil
		}
		return m.fallbackCfg, false, err
	}
	return cfg, m.Available(), nil
}

func (m *Manager) Status() OpsStatus {
	avail := m.Available()
	st := OpsStatus{Available: avail, State: "idle"}
	if m == nil {
		return st
	}
	raw, err := os.ReadFile(m.statusPath())
	if err == nil {
		var disk OpsStatus
		if json.Unmarshal(raw, &disk) == nil && disk.State != "" {
			st = disk
			st.Available = avail
		}
	}
	if !st.Sanitized {
		st.LogTail = ""
		st.Error = ""
	}
	// Overlay pending request if audesk-ops.service has not consumed request.json yet.
	if reqRaw, err := os.ReadFile(m.requestPath()); err == nil {
		var req OpsRequest
		if json.Unmarshal(reqRaw, &req) == nil && req.ID != "" && req.ID != st.ID {
			msg := "已排队等待执行 VPS 运维任务"
			if req.Action == "upgrade" {
				msg = fmt.Sprintf("已排队整机升级任务（目标：%s，源：%s）", req.TargetTag, req.Mirror)
			} else if req.Action == "apply_config" {
				msg = "已排队应用 VPS 部署配置任务"
			}
			st = OpsStatus{
				Available: avail,
				ID:        req.ID,
				Action:    req.Action,
				State:     "pending",
				TargetTag: req.TargetTag,
				Mirror:    req.Mirror,
				StartedAt: req.CreatedAt,
				Message:   msg,
				LogTail:   st.LogTail,
			}
		}
	}
	return st
}

func isUpgrade(tag string) bool {
	_, stable, ok := parseVersionTuple(tag)
	return ok && stable && compareVersions(tag, version.Current) > 0
}
func (m *Manager) EnqueueUpgrade(targetTag, mirror string) (OpsStatus, error) {
	if !m.Available() {
		return m.Status(), errors.New("VPS 升级助手尚未安装，请先在 VPS 执行一次 deploy-vps.sh")
	}
	tag := strings.TrimSpace(targetTag)
	if !reTag.MatchString(tag) {
		return m.Status(), errors.New("目标版本标签格式无效（请指定已解析的稳定版本）")
	}
	if !isUpgrade(tag) {
		return m.Status(), errors.New("仅允许升级到更高的稳定版本")
	}
	mirror = normalizeMirror(mirror)
	if mirror == "" {
		return m.Status(), errors.New("下载源无效（可选 auto、cnb、github）")
	}
	req := OpsRequest{
		Action:    "upgrade",
		TargetTag: tag,
		Mirror:    mirror,
	}
	return m.enqueue(req, fmt.Sprintf("已排队整机升级任务（目标：%s，源：%s）", tag, mirror))
}

func (m *Manager) EnqueueApplyConfig(input DeployConfig) (OpsStatus, error) {
	if !m.Available() {
		return m.Status(), errors.New("VPS 运维助手尚未安装，请先在 VPS 执行一次 deploy-vps.sh")
	}
	current, err := ReadDeployEnv(m.deployEnvPath)
	if err != nil {
		return m.Status(), fmt.Errorf("读取当前部署配置失败: %w", err)
	}
	merged, err := MergeEditableDeployConfig(current, input)
	if err != nil {
		return m.Status(), err
	}
	req := OpsRequest{
		Action:       "apply_config",
		Mirror:       merged.Mirror,
		DeployConfig: &merged,
	}
	return m.enqueue(req, "已排队应用 VPS 部署配置任务")
}

func (m *Manager) enqueue(req OpsRequest, message string) (OpsStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	cur := m.Status()
	if _, err := os.Stat(m.requestPath()); err == nil {
		return cur, errors.New("已有等待执行的 VPS 任务，请等待完成后重试")
	}
	if isOpsLockHeld(m.lockPath()) {
		return cur, errors.New("已有正在执行中的 VPS 任务，请等待完成后重试")
	}
	if cur.State == "running" && cur.StartedAt > 0 && time.Since(time.Unix(cur.StartedAt, 0)) < 15*time.Minute {
		return cur, errors.New("已有正在执行中的 VPS 任务，请等待完成后重试")
	}
	if err := os.MkdirAll(m.opsDir(), 0750); err != nil {
		return cur, fmt.Errorf("create ops dir: %w", err)
	}
	id, err := protocol.RandomHex(8)
	if err != nil {
		return cur, err
	}
	now := time.Now().Unix()
	req.ID = id
	req.CreatedAt = now

	if err := writeJSONAtomic(m.requestPath(), req, 0640); err != nil {
		return cur, fmt.Errorf("write ops request: %w", err)
	}
	return OpsStatus{
		Available: true,
		ID:        id,
		Action:    req.Action,
		State:     "pending",
		TargetTag: req.TargetTag,
		Mirror:    req.Mirror,
		StartedAt: now,
		Message:   message,
		LogTail:   cur.LogTail,
	}, nil
}

func normalizeMirror(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto"
	case "cnb":
		return "cnb"
	case "github":
		return "github"
	default:
		return ""
	}
}

func ReadDeployEnv(path string) (DeployConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return DeployConfig{}, err
	}
	defer f.Close()

	cfg := DeployConfig{
		HTTPSMode:   "caddy",
		HTTPPort:    8080,
		Mirror:      "auto",
		WGPort:      protocol.DefaultWGPort,
		ReleaseRepo: DefaultReleaseRepo,
		CNBRepo:     DefaultCNBRepo,
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		switch key {
		case "HTTPS_MODE":
			cfg.HTTPSMode = val
		case "PUBLIC_URL":
			cfg.PublicURL = val
		case "DOMAIN":
			cfg.Domain = val
		case "HTTPS_PORT":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.HTTPSPort = n
			}
		case "IP_HTTPS":
			cfg.IPHTTPS = val == "1" || strings.EqualFold(val, "true")
		case "HTTP_PORT":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.HTTPPort = n
			}
		case "MIRROR":
			if m := normalizeMirror(val); m != "" {
				cfg.Mirror = m
			}
		case "IPV4":
			cfg.IPv4 = val
		case "IPV6":
			cfg.IPv6 = val
		case "BIND_IPV6":
			cfg.BindIPv6 = val
		case "WG_CIDR":
			cfg.WGCIDR = val
		case "WG_PORT":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.WGPort = n
			}
		case "RELEASE_REPO":
			if val != "" {
				cfg.ReleaseRepo = val
			}
		case "CNB_REPO":
			if val != "" {
				cfg.CNBRepo = val
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return DeployConfig{}, err
	}
	return cfg, nil
}

func MergeEditableDeployConfig(current, input DeployConfig) (DeployConfig, error) {
	out := current
	if mode := strings.ToLower(strings.TrimSpace(input.HTTPSMode)); mode != "" && mode != current.HTTPSMode {
		return DeployConfig{}, errors.New("切换 HTTPS 模式（caddy / proxy）需配合反代配置，请在 VPS 终端使用 deploy-vps.sh")
	}
	if mirror := normalizeMirror(input.Mirror); mirror != "" {
		out.Mirror = mirror
	} else if strings.TrimSpace(input.Mirror) != "" {
		return DeployConfig{}, errors.New("下载源无效（可选 auto、cnb、github）")
	}

	out.PublicURL = strings.TrimSpace(input.PublicURL)
	if current.HTTPSMode == "proxy" {
		if input.HTTPPort != 0 && input.HTTPPort != current.HTTPPort {
			return DeployConfig{}, errors.New("proxy 模式下修改内部 HTTP 端口需同步修改外部反代，请在 VPS 终端使用 deploy-vps.sh")
		}
		out.HTTPPort = current.HTTPPort
		out.Domain = current.Domain
		out.HTTPSPort = current.HTTPSPort
		out.IPHTTPS = current.IPHTTPS
	} else {
		out.Domain = strings.TrimSpace(input.Domain)
		out.HTTPSPort = input.HTTPSPort
		if out.HTTPSPort > 0 && out.PublicURL != "" {
			u, err := url.Parse(out.PublicURL)
			if err != nil || u.Hostname() == "" {
				return DeployConfig{}, errors.New("控制面地址无效")
			}
			u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(out.HTTPSPort))
			if out.HTTPSPort == 443 {
				u.Host = strings.TrimSuffix(u.Host, ":443")
			}
			out.PublicURL = u.String()
		}
		out.IPHTTPS = input.IPHTTPS
		if input.HTTPPort != 0 {
			out.HTTPPort = input.HTTPPort
		}
	}
	out.IPv4 = strings.TrimSpace(input.IPv4)
	out.IPv6 = strings.TrimSpace(input.IPv6)
	out.BindIPv6 = strings.TrimSpace(input.BindIPv6)

	// Lock release repository origins and WireGuard tunnel identity to local deploy.env.
	out.ReleaseRepo = current.ReleaseRepo
	out.CNBRepo = current.CNBRepo
	out.WGCIDR = current.WGCIDR
	out.WGPort = current.WGPort

	if err := ValidateDeployConfig(out); err != nil {
		return DeployConfig{}, err
	}
	return out, nil
}

func ValidateDeployConfig(cfg DeployConfig) error {
	if cfg.HTTPSMode != "caddy" && cfg.HTTPSMode != "proxy" {
		return errors.New("HTTPS 模式仅支持 caddy 或 proxy")
	}
	if cfg.HTTPPort < 1 || cfg.HTTPPort > 65535 {
		return errors.New("内部 HTTP 端口必须在 1–65535 之间")
	}
	if cfg.HTTPSMode == "proxy" {
		if cfg.PublicURL == "" {
			return errors.New("proxy 模式必须填写公网 HTTPS 地址")
		}
		if _, err := protocol.ValidateHTTPSURL(cfg.PublicURL); err != nil {
			return fmt.Errorf("公网 HTTPS 地址无效: %w", err)
		}
	} else {
		if cfg.PublicURL != "" {
			if _, err := protocol.ValidateHTTPSURL(cfg.PublicURL); err != nil {
				return fmt.Errorf("公网 HTTPS 地址无效: %w", err)
			}
		}
		port := cfg.HTTPSPort
		if port == 0 {
			port = 443
		}
		if cfg.PublicURL != "" {
			u, err := url.Parse(cfg.PublicURL)
			if err != nil {
				return errors.New("公网地址解析失败")
			}
			if cfg.Domain != "" && !strings.EqualFold(strings.Trim(cfg.Domain, "[]"), u.Hostname()) {
				return errors.New("Caddy 域名或 IP 必须与公网地址一致")
			}
			if cfg.HTTPSPort == 0 && u.Port() != "" {
				port, _ = strconv.Atoi(u.Port())
			}
		}
		if cfg.HTTPPort == port {
			return errors.New("内部 HTTP 与外部 HTTPS 端口不能相同")
		}
		if cfg.HTTPSPort < 0 || cfg.HTTPSPort > 65535 {
			return errors.New("HTTPS 端口必须在 1–65535 之间")
		}
		if strings.ContainsAny(cfg.Domain, " \t\r\n/\\?#@") {
			return errors.New("Caddy 域名或公网 IP 格式无效")
		}
	}
	if normalizeMirror(cfg.Mirror) == "" {
		return errors.New("下载源无效")
	}
	v4Off := cfg.IPv4 == "" || strings.EqualFold(cfg.IPv4, "none")
	v6Off := cfg.IPv6 == "" || strings.EqualFold(cfg.IPv6, "none")
	if v4Off && v6Off {
		return errors.New("IPv4 与 IPv6 中转地址至少保留一个")
	}
	if !v4Off && !strings.EqualFold(cfg.IPv4, "auto") {
		addr, err := netip.ParseAddr(cfg.IPv4)
		if err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsMulticast() {
			return errors.New("公网 IPv4 地址无效")
		}
	}
	if !v6Off && !strings.EqualFold(cfg.IPv6, "auto") {
		addr, err := netip.ParseAddr(cfg.IPv6)
		if err != nil || !addr.Is6() || addr.Is4In6() || addr.IsUnspecified() || addr.IsMulticast() || addr.Zone() != "" {
			return errors.New("公网 IPv6 地址无效")
		}
	}
	if !v6Off && cfg.BindIPv6 != "" {
		addr, err := netip.ParseAddr(cfg.BindIPv6)
		if err != nil || !addr.Is6() || addr.Is4In6() || addr.IsUnspecified() || addr.IsMulticast() || addr.Zone() != "" {
			return errors.New("监听 IPv6（bind_ipv6）地址无效")
		}
	}
	if cfg.WGCIDR != "" {
		if _, err := netip.ParsePrefix(cfg.WGCIDR); err != nil {
			return errors.New("WireGuard 子网格式无效")
		}
	}
	if cfg.WGPort < 1 || cfg.WGPort > 65535 {
		return errors.New("WireGuard 端口无效")
	}
	if cfg.ReleaseRepo != "" && !reSlug.MatchString(cfg.ReleaseRepo) {
		return errors.New("GitHub 仓库名格式无效（应为 OWNER/REPO）")
	}
	if cfg.CNBRepo != "" && !reSlug.MatchString(cfg.CNBRepo) {
		return errors.New("CNB 仓库名格式无效（应为 OWNER/REPO）")
	}
	return nil
}

func BuildDeployArgs(cfg DeployConfig, serverBin, serverSHA string) []string {
	args := []string{
		"--https", cfg.HTTPSMode,
		"--http-port", strconv.Itoa(cfg.HTTPPort),
		"--mirror", normalizeMirror(cfg.Mirror),
		"--wg-port", strconv.Itoa(cfg.WGPort),
	}
	if cfg.WGCIDR != "" {
		args = append(args, "--wg-cidr", cfg.WGCIDR)
	}
	if cfg.HTTPSMode == "proxy" {
		args = append(args, "--public-url", cfg.PublicURL)
	} else {
		if cfg.PublicURL != "" {
			args = append(args, "--public-url", cfg.PublicURL)
		}
		if cfg.Domain != "" {
			args = append(args, "--domain", cfg.Domain)
		}
		if cfg.HTTPSPort > 0 {
			args = append(args, "--https-port", strconv.Itoa(cfg.HTTPSPort))
		}
		if cfg.IPHTTPS {
			args = append(args, "--ip-https")
		}
	}
	if cfg.IPv4 == "" || strings.EqualFold(cfg.IPv4, "none") {
		args = append(args, "--ipv4", "none")
	} else {
		args = append(args, "--ipv4", cfg.IPv4)
	}
	if cfg.IPv6 == "" || strings.EqualFold(cfg.IPv6, "none") {
		args = append(args, "--ipv6", "none")
	} else {
		args = append(args, "--ipv6", cfg.IPv6)
		if cfg.BindIPv6 != "" {
			args = append(args, "--bind-ipv6", cfg.BindIPv6)
		}
	}
	if cfg.ReleaseRepo != "" {
		args = append(args, "--release-repo", cfg.ReleaseRepo)
	}
	if cfg.CNBRepo != "" {
		args = append(args, "--cnb-repo", cfg.CNBRepo)
	}
	if serverBin != "" {
		args = append(args, "--server", serverBin)
	}
	if serverSHA != "" {
		args = append(args, "--server-sha256", serverSHA)
	}
	return args
}

func writeJSONAtomic(path string, v any, perm os.FileMode) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readTail(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return ""
	}
	size := info.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if n == 0 && err != nil {
		return ""
	}
	return string(buf[:n])
}
