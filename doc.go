// Package portos is the Go SDK for the Port OS API.
//
//	client, err := portos.NewClient(portos.WithToken(token)) // or PORTOS_ACCESS_TOKEN
//	for ep, err := range client.ListEndpoints(ctx, nil) { ... }
//	mr, err := client.Control(ctx, portos.EndpointTarget(id), power.TurnOff())
//	mr, err = client.WaitForResult(ctx, mr.ID)
//
// Authentication: WithToken, WithTokenSource (a TokenFunc callback), WithRefreshToken,
// WithClientCredentials, or OAuth for the interactive flows (authorization code with PKCE and a
// LoopbackRedirect, device code, revocation). DPoP (RFC 9449) composes with all of them through
// NewDPoP and WithDPoP. Everything on the wire goes through the injected http.Client, and every
// wait through the injected Clock, so tests fake both.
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

//go:generate bash scripts/generate.sh
