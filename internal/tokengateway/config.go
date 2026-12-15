package tokengateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
)

// ConfigEnv names the file the immutable token-gateway configuration is loaded
// from. Without it the feature is off and the local provider path is unchanged.
const ConfigEnv = "MAGPIE_TOKEN_GATEWAY_CONFIG_FILE"

// Config is the mode-checked configuration file boundary. Fields for the two
// modes are mutually exclusive. DialManaged keeps this type for compatibility;
// DialExternal takes the narrower ExternalConfig produced by External.
type Config struct {
	Mode          string   `json:"mode"`
	IAMTokenURL   string   `json:"iam_token_url"`
	ClientID      string   `json:"client_id"`
	SecretFile    string   `json:"secret_file"`
	Audience      string   `json:"audience"`
	GollmGRPCAddr string   `json:"gollm_grpc_addr"`
	BFFOrigin     string   `json:"bff_origin"`
	Scope         []string `json:"scope"`
}

// ExternalConfig is the typed public BFF configuration. It has no managed gRPC
// target, so an external client cannot fall back to direct gollm.
type ExternalConfig struct {
	IAMTokenURL string
	ClientID    string
	SecretFile  string
	Audience    string
	BFFOrigin   string
	Scope       []string
}

// External validates and returns the external view of a configuration file.
func (c Config) External() (ExternalConfig, error) {
	if c.Mode != "external" {
		return ExternalConfig{}, fmt.Errorf("tokengateway: mode %q is not external", c.Mode)
	}
	cfg := ExternalConfig{
		IAMTokenURL: c.IAMTokenURL,
		ClientID:    c.ClientID,
		SecretFile:  c.SecretFile,
		Audience:    c.Audience,
		BFFOrigin:   c.BFFOrigin,
		Scope:       append([]string(nil), c.Scope...),
	}
	return normalizeExternalConfig(cfg)
}

// Load reads and validates one configuration file. Unknown members and fields
// belonging to another mode are refused, so a stale or foreign file fails
// closed rather than silently enabling the wrong path.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("tokengateway: read config: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("tokengateway: parse config: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadFromEnv loads the configuration named by ConfigEnv. An unset variable
// returns ok=false with no error: the feature is off by default.
func LoadFromEnv() (cfg Config, ok bool, err error) {
	path := os.Getenv(ConfigEnv)
	if path == "" {
		return Config{}, false, nil
	}
	cfg, err = Load(path)
	if err != nil {
		return Config{}, true, err
	}
	return cfg, true, nil
}

func (c Config) validate() error {
	switch c.Mode {
	case "managed":
		if c.BFFOrigin != "" || len(c.Scope) != 0 {
			return errors.New("tokengateway: bff_origin and scope are only for external mode")
		}
		if c.ClientID == "" {
			return errors.New("tokengateway: client_id is required")
		}
		if c.SecretFile == "" {
			return errors.New("tokengateway: secret_file is required")
		}
		if err := validateAudience(c.Audience); err != nil {
			return err
		}
		if err := validateTokenURL(c.IAMTokenURL); err != nil {
			return err
		}
		if _, _, err := grpcTarget(c.GollmGRPCAddr); err != nil {
			return err
		}
		return nil
	case "external":
		if c.GollmGRPCAddr != "" {
			return errors.New("tokengateway: gollm_grpc_addr is only for managed mode")
		}
		_, err := c.External()
		return err
	default:
		return fmt.Errorf("tokengateway: mode %q is not supported (want managed or external)", c.Mode)
	}
}

func (c ExternalConfig) validate() error {
	if err := validateExternalClientID(c.ClientID); err != nil {
		return err
	}
	if c.SecretFile == "" {
		return errors.New("tokengateway: secret_file is required")
	}
	if err := validateAudience(c.Audience); err != nil {
		return err
	}
	if err := validateTokenURL(c.IAMTokenURL); err != nil {
		return err
	}
	if _, err := validateBFFOrigin(c.BFFOrigin); err != nil {
		return err
	}
	_, err := canonicalExternalScopes(c.Scope)
	return err
}

func normalizeExternalConfig(c ExternalConfig) (ExternalConfig, error) {
	if err := c.validate(); err != nil {
		return ExternalConfig{}, err
	}
	origin, _ := validateBFFOrigin(c.BFFOrigin)
	scope, _ := canonicalExternalScopes(c.Scope)
	c.BFFOrigin, c.Scope = origin, scope
	return c, nil
}

func validateExternalClientID(id string) error {
	if id == "" {
		return errors.New("tokengateway: client_id is required")
	}
	decimal, ok := strings.CutPrefix(id, "extapp:")
	if !ok || !positiveDecimal(decimal) {
		return errors.New("tokengateway: external client_id must be extapp:<application id>")
	}
	return nil
}

func positiveDecimal(id string) bool {
	if id == "" || id[0] == '0' {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

func validateAudience(aud string) error {
	id, ok := strings.CutPrefix(aud, "app:")
	if !ok || !positiveDecimal(id) {
		return errors.New("tokengateway: audience must be app:<positive application id>")
	}
	return nil
}

func validateTokenURL(raw string) error {
	if raw == "" {
		return errors.New("tokengateway: iam_token_url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("tokengateway: iam_token_url: %w", err)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("tokengateway: iam_token_url must carry no userinfo, query, or fragment")
	}
	if u.Host == "" || u.Path == "" {
		return errors.New("tokengateway: iam_token_url must name a host and path")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if !privateHost(u.Hostname()) {
			return errors.New("tokengateway: plaintext iam_token_url is only for a private test network")
		}
		return nil
	default:
		return fmt.Errorf("tokengateway: iam_token_url scheme %q is not http or https", u.Scheme)
	}
}

func validateBFFOrigin(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("tokengateway: bff_origin is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("tokengateway: bff_origin: %w", err)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("tokengateway: bff_origin must carry no userinfo, query, or fragment")
	}
	if u.Host == "" || u.Path != "" && u.Path != "/" {
		return "", errors.New("tokengateway: bff_origin must be an origin without a path")
	}
	switch u.Scheme {
	case "https":
		return strings.TrimSuffix(raw, "/"), nil
	case "http":
		if !privateHost(u.Hostname()) {
			return "", errors.New("tokengateway: plaintext bff_origin is only for a private test network")
		}
		return strings.TrimSuffix(raw, "/"), nil
	default:
		return "", fmt.Errorf("tokengateway: bff_origin scheme %q is not http or https", u.Scheme)
	}
}

type externalScopeKind struct {
	resourceType string
	segments     int
}

var externalScopeKinds = map[string]externalScopeKind{
	"gollm:InvokeModelDeployment": {resourceType: "model_deployment", segments: 3},
	"gollm:UseModelSet":           {resourceType: "model_set", segments: 1},
	"gollm:ConsumeBudgetPool":     {resourceType: "budget_pool", segments: 1},
}

func canonicalExternalScopes(scope []string) ([]string, error) {
	if len(scope) == 0 || len(scope) > 16 {
		return nil, errors.New("tokengateway: external scope must contain 1-16 model permissions")
	}
	out := append([]string(nil), scope...)
	for _, value := range out {
		if value == "" || len(value) > 256 || strings.Count(value, "@") != 1 {
			return nil, errors.New("tokengateway: external scope contains a non-canonical permission")
		}
		action, resource, _ := strings.Cut(value, "@")
		kind, ok := externalScopeKinds[action]
		if !ok {
			return nil, fmt.Errorf("tokengateway: external scope action %q is not for public models", action)
		}
		prefix := "gollm::" + kind.resourceType + "/"
		path, ok := strings.CutPrefix(resource, prefix)
		if !ok {
			return nil, fmt.Errorf("tokengateway: external scope resource %q does not match its action", resource)
		}
		segments := strings.Split(path, "/")
		if len(segments) != kind.segments {
			return nil, fmt.Errorf("tokengateway: external scope resource %q has the wrong shape", resource)
		}
		for _, segment := range segments {
			if segment == "" || segment == "**" || strings.ContainsAny(segment, ":?[]{}\\ \t\r\n") || segment != "*" && strings.Contains(segment, "*") {
				return nil, fmt.Errorf("tokengateway: external scope resource %q is not canonical", resource)
			}
		}
	}
	sort.Strings(out)
	for i := 1; i < len(out); i++ {
		if out[i] == out[i-1] {
			return nil, errors.New("tokengateway: external scope entries must be distinct")
		}
	}
	return out, nil
}

// grpcTarget splits a gollm gRPC address into a dial target and whether it is
// plaintext h2c. A bare host:port or an https:// address uses TLS; http:// is
// h2c and only for a private test network.
func grpcTarget(addr string) (target string, insecure bool, err error) {
	if addr == "" {
		return "", false, errors.New("tokengateway: gollm_grpc_addr is required")
	}
	if strings.Contains(addr, "://") {
		u, perr := url.Parse(addr)
		if perr != nil {
			return "", false, fmt.Errorf("tokengateway: gollm_grpc_addr: %w", perr)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
			return "", false, errors.New("tokengateway: gollm_grpc_addr must carry no userinfo, query, fragment, or path")
		}
		switch u.Scheme {
		case "https":
			return u.Host, false, nil
		case "http":
			if !privateHost(u.Hostname()) {
				return "", false, errors.New("tokengateway: plaintext gollm_grpc_addr is only for a private test network")
			}
			return u.Host, true, nil
		default:
			return "", false, fmt.Errorf("tokengateway: gollm_grpc_addr scheme %q is not http or https", u.Scheme)
		}
	}
	if _, _, serr := net.SplitHostPort(addr); serr != nil {
		return "", false, fmt.Errorf("tokengateway: gollm_grpc_addr must be host:port: %w", serr)
	}
	return addr, false, nil
}

// privateHost reports whether host is loopback or an RFC1918 address, the
// owned test network where plaintext is allowed. A non-IP name is private
// only when it is localhost.
func privateHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"} {
		_, n, _ := net.ParseCIDR(cidr)
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
