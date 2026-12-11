// Command control-simulator creates a simulated light, turns it on and off, reads its power
// attribute, and deletes it. It reads PORTOS_ACCESS_TOKEN and touches only the simulator it
// creates.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"

	portos "github.com/portpowered/portos-go"
	"github.com/portpowered/portos-go/generated/api"
	"github.com/portpowered/portos-go/generated/capabilities"
	"github.com/portpowered/portos-go/generated/capabilities/power"
	"github.com/portpowered/portos-go/generated/models"
)

func main() {
	ctx := context.Background()
	client, err := portos.NewClient()
	if err != nil {
		log.Fatal(err)
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	sim, err := client.EndpointSimulators.Upsert(ctx, &models.UpsertSimulatorRequest{
		Name:       models.TypeValue{Type: "PLAIN", Value: "sdk-example-" + hex.EncodeToString(b[:])},
		DeviceType: models.SimulatorSharedFieldsDeviceTypeLight,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := deleteSimulator(ctx, client, sim.ID); err != nil {
			log.Printf("delete simulator %s: %v", sim.ID, err)
		}
	}()
	target := portos.EndpointTarget(*sim.AssociatedEndpointID)
	fmt.Println("created", sim.Name.Value, "->", target.ID)

	for _, msg := range []capabilities.Message{power.TurnOn(), power.TurnOff()} {
		if _, err := client.Control(ctx, target, msg); err != nil {
			log.Printf("send %s: %v", msg, err)
			return
		}
		fmt.Println("sent", msg)
	}
	if st, err := client.ReadAttribute(ctx, target.ID, power.Namespace, power.AttributePower); err == nil {
		v, err := power.DecodePower(st.Value)
		fmt.Println("power:", v.Value, err)
	}
}

// deleteSimulator calls deleteSimulator, falling back to the route production serves today
// (DELETE /endpoint-simulators/{id} with If-Match) when the contract route is not found.
func deleteSimulator(ctx context.Context, c *portos.Client, id string) error {
	err := c.EndpointSimulators.Delete(ctx, &models.DeleteSimulatorRequest{ID: id})
	if err == nil || !portos.IsStatus(err, http.StatusNotFound) {
		return err
	}
	get := &api.Request{OperationID: "getSimulator", Method: http.MethodGet, Path: "/endpoint-simulators/" + id, Auth: true, Idempotent: true}
	if err := c.Do(ctx, get, nil); err != nil {
		return err
	}
	return c.Do(ctx, &api.Request{OperationID: "deleteSimulator", Method: http.MethodDelete, Path: "/endpoint-simulators/" + id,
		Auth: true, Idempotent: true, Header: http.Header{"If-Match": {get.ResponseHeader.Get("ETag")}}}, nil)
}
