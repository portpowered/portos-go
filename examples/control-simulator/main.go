// Command control-simulator creates a simulated light, turns it on and off and waits for each
// message request to finish, reads its power attribute, and deletes it. It reads
// PORTOS_ACCESS_TOKEN and touches only the simulator it creates.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"

	portos "github.com/portpowered/portos-go"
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
	sim, err := client.EndpointSimulators.Upsert(ctx, nil, &models.UpsertSimulatorRequest{
		Name:       models.TypeValue{Type: "PLAIN", Value: "sdk-example-" + hex.EncodeToString(b[:])},
		DeviceType: models.UpsertSimulatorRequestDeviceTypeLight,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := client.DeleteSimulator(ctx, sim.ID, ""); err != nil {
			log.Printf("delete simulator %s: %v", sim.ID, err)
		}
	}()
	target := portos.EndpointTarget(*sim.AssociatedEndpointID)
	fmt.Println("created", sim.Name.Value, "->", target.ID)

	for _, msg := range []capabilities.Message{power.TurnOn(), power.TurnOff()} {
		mr, err := client.Control(ctx, target, msg)
		if err == nil {
			mr, err = client.WaitForResult(ctx, mr.ID)
		}
		if err != nil {
			log.Printf("%s: %v", msg, err)
			return
		}
		fmt.Println(msg.Name, "->", mr.Status)
	}
	if st, err := client.ReadAttribute(ctx, target.ID, power.Namespace, power.AttributePower); err == nil {
		v, err := power.DecodePower(st.Value)
		fmt.Println("power:", v.Value, err)
	}
}
