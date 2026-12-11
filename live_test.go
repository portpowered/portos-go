package portos

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/capabilities"
	"github.com/portpowered/portos-go/generated/capabilities/power"
	"github.com/portpowered/portos-go/generated/models"
)

// Live tests run against production only when PORTOS_ACCESS_TOKEN is set. They read, and they
// write only to a simulator they create and delete. The token is never printed.

func liveClient(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("PORTOS_ACCESS_TOKEN") == "" {
		t.Skip("PORTOS_ACCESS_TOKEN not set")
	}
	opts := []Option{WithUserAgent("portos-go-live-test")}
	if u := os.Getenv("PORTOS_BASE_URL"); u != "" {
		opts = append(opts, WithBaseURL(u))
	}
	c, err := NewClient(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func liveCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func TestLiveSignIn(t *testing.T) {
	c := liveClient(t)
	resp, err := c.Endpoints.Enumerate(liveCtx(t), &api.EnumerateEndpointsParams{MaxResults: Ptr[int64](1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed in; first page has %d endpoint(s)", len(resp.Results))
}

func TestLivePaginatedList(t *testing.T) {
	c := liveClient(t)
	n := 0
	for ep, err := range c.ListEndpoints(liveCtx(t), &api.EnumerateEndpointsParams{MaxResults: Ptr[int64](1)}) {
		if err != nil {
			t.Fatal(err)
		}
		if ep.ID == "" {
			t.Fatal("endpoint without id")
		}
		if n++; n == 3 {
			break
		}
	}
	t.Logf("listed %d endpoint(s) at one per page", n)
}

func TestLiveQuery(t *testing.T) {
	c := liveClient(t)
	n := 0
	for ep, err := range c.QueryEndpoints(liveCtx(t), Match("type", "LIGHT"), WithPageSize(5)) {
		if err != nil {
			t.Fatal(err)
		}
		if ep.Type != "LIGHT" {
			t.Errorf("query for LIGHT returned type %q", ep.Type)
		}
		if n++; n == 5 {
			break
		}
	}
	t.Logf("query matched %d LIGHT endpoint(s) (first page)", n)
}

func TestLiveSimulatorControl(t *testing.T) {
	c := liveClient(t)
	ctx := liveCtx(t)
	var b [4]byte
	_, _ = rand.Read(b[:])
	name := "sdk-test-go-" + hex.EncodeToString(b[:])
	sim, err := c.EndpointSimulators.Upsert(ctx, &models.UpsertSimulatorRequest{
		Name:       models.TypeValue{Type: "PLAIN", Value: name},
		DeviceType: models.SimulatorSharedFieldsDeviceTypeLight,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := deleteTestSimulator(dctx, c, sim.ID); err != nil {
			t.Errorf("delete simulator %s: %v", sim.ID, err)
		} else {
			t.Logf("deleted simulator %s", name)
		}
	})
	if sim.AssociatedEndpointID == nil || *sim.AssociatedEndpointID == "" {
		t.Fatalf("simulator %s has no associated endpoint", sim.ID)
	}
	target := EndpointTarget(*sim.AssociatedEndpointID)
	t.Logf("created simulator %s", name)
	for _, m := range []capabilities.Message{power.TurnOn(), power.TurnOff()} {
		if err := controlTestEndpoint(ctx, t, c, target, m); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		t.Logf("sent %s", m)
	}
	st, err := c.ReadAttribute(ctx, target.ID, power.Namespace, power.AttributePower)
	if err != nil {
		t.Logf("power attribute not readable yet: %v", err)
		return
	}
	v, err := power.DecodePower(st.Value)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("power attribute after turn-off: %s", v.Value)
}

// deleteTestSimulator deletes a simulator this test created. It calls the contract's
// deleteSimulator (DELETE /endpoint-simulators with a body) and, when production answers 404 or
// 405 to that route, falls back to the route production serves: DELETE /endpoint-simulators/{id}
// with If-Match set to the simulator's current ETag.
func deleteTestSimulator(ctx context.Context, c *Client, id string) error {
	err := c.EndpointSimulators.Delete(ctx, &models.DeleteSimulatorRequest{ID: id})
	if err == nil || !(IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusMethodNotAllowed)) {
		return err
	}
	get := &api.Request{OperationID: "getSimulator", Method: http.MethodGet, Path: "/endpoint-simulators/" + id, Auth: true, Idempotent: true}
	if err := c.Do(ctx, get, nil); err != nil {
		return err
	}
	del := &api.Request{OperationID: "deleteSimulator", Method: http.MethodDelete, Path: "/endpoint-simulators/" + id, Auth: true, Idempotent: true,
		Header: http.Header{"If-Match": {get.ResponseHeader.Get("ETag")}}}
	return c.Do(ctx, del, nil)
}

// controlTestEndpoint sends msg with Client.Control (the contract's sendMessage, POST /messages).
// Production answers that route with 403 today and serves the same body at POST
// /message-requests, so on 403 or 404 the test resends there and says so.
func controlTestEndpoint(ctx context.Context, t *testing.T, c *Client, target Target, msg capabilities.Message) error {
	_, err := c.Control(ctx, target, msg)
	if err == nil || !(IsStatus(err, http.StatusForbidden) || IsStatus(err, http.StatusNotFound)) {
		return err
	}
	t.Logf("contract route POST /messages: %v; using production route POST /message-requests", err)
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	body := &models.CreateMessageRequest{
		Message: models.CapabilityRequestMessageFromRaw(raw),
		Target:  models.CreateMessageTarget{Type: models.CreateMessageTargetTypeEndpoint, ID: target.ID},
	}
	var out models.CreateMessageResponse
	return c.Do(ctx, &api.Request{OperationID: "sendMessage", Method: http.MethodPost, Path: "/message-requests", Body: body, Auth: true}, &out)
}
