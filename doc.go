// Package portos is the Go SDK for the Port OS API.
//
//	client, err := portos.NewClient(portos.WithToken(token)) // or PORTOS_ACCESS_TOKEN
//	for ep, err := range client.ListEndpoints(ctx, nil) { ... }
//	mr, err := client.Control(ctx, portos.EndpointTarget(id), power.TurnOff())
//	mr, err = client.WaitForResult(ctx, mr.ID)
//
// The generated/ tree is written only by portos-sdkgen (go generate ./...):
//
//   - generated/models: every contract type. Optional fields are pointers; nullable fields are
//     Opt[T]; enums are open string types; unions keep their raw JSON with As<Variant> accessors.
//   - generated/api: one service per API tag, embedded in Client (client.Endpoints,
//     client.Messages, ...). A method's name is its operationId without the tag's noun
//     (listEndpoints -> Endpoints.List, upsertMessageRequest -> Messages.UpsertRequest); paginated
//     operations also have <Method>All, an iter.Seq2 over every page's items.
//   - generated/capabilities/<interface>: typed message builders (power.TurnOff()) and attribute
//     decoders (power.DecodePower) per capability interface.
//   - generated/contract: the contract version and spec hash the SDK was generated from.
package portos

//go:generate go run -C ../portos-sdkgen ./cmd/portos-sdkgen emit --lang go --ir ../_contract/portos.ir.json --out ../portos-go/generated
