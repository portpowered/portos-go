// Command list-endpoints prints the caller's endpoints. It reads PORTOS_ACCESS_TOKEN.
package main

import (
	"context"
	"fmt"
	"log"

	portos "github.com/portpowered/portos-go"
	"github.com/portpowered/portos-go/generated/api"
)

func main() {
	ctx := context.Background()
	client, err := portos.NewClient()
	if err != nil {
		log.Fatal(err)
	}
	n := 0
	for ep, err := range client.ListEndpoints(ctx, &api.EnumerateEndpointsParams{MaxResults: portos.Ptr[int64](50)}) {
		if err != nil {
			log.Fatal(err)
		}
		n++
		fmt.Printf("%-12s %-30s %s\n", ep.Type, ep.Name.Value, ep.ID)
	}
	fmt.Printf("%d endpoint(s)\n", n)
}
