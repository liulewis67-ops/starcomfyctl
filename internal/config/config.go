package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/media"
)

var (
	nameRegex   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	envVarRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// ValidateProfileName validates profile names against Contract 1.0 section 2.7.
func ValidateProfileName(name string) bool {
	return nameRegex.MatchString(name)
}

// Locations holds resolved config.toml and jobs.db paths.
type Locations struct {
	ConfigPath string
	DBPath     string
}

// ResolveLocations determines config.toml and jobs.db paths from --config, STARCOMFYCTL_HOME,
// and the default ~/.starcomfyctl directory in the user's home folder.
func ResolveLocations(configOverride string) (Locations, error) {
	homeOverride := strings.TrimSpace(os.Getenv("STARCOMFYCTL_HOME"))
	var baseDir string

	if homeOverride != "" {
		if !filepath.IsAbs(homeOverride) || (runtime.GOOS == "windows" && filepath.VolumeName(homeOverride) == "") {
			return Locations{}, apperr.New(apperr.CodeConfigInvalid, "STARCOMFYCTL_HOME 必须是绝对路径。")
		}
		baseDir = filepath.Clean(homeOverride)
	} else {
		userHome, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(userHome) == "" {
			return Locations{}, apperr.New(apperr.CodeConfigInvalid, "无法确定用户家目录。").WithCause(err)
		}
		baseDir = filepath.Join(filepath.Clean(userHome), "."+apperr.AppName)
	}

	defaultCfg := filepath.Join(baseDir, "config.toml")
	dbPath := filepath.Join(baseDir, "jobs.db")

	cfgPath := defaultCfg
	if configOverride != "" {
		abs, err := filepath.Abs(configOverride)
		if err != nil {
			return Locations{}, apperr.New(apperr.CodeConfigInvalid, "无法解析 --config 路径。").WithCause(err)
		}
		cfgPath = filepath.Clean(abs)
	}
	return Locations{
		ConfigPath: cfgPath,
		DBPath:     dbPath,
	}, nil
}

type rawConfig struct {
	SchemaVersion int                    `toml:"schema_version"`
	Defaults      rawDefaults            `toml:"defaults"`
	Paths         rawPaths               `toml:"paths"`
	Profiles      map[string]rawProfile  `toml:"profiles"`
	Limits        rawLimits              `toml:"limits"`
}

type rawDefaults struct {
	Profile  string `toml:"profile"`
	Generate string `toml:"generate"`
	Edit     string `toml:"edit"`
	Video    string `toml:"video"`
}

type rawPaths struct {
	Workspace string   `toml:"workspace"`
	Inputs    []string `toml:"inputs"`
	Outputs   string   `toml:"outputs"`
	Workflows string   `toml:"workflows"`
}

type rawProfile struct {
	Backend         string `toml:"backend"`
	GPU             string `toml:"gpu"`
	Hub             string `toml:"hub"`
	Contract        string `toml:"contract"`
	URL             string `toml:"url"`
	Auth            string `toml:"auth"`
	ClientIDEnv     string `toml:"client_id_env"`
	ClientSecretEnv string `toml:"client_secret_env"`
}

type rawLimits struct {
	MaxImageBytes  int64  `toml:"max_image_bytes"`
	MaxImagePixels int64  `toml:"max_image_pixels"`
	PollInterval   string `toml:"poll_interval"`
	HTTPTimeout    string `toml:"http_timeout"`
}

// Config is the validated runtime configuration.
type Config struct {
	ConfigPath    string
	DBPath        string
	SchemaVersion int
	Defaults      Defaults
	Paths         ResolvedPaths
	Profiles      map[string]ProfileConfig
	Limits        Limits
}

type Defaults struct {
	Profile  string
	Generate string
	Edit     string
	Video    string
}

type ResolvedPaths struct {
	Workspace string
	Inputs    []string
	Outputs   string
	Workflows string
}

type ProfileConfig struct {
	Name            string
	Backend         string // "drive" | "http"
	GPU             string // "l4" | "a100" | "auto"
	Hub             string // Normalized absolute path for drive
	Contract        string // "v2" for drive
	URL             string // Normalized root URL without trailing slash for http
	Auth            string // "" | "cloudflare"
	ClientIDEnv     string
	ClientSecretEnv string
}

// TargetIdentity returns a canonical non-secret target string frozen into job snapshots.
func (p ProfileConfig) TargetIdentity() string {
	if p.Backend == "drive" {
		clean := filepath.Clean(p.Hub)
		if runtime.GOOS == "windows" {
			return "drive:" + strings.ToLower(filepath.ToSlash(clean))
		}
		return "drive:" + filepath.ToSlash(clean)
	}
	return "http:" + p.URL
}

type Limits struct {
	MaxImageBytes  int64
	MaxImagePixels int64
	PollInterval   time.Duration
	HTTPTimeout    time.Duration
}

// Load reads and validates config.toml and verifies jobs.db does not reside inside any Drive hub.
func Load(loc Locations) (*Config, error) {
	data, err := os.ReadFile(loc.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, apperr.New(apperr.CodeConfigInvalid, "配置文件不存在，请先运行 starcomfyctl init 或指定 --config。").WithCause(err)
		}
		return nil, apperr.New(apperr.CodeConfigInvalid, "无法读取配置文件。").WithCause(err)
	}
	return ParseAndValidate(data, loc)
}

// ParseAndValidate parses TOML bytes strictly and validates all Contract 1.0 constraints.
func ParseAndValidate(data []byte, loc Locations) (*Config, error) {
	var raw rawConfig
	meta, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, apperr.New(apperr.CodeConfigInvalid, "配置文件 TOML 语法错误。").WithCause(err)
	}
	if len(meta.Undecoded()) > 0 {
		return nil, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("配置文件包含未知或禁止的内联字段: %s", meta.Undecoded()[0].String()))
	}
	if raw.SchemaVersion != 1 {
		return nil, apperr.New(apperr.CodeConfigInvalid, "配置 schema_version 必须为 1。")
	}

	// Defaults
	genModel := raw.Defaults.Generate
	if genModel == "" {
		genModel = "krea2"
	}
	if genModel != "krea2" && genModel != "flux" {
		return nil, apperr.New(apperr.CodeConfigInvalid, "defaults.generate 仅允许 krea2 或 flux。")
	}
	editModel := raw.Defaults.Edit
	if editModel == "" {
		editModel = "qwen"
	}
	if editModel != "qwen" {
		return nil, apperr.New(apperr.CodeConfigInvalid, "defaults.edit 仅允许 qwen。")
	}
	videoModel := raw.Defaults.Video
	if videoModel == "" {
		videoModel = "wan22"
	}
	if videoModel != "wan22" {
		return nil, apperr.New(apperr.CodeConfigInvalid, "defaults.video 仅允许 wan22。")
	}
	if raw.Defaults.Profile != "" && !ValidateProfileName(raw.Defaults.Profile) {
		return nil, apperr.New(apperr.CodeConfigInvalid, "defaults.profile 名称格式非法。")
	}

	// Paths
	if !isTrueAbsPath(raw.Paths.Workspace) {
		return nil, apperr.New(apperr.CodeConfigInvalid, "paths.workspace 必须是绝对路径。")
	}
	workspace := filepath.Clean(raw.Paths.Workspace)
	if len(raw.Paths.Inputs) == 0 {
		return nil, apperr.New(apperr.CodeConfigInvalid, "paths.inputs 至少需要配置一个受信任输入目录。")
	}
	var inputs []string
	for _, in := range raw.Paths.Inputs {
		if strings.TrimSpace(in) == "" {
			return nil, apperr.New(apperr.CodeConfigInvalid, "paths.inputs 包含空路径。")
		}
		resolved, pErr := resolveConfigSubpath(workspace, in)
		if pErr != nil {
			return nil, pErr
		}
		inputs = append(inputs, resolved)
	}
	if strings.TrimSpace(raw.Paths.Outputs) == "" {
		return nil, apperr.New(apperr.CodeConfigInvalid, "paths.outputs 不能为空。")
	}
	outputs, err := resolveConfigSubpath(workspace, raw.Paths.Outputs)
	if err != nil {
		return nil, err
	}
	wfRaw := raw.Paths.Workflows
	if strings.TrimSpace(wfRaw) == "" {
		wfRaw = "workflows"
	}
	workflows, err := resolveConfigSubpath(workspace, wfRaw)
	if err != nil {
		return nil, err
	}

	// Limits
	limits := Limits{
		MaxImageBytes:  media.HardMaxImageBytes,
		MaxImagePixels: media.HardMaxImagePixels,
		PollInterval:   5 * time.Second,
		HTTPTimeout:    90 * time.Second,
	}
	if raw.Limits.MaxImageBytes != 0 {
		if raw.Limits.MaxImageBytes < 0 || raw.Limits.MaxImageBytes > media.HardMaxImageBytes {
			return nil, apperr.New(apperr.CodeConfigInvalid, "limits.max_image_bytes 超出允许范围 (1..20971520)。")
		}
		limits.MaxImageBytes = raw.Limits.MaxImageBytes
	}
	if raw.Limits.MaxImagePixels != 0 {
		if raw.Limits.MaxImagePixels < 0 || raw.Limits.MaxImagePixels > media.HardMaxImagePixels {
			return nil, apperr.New(apperr.CodeConfigInvalid, "limits.max_image_pixels 超出允许范围 (1..25000000)。")
		}
		limits.MaxImagePixels = raw.Limits.MaxImagePixels
	}
	if raw.Limits.PollInterval != "" {
		d, dErr := time.ParseDuration(raw.Limits.PollInterval)
		if dErr != nil || d <= 0 {
			return nil, apperr.New(apperr.CodeConfigInvalid, "limits.poll_interval 时间格式无效。")
		}
		limits.PollInterval = d
	}
	if raw.Limits.HTTPTimeout != "" {
		d, dErr := time.ParseDuration(raw.Limits.HTTPTimeout)
		if dErr != nil || d <= 0 {
			return nil, apperr.New(apperr.CodeConfigInvalid, "limits.http_timeout 时间格式无效。")
		}
		limits.HTTPTimeout = d
	}

	// Profiles
	if len(raw.Profiles) == 0 {
		return nil, apperr.New(apperr.CodeConfigInvalid, "配置文件必须至少定义一个 profile。")
	}
	profiles := make(map[string]ProfileConfig, len(raw.Profiles))
	realDBPath, dbErr := media.EvalRealPath(loc.DBPath)
	if dbErr != nil {
		return nil, apperr.New(apperr.CodeConfigInvalid, "本地数据库路径无效。").WithCause(dbErr)
	}

	for name, rp := range raw.Profiles {
		if !ValidateProfileName(name) {
			return nil, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile 名称格式非法: %s", name))
		}
		pc, pErr := validateProfile(name, rp)
		if pErr != nil {
			return nil, pErr
		}
		if pc.Backend == "drive" {
			realHub, hErr := media.EvalRealPath(pc.Hub)
			if hErr == nil && media.IsWithinDir(realHub, realDBPath) {
				return nil, apperr.New(apperr.CodeConfigInvalid, "禁止将本地 SQLite 数据库放在 Drive Hub 同步目录中。")
			}
		}
		profiles[name] = pc
	}

	if raw.Defaults.Profile != "" {
		if _, ok := profiles[raw.Defaults.Profile]; !ok {
			return nil, apperr.New(apperr.CodeProfileNotFound, fmt.Sprintf("defaults.profile 指向未定义的环境: %s", raw.Defaults.Profile))
		}
	}

	return &Config{
		ConfigPath:    loc.ConfigPath,
		DBPath:        loc.DBPath,
		SchemaVersion: 1,
		Defaults: Defaults{
			Profile:  raw.Defaults.Profile,
			Generate: genModel,
			Edit:     editModel,
			Video:    videoModel,
		},
		Paths: ResolvedPaths{
			Workspace: workspace,
			Inputs:    inputs,
			Outputs:   outputs,
			Workflows: workflows,
		},
		Profiles: profiles,
		Limits:   limits,
	}, nil
}

func isTrueAbsPath(p string) bool {
	if p == "" || strings.ContainsRune(p, 0) || !filepath.IsAbs(p) {
		return false
	}
	if runtime.GOOS == "windows" && filepath.VolumeName(p) == "" {
		return false
	}
	return true
}

func resolveConfigSubpath(workspace, sub string) (string, error) {
	if strings.ContainsRune(sub, 0) {
		return "", apperr.New(apperr.CodeConfigInvalid, "配置路径包含非法空字符。")
	}
	if filepath.IsAbs(sub) {
		if !isTrueAbsPath(sub) {
			return "", apperr.New(apperr.CodeConfigInvalid, "Windows 绝对路径缺少盘符。")
		}
		return filepath.Clean(sub), nil
	}
	if runtime.GOOS == "windows" && (strings.HasPrefix(sub, `\`) || strings.HasPrefix(sub, `/`)) {
		return "", apperr.New(apperr.CodeConfigInvalid, "配置路径缺少盘符。")
	}
	return filepath.Clean(filepath.Join(workspace, sub)), nil
}

func validateProfile(name string, rp rawProfile) (ProfileConfig, error) {
	switch rp.Backend {
	case "drive":
		if rp.GPU != "l4" && rp.GPU != "a100" {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s (drive) 的 gpu 仅允许 l4 或 a100。", name))
		}
		if !isTrueAbsPath(rp.Hub) {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 的 hub 必须是绝对路径。", name))
		}
		contract := rp.Contract
		if contract == "" {
			contract = "v2"
		}
		if contract != "v2" {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 的 contract 仅支持 v2。", name))
		}
		if rp.URL != "" || rp.Auth != "" || rp.ClientIDEnv != "" || rp.ClientSecretEnv != "" {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s (drive) 包含仅限 HTTP 的配置项。", name))
		}
		return ProfileConfig{
			Name:     name,
			Backend:  "drive",
			GPU:      rp.GPU,
			Hub:      filepath.Clean(rp.Hub),
			Contract: contract,
		}, nil

	case "http":
		if rp.GPU != "l4" && rp.GPU != "a100" && rp.GPU != "auto" {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s (http) 的 gpu 仅允许 l4、a100 或 auto。", name))
		}
		if rp.Hub != "" || rp.Contract != "" {
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s (http) 包含仅限 Drive 的配置项。", name))
		}
		normURL, err := validateServiceURL(rp.URL)
		if err != nil {
			return ProfileConfig{}, err
		}
		auth := rp.Auth
		if auth == "none" {
			auth = ""
		}
		switch auth {
		case "":
			if rp.ClientIDEnv != "" || rp.ClientSecretEnv != "" {
				return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 未启用 cloudflare 认证但配置了凭据变量。", name))
			}
		case "cloudflare":
			if !envVarRegex.MatchString(rp.ClientIDEnv) || !envVarRegex.MatchString(rp.ClientSecretEnv) {
				return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 的 Cloudflare Access 环境变量引用无效。", name))
			}
		default:
			return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 的 auth 类型不受支持。", name))
		}
		return ProfileConfig{
			Name:            name,
			Backend:         "http",
			GPU:             rp.GPU,
			URL:             normURL,
			Auth:            auth,
			ClientIDEnv:     rp.ClientIDEnv,
			ClientSecretEnv: rp.ClientSecretEnv,
		}, nil

	default:
		return ProfileConfig{}, apperr.New(apperr.CodeConfigInvalid, fmt.Sprintf("profile %s 的 backend 仅允许 drive 或 http。", name))
	}
}

func validateServiceURL(rawURL string) (string, error) {
	if strings.TrimSpace(rawURL) == "" || strings.TrimSpace(rawURL) != rawURL {
		return "", apperr.New(apperr.CodeConfigInvalid, "HTTP 服务 url 不能为空或包含首尾空白。")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", apperr.New(apperr.CodeConfigInvalid, "HTTP 服务 url 格式无效。")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", apperr.New(apperr.CodeConfigInvalid, "HTTP 服务 url 仅允许 http 或 https 协议。")
	}
	if u.User != nil {
		return "", apperr.New(apperr.CodeConfigInvalid, "拒绝包含用户信息的服务地址。")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", apperr.New(apperr.CodeConfigInvalid, "拒绝携带查询参数或片段的服务地址。")
	}
	if u.Path != "" && u.Path != "/" {
		return "", apperr.New(apperr.CodeConfigInvalid, "服务地址必须为根路径源站地址，不得携带 /prompt 或 /api 等路径后缀。")
	}
	if port := u.Port(); port != "" {
		for _, ch := range port {
			if ch < '0' || ch > '9' {
				return "", apperr.New(apperr.CodeConfigInvalid, "服务地址端口无效。")
			}
		}
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", apperr.New(apperr.CodeConfigInvalid, "明文 HTTP 仅允许本机回环地址 (127.0.0.1、::1、localhost)，远程地址必须使用 HTTPS。")
	}
	return u.Scheme + "://" + u.Host, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ResolveProfile selects the active profile using --profile > STARCOMFYCTL_PROFILE > defaults.profile.
func (c *Config) ResolveProfile(cliProfile string) (ProfileConfig, error) {
	name := cliProfile
	if name == "" {
		if env := os.Getenv("STARCOMFYCTL_PROFILE"); env != "" {
			if !ValidateProfileName(env) {
				return ProfileConfig{}, apperr.New(apperr.CodeProfileNotFound, "环境变量 STARCOMFYCTL_PROFILE 名称无效。")
			}
			name = env
		}
	}
	if name == "" {
		name = c.Defaults.Profile
	}
	if name == "" {
		return ProfileConfig{}, apperr.New(apperr.CodeProfileNotFound, "未指定有效的 profile。")
	}
	p, ok := c.Profiles[name]
	if !ok {
		return ProfileConfig{}, apperr.New(apperr.CodeProfileNotFound, fmt.Sprintf("未找到定义的 profile: %s", name))
	}
	return p, nil
}

// EffectiveDefaultProfile returns the effective default profile for `profile list`.
func (c *Config) EffectiveDefaultProfile() (string, error) {
	p, err := c.ResolveProfile("")
	if err != nil {
		return "", err
	}
	return p.Name, nil
}

// SortedProfiles returns all configured profiles ordered lexicographically by name.
func (c *Config) SortedProfiles() []ProfileConfig {
	names := make([]string, 0, len(c.Profiles))
	for k := range c.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]ProfileConfig, 0, len(names))
	for _, k := range names {
		out = append(out, c.Profiles[k])
	}
	return out
}

// acquireLock acquires a short-lived exclusive file lock for concurrent config writes.
func acquireLock(configPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return nil, apperr.New(apperr.CodeStoreError, "无法创建配置目录。").WithCause(err)
	}
	lockPath := configPath + ".lock"
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !os.IsExist(err) {
			return nil, apperr.New(apperr.CodeStoreError, "无法创建配置互斥锁。").WithCause(err)
		}
		// Clean up stale lock older than 30s
		if info, sErr := os.Stat(lockPath); sErr == nil && time.Since(info.ModTime()) > 30*time.Second {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, apperr.New(apperr.CodeStoreError, "等待配置文件写入锁超时。")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// Init idempotently creates config.toml (if absent) and local directories without touching remote endpoints.
func Init(loc Locations) (created bool, err error) {
	unlock, err := acquireLock(loc.ConfigPath)
	if err != nil {
		return false, err
	}
	defer unlock()

	if err := os.MkdirAll(filepath.Dir(loc.DBPath), 0o755); err != nil {
		return false, apperr.New(apperr.CodeStoreError, "无法创建本地状态目录。").WithCause(err)
	}

	if _, statErr := os.Stat(loc.ConfigPath); statErr == nil {
		cfg, loadErr := Load(loc)
		if loadErr != nil {
			return false, loadErr
		}
		if err := ensureLocalWorkspaceDirs(cfg.Paths); err != nil {
			return false, err
		}
		return false, nil
	} else if !os.IsNotExist(statErr) {
		return false, apperr.New(apperr.CodeConfigInvalid, "无法检查配置文件状态。").WithCause(statErr)
	}

	defaultWorkspace := filepath.Join(filepath.Dir(loc.ConfigPath), "workspace")
	wsSlash := filepath.ToSlash(defaultWorkspace)
	content := fmt.Sprintf(`# starcomfyctl 配置文件（每次运行命令自动读取，保存即可实时生效）
# 密钥请通过系统环境变量注入，不要把明文密钥写进本文件。
schema_version = 1

[defaults]
profile = "local"
generate = "krea2"
edit = "qwen"
video = "wan22"

[paths]
workspace = %q
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"

[profiles.local]
backend = "http"
gpu = "auto"
url = "http://127.0.0.1:8188"

# 取消下方注释并替换为你的 Cloudflare Named Tunnel 域名即可直连 Colab / 远程主机：
# [profiles.colab-remote]
# backend = "http"
# gpu = "auto"
# url = "https://comfy.yourdomain.com"
# auth = "cloudflare"
# client_id_env = "CF_CLIENT_ID"
# client_secret_env = "CF_CLIENT_SECRET"
#
# 若 Colab 分配到 40GB A100 (<70 GiB) 或需显式使用 L4 预设：
# [profiles.colab-remote-l4]
# backend = "http"
# gpu = "l4"
# url = "https://comfy.yourdomain.com"
# auth = "cloudflare"
# client_id_env = "CF_CLIENT_ID"
# client_secret_env = "CF_CLIENT_SECRET"
#
# 如需走 Google Drive 文件交接模式：
# [profiles.colab-l4]
# backend = "drive"
# gpu = "l4"
# hub = "G:/My Drive/ComfyUI_Hub"
# contract = "v2"

[limits]
max_image_bytes = 20971520
max_image_pixels = 25000000
poll_interval = "5s"
http_timeout = "90s"
`, wsSlash)

	cfg, err := ParseAndValidate([]byte(content), loc)
	if err != nil {
		return false, err
	}
	if err := ensureLocalWorkspaceDirs(cfg.Paths); err != nil {
		return false, err
	}
	if err := media.WriteFileAtomic(loc.ConfigPath, []byte(content), 0o600); err != nil {
		return false, apperr.New(apperr.CodeStoreError, "写入默认配置文件失败。").WithCause(err)
	}
	return true, nil
}

func ensureLocalWorkspaceDirs(p ResolvedPaths) error {
	dirs := []string{p.Workspace, p.Outputs, p.Workflows}
	dirs = append(dirs, p.Inputs...)
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return apperr.New(apperr.CodeStoreError, "无法创建本地工作区必需目录。").WithCause(err)
		}
	}
	return nil
}

// UseProfile atomically updates only defaults.profile in config.toml while preserving all other sections and comments.
func UseProfile(loc Locations, target string) (previous string, current string, err error) {
	if !ValidateProfileName(target) {
		return "", "", apperr.New(apperr.CodeInvalidArgument, "profile 名称格式非法。")
	}
	unlock, err := acquireLock(loc.ConfigPath)
	if err != nil {
		return "", "", err
	}
	defer unlock()

	rawBytes, err := os.ReadFile(loc.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", apperr.New(apperr.CodeConfigInvalid, "配置文件不存在。").WithCause(err)
		}
		return "", "", apperr.New(apperr.CodeConfigInvalid, "无法读取配置文件。").WithCause(err)
	}
	cfg, err := ParseAndValidate(rawBytes, loc)
	if err != nil {
		return "", "", err
	}
	if _, ok := cfg.Profiles[target]; !ok {
		return "", "", apperr.New(apperr.CodeProfileNotFound, fmt.Sprintf("未找到定义的 profile: %s", target))
	}
	previous = cfg.Defaults.Profile

	updated, err := rewriteDefaultsProfile(string(rawBytes), target)
	if err != nil {
		return "", "", err
	}
	revalidated, err := ParseAndValidate([]byte(updated), loc)
	if err != nil {
		return "", "", err
	}
	if revalidated.Defaults.Profile != target {
		return "", "", apperr.New(apperr.CodeConfigInvalid, "更新 defaults.profile 校验未通过。")
	}
	if err := media.WriteFileAtomic(loc.ConfigPath, []byte(updated), 0o600); err != nil {
		return "", "", apperr.New(apperr.CodeStoreError, "原子更新配置文件失败。").WithCause(err)
	}
	return previous, target, nil
}

var (
	sectionHeaderRe = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*(?:#.*)?$`)
	profileKeyRe    = regexp.MustCompile(`^(\s*profile\s*=\s*)(?:"[^"]*"|'[^']*')(\s*(?:#.*)?)$`)
)

func rewriteDefaultsProfile(src, newProfile string) (string, error) {
	newline := "\n"
	if strings.Contains(src, "\r\n") {
		newline = "\r\n"
	}
	normalized := strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inDefaults := false
	foundDefaults := false
	defaultsIdx := -1
	replaced := false

	for i, line := range lines {
		if m := sectionHeaderRe.FindStringSubmatch(line); m != nil {
			sec := strings.TrimSpace(m[1])
			inDefaults = sec == "defaults"
			if inDefaults {
				foundDefaults = true
				defaultsIdx = i
			}
			continue
		}
		if inDefaults && !replaced {
			if m := profileKeyRe.FindStringSubmatch(line); m != nil {
				lines[i] = fmt.Sprintf("%s%q%s", m[1], newProfile, m[2])
				replaced = true
			}
		}
	}

	if !replaced {
		insertLine := fmt.Sprintf("profile = %q", newProfile)
		if foundDefaults {
			out := make([]string, 0, len(lines)+1)
			out = append(out, lines[:defaultsIdx+1]...)
			out = append(out, insertLine)
			out = append(out, lines[defaultsIdx+1:]...)
			lines = out
		} else {
			lines = append(lines, "[defaults]", insertLine)
		}
	}

	return strings.Join(lines, newline), nil
}
