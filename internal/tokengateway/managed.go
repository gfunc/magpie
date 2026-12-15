package tokengateway

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"

	gollmv1 "github.com/yetone/magpie/internal/tokengateway/gollmv1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// DialManaged dials the managed direct-gollm client once. The returned close
// releases the connection. The proof source reads its secret from the mounted
// file; neither the secret nor a cached proof touches local provider state.
func DialManaged(ctx context.Context, cfg Config) (ModelClient, func() error, error) {
	if err := cfg.validate(); err != nil {
		return nil, nil, err
	}
	target, plaintext, err := grpcTarget(cfg.GollmGRPCAddr)
	if err != nil {
		return nil, nil, err
	}
	var creds credentials.TransportCredentials
	if plaintext {
		creds = insecure.NewCredentials()
	} else {
		creds = credentials.NewTLS(&tls.Config{})
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, nil, err
	}
	c := &managedClient{
		proxy:    gollmv1.NewModelProxyServiceClient(conn),
		reporter: gollmv1.NewReporterServiceClient(conn),
		conn:     conn,
		proofs:   newSAProofSource(cfg, nil),
	}
	c.unary = map[Protocol]unaryRPC{
		Chat:       c.proxy.ChatCompletions,
		Responses:  c.proxy.Responses,
		Messages:   c.proxy.Messages,
		Embeddings: c.proxy.Embeddings,
		Rerank:     c.proxy.Rerank,
	}
	return c, conn.Close, nil
}

type unaryRPC func(context.Context, *gollmv1.UnaryRequest, ...grpc.CallOption) (*gollmv1.UnaryResponse, error)

type managedClient struct {
	proxy    gollmv1.ModelProxyServiceClient
	reporter gollmv1.ReporterServiceClient
	conn     *grpc.ClientConn
	proofs   ProofSource
	unary    map[Protocol]unaryRPC
}

func (c *managedClient) List(ctx context.Context) (ModelPage, error) {
	ctx, err := c.withBearer(ctx)
	if err != nil {
		return ModelPage{}, err
	}
	resp, err := c.proxy.ListPublicModels(ctx, &gollmv1.ListPublicModelsRequest{})
	if err != nil {
		return ModelPage{}, refusalFromError(err)
	}
	page := ModelPage{NextPageToken: resp.GetNextPageToken()}
	for _, m := range resp.GetModels() {
		page.Models = append(page.Models, PublicModel{
			ModelID:     m.GetModelId(),
			DisplayName: m.GetDisplayName(),
			Description: m.GetDescription(),
			Status:      m.GetStatus().String(),
		})
	}
	return page, nil
}

func (c *managedClient) Unary(ctx context.Context, call ModelCall) (ModelReply, error) {
	rpc, ok := c.unary[call.Protocol]
	if !ok {
		return ModelReply{}, ErrUnsupportedProtocol
	}
	if !ValidKey(call.Key) {
		return ModelReply{}, errors.New("tokengateway: invalid idempotency key")
	}
	ctx, err := c.withBearer(ctx)
	if err != nil {
		return ModelReply{}, err
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "idempotency-key", call.Key)
	resp, err := rpc(ctx, &gollmv1.UnaryRequest{ModelId: call.ModelID, Body: call.Body})
	if err != nil {
		return ModelReply{}, refusalFromError(err)
	}
	reply := ModelReply{
		Status:       int(resp.GetStatus()),
		Body:         resp.GetBody(),
		InvocationID: resp.GetInvocationId(),
	}
	for _, h := range resp.GetResponseHeaders() {
		reply.Headers = append(reply.Headers, Header{Name: h.GetName(), Values: h.GetValues()})
	}
	return reply, nil
}

// Stream is not served by the managed adapter in this unit. A streamed target
// fails closed; the gateway seam refuses it before any local fallback.
func (c *managedClient) Stream(context.Context, ModelCall, func(Frame) error) error {
	return ErrStreamUnsupported
}

func (c *managedClient) withBearer(ctx context.Context) (context.Context, error) {
	proof, err := c.proofs.Proof(ctx)
	if err != nil {
		return nil, err
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+proof.Bearer)), nil
}

func refusalFromError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return &Refusal{Status: http.StatusServiceUnavailable, Reason: "ENFORCEMENT_UNAVAILABLE", Message: "token gateway unavailable"}
	}
	r := &Refusal{Status: httpStatus(st.Code()), Message: st.Message()}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			r.Reason = info.GetReason()
		}
	}
	return r
}

func httpStatus(code codes.Code) int {
	switch code {
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.ResourceExhausted:
		return http.StatusTooManyRequests
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	case codes.InvalidArgument, codes.FailedPrecondition, codes.OutOfRange:
		return http.StatusBadRequest
	case codes.NotFound:
		return http.StatusNotFound
	case codes.AlreadyExists, codes.Aborted:
		return http.StatusConflict
	case codes.DeadlineExceeded:
		return http.StatusGatewayTimeout
	case codes.Canceled:
		return 499
	default:
		return http.StatusBadGateway
	}
}
