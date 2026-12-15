package tokengateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// ConfigEnv names the file the immutable token-gateway configuration is loaded
// from. Without it the feature is off and the local provider path is unchanged.
const ConfigEnv = "MAGPIE_TOKEN_GATEWAY_CONFIG_FILE"

// Config is the typed managed configuration. Only managed mode is served in
// this unit; the external BFF fields are rejected here and arrive with the
// external adapter.
type Config struct {
	Mode          string `json:"mode"`
	IAMTokenURL   string `json:"iam_token_url"`
	ClientID      string `json:"client_id"`
	SecretFile    string `json:"secret_file"`
	Audience      string `json:"audience"`
	GollmGRPCAddr string `json:"gollm_grpc_addr"`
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
	if c.Mode != "managed" {
		return fmt.Errorf("tokengateway: mode %q is not supported (want managed)", c.Mode)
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
}

func validateAudience(aud string) error {
	id, ok := strings.CutPrefix(aud, "app:")
	if !ok || id == "" {
		return errors.New("tokengateway: audience must be app:<application id>")
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return errors.New("tokengateway: audience application id must be decimal")
		}
	}
	if id[0] == '0' {
		return errors.New("tokengateway: audience application id must be positive")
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
