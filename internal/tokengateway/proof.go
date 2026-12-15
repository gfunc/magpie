package tokengateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Proof is one bearer proof and its expiry. It is cached in memory only; it
// is never written to provider, login, caller-key, or usage state.
type Proof struct {
	Bearer    string
	ExpiresAt time.Time
}

// ProofSource supplies the bearer proof a call carries. A failure fails the
// selected operation closed; it never falls back to a local provider.
type ProofSource interface {
	Proof(context.Context) (Proof, error)
}

// tokenExchangeGrant is IAM's direct-machine token exchange: SA credentials,
// sole gollm audience, and no subject token, actor token, or scope.
const tokenExchangeGrant = "urn:ietf:params:oauth:grant-type:token-exchange"

// externalApplicationGrant is IAM's distinct external Application grant.
const externalApplicationGrant = "urn:uco:oauth:grant-type:external-application"

// refreshMargin refreshes a cached proof this long before it expires, so a
// call never carries a proof that lapses in flight.
const refreshMargin = 30 * time.Second

// maxProofTTL is the contract's maximum lifetime for one proof.
const maxProofTTL = 120 * time.Second

type proofFlight struct {
	done  chan struct{}
	proof Proof
	err   error
}

type proofSource struct {
	tokenURL   string
	clientID   string
	secretFile string
	audience   string
	grantType  string
	scope      string
	client     *http.Client

	mu     sync.Mutex
	cached Proof
	flight *proofFlight
}

// newSAProofSource builds the managed direct-machine proof source.
func newSAProofSource(cfg Config, client *http.Client) *proofSource {
	return newProofSource(cfg.IAMTokenURL, cfg.ClientID, cfg.SecretFile, cfg.Audience, tokenExchangeGrant, "", client)
}

// newExternalProofSource builds the scoped external Application proof source.
func newExternalProofSource(cfg ExternalConfig, client *http.Client) *proofSource {
	return newProofSource(cfg.IAMTokenURL, cfg.ClientID, cfg.SecretFile, cfg.Audience, externalApplicationGrant, strings.Join(cfg.Scope, " "), client)
}

// newProofSource shares redirect refusal, reply validation, and single-flight
// caching between the two grant types. The secret is read on each exchange.
func newProofSource(tokenURL, clientID, secretFile, audience, grantType, scope string, client *http.Client) *proofSource {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	guarded := *client
	guarded.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &proofSource{
		tokenURL:   tokenURL,
		clientID:   clientID,
		secretFile: secretFile,
		audience:   audience,
		grantType:  grantType,
		scope:      scope,
		client:     &guarded,
	}
}

func (s *proofSource) Proof(ctx context.Context) (Proof, error) {
	s.mu.Lock()
	if s.cached.Bearer != "" && time.Now().Before(s.cached.ExpiresAt.Add(-refreshMargin)) {
		p := s.cached
		s.mu.Unlock()
		return p, nil
	}
	if flight := s.flight; flight != nil {
		s.mu.Unlock()
		select {
		case <-flight.done:
			return flight.proof, flight.err
		case <-ctx.Done():
			return Proof{}, ctx.Err()
		}
	}
	flight := &proofFlight{done: make(chan struct{})}
	s.flight = flight
	s.mu.Unlock()

	p, err := s.exchange(ctx)
	s.mu.Lock()
	if err == nil {
		s.cached = p
	}
	flight.proof, flight.err = p, err
	s.flight = nil
	close(flight.done)
	s.mu.Unlock()
	return p, err
}

func (s *proofSource) exchange(ctx context.Context) (Proof, error) {
	secret, err := readSecret(s.secretFile)
	if err != nil {
		return Proof{}, err
	}
	form := url.Values{}
	form.Set("grant_type", s.grantType)
	form.Set("client_id", s.clientID)
	form.Set("client_secret", secret)
	form.Set("audience", s.audience)
	if s.scope != "" {
		form.Set("scope", s.scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Proof{}, fmt.Errorf("tokengateway: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return Proof{}, fmt.Errorf("tokengateway: token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Proof{}, fmt.Errorf("tokengateway: read token reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Proof{}, fmt.Errorf("tokengateway: token exchange refused with status %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return Proof{}, fmt.Errorf("tokengateway: parse token reply: %w", err)
	}
	if tok.AccessToken == "" || !strings.EqualFold(tok.TokenType, "Bearer") ||
		tok.ExpiresIn <= 0 || tok.ExpiresIn > int64(maxProofTTL/time.Second) {
		return Proof{}, errors.New("tokengateway: token reply carries no usable proof")
	}
	return Proof{Bearer: tok.AccessToken, ExpiresAt: time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)}, nil
}

// readSecret reads an owner-restricted secret file. A file any other principal
// can read is refused, so a mounted secret keeps its intended boundary.
func readSecret(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("tokengateway: secret_file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("tokengateway: secret_file must be owner-restricted")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("tokengateway: read secret_file: %w", err)
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		return "", errors.New("tokengateway: secret_file is empty")
	}
	return secret, nil
}
