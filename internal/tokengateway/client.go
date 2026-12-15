// Package tokengateway owns the typed ports, configuration, and proof
// providers for executing and reporting model calls through the token gateway
// instead of a second local accounting authority. The managed client speaks
// gollm's public gRPC surface directly with a tenant-local service-account proof.
// The external client uses a scoped external Application proof on the public BFF
// HTTP routes.
package tokengateway

import (
	"context"
	"errors"
	"strings"
)

// Protocol is one public model protocol. The protocol is the gRPC method, so
// a call cannot claim a protocol its method does not serve.
type Protocol string

const (
	Chat       Protocol = "chat"
	Responses  Protocol = "responses"
	Messages   Protocol = "messages"
	Embeddings Protocol = "embeddings"
	Rerank     Protocol = "rerank"
)

// TargetPrefix opts a model into token-gateway execution. A model named
// "token-gateway/<model_id>" is routed to the gateway, never to a local
// provider, and the prefix is stripped once for the upstream model id.
const TargetPrefix = "token-gateway/"

// Target reports whether model names a token-gateway target and returns the
// routing group id the prefix carries. The id is one path segment of 1-126
// printable ASCII bytes with no slash.
func Target(model string) (string, bool) {
	id, ok := strings.CutPrefix(model, TargetPrefix)
	if !ok || !validGroupID(id) {
		return "", false
	}
	return id, true
}

func validGroupID(id string) bool {
	if len(id) == 0 || len(id) > 126 || strings.Contains(id, "/") {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < 0x21 || id[i] > 0x7e {
			return false
		}
	}
	return true
}

// ValidKey reports whether key is a usable idempotency key: 1-255 printable
// ASCII bytes.
func ValidKey(key string) bool {
	if len(key) == 0 || len(key) > 255 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// ModelCall is one public model call. Key is the stable idempotency key the
// logical call carries; a retry reuses it so the upstream replays the first
// outcome instead of executing again.
type ModelCall struct {
	Protocol Protocol
	ModelID  string
	Body     []byte
	Key      string
}

// Header is one declaration-authored response header on a successful reply.
type Header struct {
	Name   string
	Values []string
}

// ModelReply carries the upstream status and exact protocol body.
// InvocationID is the private correlation the managed transport exposes; it
// is empty when the transport does not return one.
type ModelReply struct {
	Status       int
	Body         []byte
	InvocationID string
	Headers      []Header
}

// PublicModel is one routing group as the public catalog shows it. It carries
// no deployment, channel, key, secret, price, or cost.
type PublicModel struct {
	ModelID     string
	DisplayName string
	Description string
	Status      string
}

// ModelPage is one public model listing. NextPageToken is the upstream's; the
// port does not advertise paging beyond the returned list.
type ModelPage struct {
	Models        []PublicModel
	NextPageToken string
}

// FrameKind identifies the one frame a server stream carries.
type FrameKind int

const (
	FrameDelta FrameKind = iota
	FrameTerminal
	FrameError
)

// Frame is one protocol frame: the exact SSE data payload and its kind. On
// FrameError, Failure names the closed reason and Data is the protocol error.
type Frame struct {
	Data    []byte
	Kind    FrameKind
	Failure string
}

// ModelClient is the port both the managed gRPC adapter and the external BFF
// adapter satisfy. The gateway seam depends on this, not on a transport.
type ModelClient interface {
	List(context.Context) (ModelPage, error)
	Unary(context.Context, ModelCall) (ModelReply, error)
	Stream(context.Context, ModelCall, func(Frame) error) error
}

// ErrUnsupportedProtocol is a protocol the gateway surface does not serve.
var ErrUnsupportedProtocol = errors.New("tokengateway: unsupported protocol")

// ErrStreamUnsupported is a streamed call this client does not serve. Both
// adapters in this unit serve unary calls only; a streamed target fails closed
// rather than falling back to a local provider.
var ErrStreamUnsupported = errors.New("tokengateway: streaming unsupported")

// Refusal is a typed upstream refusal. The gateway relays its status and body
// to the caller and never falls back to a local provider on it.
type Refusal struct {
	Status  int
	Reason  string
	Message string
}

func (e *Refusal) Error() string {
	if e.Reason != "" {
		return "tokengateway: " + e.Reason
	}
	return "tokengateway: refusal"
}
