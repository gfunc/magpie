package tokengateway

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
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

func (c *managedClient) Stream(ctx context.Context, call ModelCall, emit func(Frame) error) error {
	if err := validateStreamCall(call, emit); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	outCtx, err := c.withBearer(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unavailable()
	}
	outCtx = metadata.AppendToOutgoingContext(outCtx, "idempotency-key", call.Key)
	rpc := c.proxy.StreamChatCompletions
	switch call.Protocol {
	case Responses:
		rpc = c.proxy.StreamResponses
	case Messages:
		rpc = c.proxy.StreamMessages
	}
	stream, err := rpc(outCtx, &gollmv1.UnaryRequest{ModelId: call.ModelID, Body: call.Body}, grpc.MaxCallRecvMsgSize(maxStreamMessage), grpc.MaxRetryRPCBufferSize(0))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return grpcStreamRefusal(err)
	}
	return receiveFrames(ctx, call.Protocol, func() (Frame, error) {
		item, err := stream.Recv()
		if err == io.EOF {
			return Frame{}, err
		}
		if err != nil {
			return Frame{}, grpcStreamRefusal(err)
		}
		frame := Frame{Data: item.GetData()}
		switch item.GetKind() {
		case gollmv1.StreamItemKind_STREAM_ITEM_KIND_DELTA:
			frame.Kind = FrameDelta
		case gollmv1.StreamItemKind_STREAM_ITEM_KIND_TERMINAL:
			frame.Kind = FrameTerminal
		case gollmv1.StreamItemKind_STREAM_ITEM_KIND_ERROR:
			frame.Kind = FrameError
			frame.Failure = item.GetFailure().GetReason()
		default:
			return Frame{}, invalidStream()
		}
		return frame, nil
	}, emit)
}

func grpcStreamRefusal(err error) *Refusal {
	refusal := refusalFromError(err)
	switch status.Code(err) {
	case codes.Unimplemented:
		refusal.Status = http.StatusNotImplemented
	case codes.Internal, codes.DataLoss, codes.Unknown:
		refusal.Status = http.StatusInternalServerError
	}
	if refusal.Reason == "" || !jsonObject([]byte(refusal.Message)) {
		refusal.Message = ""
	}
	if refusal.Reason == "" {
		refusal.Reason = defaultStreamReason(refusal.Status)
	}
	return refusal
}

func (c *managedClient) withBearer(ctx context.Context) (context.Context, error) {
	proof, err := c.proofs.Proof(ctx)
	if err != nil {
		return nil, err
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+proof.Bearer)), nil
}

func refusalFromError(err error) *Refusal {
	st, ok := status.FromError(err)
	if !ok {
		return unavailable()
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
