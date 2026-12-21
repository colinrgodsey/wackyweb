package wackyclient

import (
	"context"
	"errors"
	"fmt"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// AgentClient is the narrowed protocol surface this tool actually uses: declaring only
// the methods it calls, rather than agentv1.AgentServiceClient wholesale, means adding a
// call is a deliberate, visible change to this interface, not silent scope creep.
type AgentClient interface {
	ListAgents(ctx context.Context, in *agentv1.ListAgentsRequest, opts ...grpc.CallOption) (*agentv1.ListAgentsResponse, error)
	InspectAgent(ctx context.Context, in *agentv1.InspectAgentRequest, opts ...grpc.CallOption) (*agentv1.InspectAgentResponse, error)
	InspectAgentLocks(ctx context.Context, in *agentv1.InspectAgentLocksRequest, opts ...grpc.CallOption) (*agentv1.InspectAgentLocksResponse, error)
	ReadSession(ctx context.Context, in *agentv1.ReadSessionRequest, opts ...grpc.CallOption) (*agentv1.ReadSessionResponse, error)
	AddAndGenerateTurnStream(ctx context.Context, in *agentv1.AddAndGenerateTurnStreamRequest, opts ...grpc.CallOption) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error)
	CancelTurn(ctx context.Context, in *agentv1.CancelTurnRequest, opts ...grpc.CallOption) (*agentv1.CancelTurnResponse, error)
	ListScratchpads(ctx context.Context, in *agentv1.ListScratchpadsRequest, opts ...grpc.CallOption) (*agentv1.ListScratchpadsResponse, error)
	GetScratchpad(ctx context.Context, in *agentv1.GetScratchpadRequest, opts ...grpc.CallOption) (*agentv1.GetScratchpadResponse, error)
	GetScratchpadData(ctx context.Context, in *agentv1.GetScratchpadDataRequest, opts ...grpc.CallOption) (*agentv1.GetScratchpadDataResponse, error)
	SearchScratchpad(ctx context.Context, in *agentv1.SearchScratchpadRequest, opts ...grpc.CallOption) (*agentv1.SearchScratchpadResponse, error)
	AddMedia(ctx context.Context, in *agentv1.AddMediaRequest, opts ...grpc.CallOption) (*agentv1.AddMediaResponse, error)
	SubscribeSession(ctx context.Context, in *agentv1.SubscribeSessionRequest, opts ...grpc.CallOption) (agentv1.AgentService_SubscribeSessionClient, error)
}

// Compile-time proof the narrowed view matches the real protocol client.
var _ AgentClient = agentv1.AgentServiceClient(nil)

// Server is the protocol client plus lifecycle for the stdio backend (either local
// stdio-serve or remote tcp-bridge).
type Server struct {
	// The full protocol client is embedded so Server satisfies AgentClient by
	// construction; callers that only need the narrowed view can still depend on
	// AgentClient instead of this concrete type.
	agentv1.AgentServiceClient
	conn   *grpc.ClientConn
	dialer *ProcessDialer
}

// Spawn constructs a local-workspace stdio-serve protocol client.
func Spawn(ctx context.Context, bin, wsDir string) (*Server, error) {
	return SpawnTarget(ctx, bin, Target{WorkspaceDir: wsDir})
}

// SpawnTarget constructs the stdio protocol client with reconnection for either a local
// workspace (stdio-serve) or a remote wackypub server (tcp-bridge). The gRPC idle reaper
// is disabled so an idle period does not close the transport and kill the child.
func SpawnTarget(ctx context.Context, bin string, target Target) (*Server, error) {
	dialer := NewTargetDialer(ctx, bin, target)
	// Session turns can carry embedded image parts, so a single read can exceed the
	// 4MB gRPC default; raise both directions to match the server.
	const maxGRPCMsgSize = 50 * 1024 * 1024
	gc, err := grpc.NewClient("passthrough:///stdio",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer.Dial),
		grpc.WithIdleTimeout(0),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(maxGRPCMsgSize),
			grpc.MaxCallSendMsgSize(maxGRPCMsgSize),
		),
	)
	if err != nil {
		_ = dialer.Close()
		return nil, fmt.Errorf("constructing stdio grpc client: %w", err)
	}
	return &Server{AgentServiceClient: agentv1.NewAgentServiceClient(gc), conn: gc, dialer: dialer}, nil
}

// Close tears down the client: closes the transport and reaps the live child. Idempotent;
// safe to call on a nil receiver.
func (s *Server) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.dialer != nil {
		if err := s.dialer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.conn != nil {
		if err := s.conn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
