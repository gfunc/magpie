package tokengateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

const externalModelPath = "/v1/token-gateway"

var externalUnaryRoutes = map[Protocol]string{
	Chat:       "/chat/completions/",
	Responses:  "/responses/",
	Messages:   "/messages/",
	Embeddings: "/embeddings/",
	Rerank:     "/rerank/",
}

// DialExternal constructs the public BFF HTTP client. Network I/O starts only
// with a model or Reporter call, so unsupported calls fail before IAM or BFF traffic.
func DialExternal(ctx context.Context, cfg ExternalConfig) (ModelClient, func() error, error) {
	normalized, err := normalizeExternalConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	bffTransport := http.DefaultTransport.(*http.Transport).Clone()
	iamTransport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{
		Transport: bffTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	iamClient := &http.Client{
		Transport: iamTransport,
		Timeout:   30 * time.Second,
	}
	c := &externalClient{
		origin: normalized.BFFOrigin,
		client: client,
		proofs: newExternalProofSource(normalized, iamClient),
	}
	closeFn := func() error {
		bffTransport.CloseIdleConnections()
		iamTransport.CloseIdleConnections()
		return nil
	}
	return c, closeFn, nil
}

type externalClient struct {
	origin string
	client *http.Client
	proofs ProofSource
}

func (c *externalClient) List(ctx context.Context) (ModelPage, error) {
	resp, err := c.do(ctx, http.MethodGet, "/models", nil, "")
	if err != nil {
		return ModelPage{}, err
	}
	body, err := readExternalBody(resp)
	if err != nil {
		return ModelPage{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ModelPage{}, &Refusal{Status: resp.StatusCode, Message: string(body)}
	}
	var wire struct {
		Models []struct {
			ModelID     string `json:"model_id"`
			DisplayName string `json:"display_name"`
			Description string `json:"description"`
			Status      string `json:"status"`
		} `json:"models"`
		NextPageToken string `json:"next_page_token"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return ModelPage{}, errors.New("tokengateway: invalid public model list")
	}
	page := ModelPage{NextPageToken: wire.NextPageToken}
	for _, model := range wire.Models {
		if !validGroupID(model.ModelID) {
			return ModelPage{}, errors.New("tokengateway: public model list carries an invalid model id")
		}
		page.Models = append(page.Models, PublicModel{
			ModelID:     model.ModelID,
			DisplayName: model.DisplayName,
			Description: model.Description,
			Status:      model.Status,
		})
	}
	return page, nil
}

func (c *externalClient) Unary(ctx context.Context, call ModelCall) (ModelReply, error) {
	route, ok := externalUnaryRoutes[call.Protocol]
	if !ok {
		return ModelReply{}, ErrUnsupportedProtocol
	}
	if !validGroupID(call.ModelID) {
		return ModelReply{}, errors.New("tokengateway: invalid public model id")
	}
	if !ValidKey(call.Key) {
		return ModelReply{}, errors.New("tokengateway: invalid idempotency key")
	}
	path := route + url.PathEscape(call.ModelID)
	resp, err := c.do(ctx, http.MethodPost, path, call.Body, call.Key)
	if err != nil {
		return ModelReply{}, err
	}
	body, err := readExternalBody(resp)
	if err != nil {
		return ModelReply{}, err
	}
	return ModelReply{Status: resp.StatusCode, Body: body, Headers: externalResponseHeaders(resp)}, nil
}

// Stream returns before proof acquisition or network I/O in this unit.
func (c *externalClient) Stream(context.Context, ModelCall, func(Frame) error) error {
	return ErrStreamUnsupported
}

func (c *externalClient) do(ctx context.Context, method, path string, body []byte, key string) (*http.Response, error) {
	proof, err := c.proofs.Proof(ctx)
	if err != nil {
		return nil, err
	}
	var input io.Reader
	if body != nil {
		input = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+externalModelPath+path, input)
	if err != nil {
		return nil, errors.New("tokengateway: build external request")
	}
	req.Header.Set("Authorization", "Bearer "+proof.Bearer)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, externalUnavailable()
	}
	return resp, nil
}

func readExternalBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, externalUnavailable()
	}
	const maxBody = 256 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		return nil, externalUnavailable()
	}
	return body, nil
}

func externalResponseHeaders(resp *http.Response) []Header {
	var out []Header
	if values := resp.Header.Values("Cache-Control"); len(values) != 0 {
		out = append(out, Header{Name: "Cache-Control", Values: append([]string(nil), values...)})
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out
	}
	for _, name := range []string{"Content-Language", "X-Adapter-Tag"} {
		if values := resp.Header.Values(name); len(values) != 0 {
			out = append(out, Header{Name: name, Values: append([]string(nil), values...)})
		}
	}
	return out
}

func externalUnavailable() error {
	return &Refusal{Status: http.StatusServiceUnavailable, Reason: "ENFORCEMENT_UNAVAILABLE", Message: "token gateway unavailable"}
}
