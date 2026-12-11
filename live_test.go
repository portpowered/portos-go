package portos

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	resp, err := c.Endpoints.List(liveCtx(t), &api.ListEndpointsParams{MaxResults: Ptr[int64](1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed in; first page has %d endpoint(s)", len(resp.Results))
}

func TestLivePaginatedList(t *testing.T) {
	c := liveClient(t)
	n := 0
	for ep, err := range c.ListEndpoints(liveCtx(t), &api.ListEndpointsParams{MaxResults: Ptr[int64](1)}) {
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
	sim, err := c.EndpointSimulators.Upsert(ctx, nil, &models.UpsertSimulatorRequest{
		Name:       models.TypeValue{Type: "PLAIN", Value: name},
		DeviceType: models.UpsertSimulatorRequestDeviceTypeLight,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// Read the current etag: the provider may have touched the simulator since creation.
		if err := c.DeleteSimulator(dctx, sim.ID, ""); err != nil {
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
		mr, err := c.Control(ctx, target, m)
		if err != nil {
			t.Fatalf("%s: %v", m, err)
		}
		t.Logf("sent %s: request status %s", m.Name, mr.Status)
		mr, err = c.WaitForResult(ctx, mr.ID)
		if err != nil {
			t.Fatalf("wait %s: %v", m.Name, err)
		}
		if !IsFinal(mr.Status) {
			t.Fatalf("%s: status %s is not final", m.Name, mr.Status)
		}
		if mr.Status != models.MessageRequestStatusSucceeded {
			t.Errorf("%s: final status %s, errors %+v", m.Name, mr.Status, mr.Errors)
		}
		t.Logf("%s reached %s (%d result(s))", m.Name, mr.Status, len(mr.Results))
	}
	st, err := c.ReadAttribute(ctx, target.ID, power.Namespace, power.AttributePower)
	if err != nil {
		t.Logf("power attribute not readable: %v", err)
		return
	}
	v, err := power.DecodePower(st.Value)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("power attribute after turn-off: %q (raw %v)", v.Value, st.Value)
}
