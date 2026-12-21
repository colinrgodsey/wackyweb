package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
)

type slowInspectClient struct {
	fakeAgentClient
	ids     []string
	stallID string
}

func (c *slowInspectClient) ListAgents(_ context.Context, _ *agentv1.ListAgentsRequest, _ ...grpc.CallOption) (*agentv1.ListAgentsResponse, error) {
	return &agentv1.ListAgentsResponse{AgentIds: c.ids}, nil
}

func (c *slowInspectClient) InspectAgent(ctx context.Context, in *agentv1.InspectAgentRequest, _ ...grpc.CallOption) (*agentv1.InspectAgentResponse, error) {
	if in.GetAgentId() == c.stallID {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &agentv1.InspectAgentResponse{
		RuntimeJsonValid: true,
		SessionTurnCount: 12,
		DiscoveredSkills: []string{"s1"},
	}, nil
}

func TestHandleAgents_SlowAgentDoesNotStarveOthers(t *testing.T) {
	prev := inspectAgentTimeout
	inspectAgentTimeout = 60 * time.Millisecond
	t.Cleanup(func() { inspectAgentTimeout = prev })

	fake := &slowInspectClient{
		ids:     []string{"alpha", "busy", "gamma"},
		stallID: "busy",
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	resp, err := client.Get(srv.URL + "/api/agents")
	if err != nil {
		t.Fatalf("GET /api/agents: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/agents = %d, want 200", resp.StatusCode)
	}
	var got []agentSummary
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	if got[0].ID != "alpha" || !got[0].RuntimeValid || got[0].SessionTurns != 12 {
		t.Fatalf("got[0] = %+v, want alpha valid with 12 turns", got[0])
	}
	if got[1].ID != "busy" || got[1].RuntimeValid || got[1].SessionTurns != 0 {
		t.Fatalf("got[1] = %+v, want busy fallback with 0 turns", got[1])
	}
	if got[2].ID != "gamma" || !got[2].RuntimeValid || got[2].SessionTurns != 12 {
		t.Fatalf("got[2] = %+v, want gamma valid with 12 turns", got[2])
	}
}
