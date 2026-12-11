# portos-go

Go SDK for the Port OS API. Go 1.24, standard library only.

```sh
go get github.com/portpowered/portos-go
```

## Authenticate

```go
client, err := portos.NewClient()                       // PORTOS_ACCESS_TOKEN
client, err := portos.NewClient(portos.WithToken(tok))  // a fixed bearer token
client, err := portos.NewClient(portos.WithTokenSource(src))
client, err := portos.NewClient(portos.WithRefreshToken(portos.RefreshConfig{
	RefreshToken: rt, ClientID: id,
	OnRotate: func(refresh string) { /* store the new refresh token */ },
}))
```

The refresh source renews the access token a minute before it expires, and once more after a 401.

## First calls

```go
ctx := context.Background()
for ep, err := range client.ListEndpoints(ctx, nil) { // every page
	if err != nil { return err }
	fmt.Println(ep.ID, ep.Name.Value)
}
for ep, err := range client.QueryEndpoints(ctx, portos.Match("type", "LIGHT")) { ... }
_, err = client.Control(ctx, portos.EndpointTarget(id), power.TurnOff())
st, err := client.ReadAttribute(ctx, id, power.Namespace, power.AttributePower)
on, err := power.DecodePower(st.Value)
```

Every contract operation is a method on a service of `Client`, such as `client.Endpoints.Enumerate`,
`client.EndpointSimulators.Upsert` or `client.Messages.Send`. Errors are `*portos.APIError` with
`Code`, `Family`, `StatusCode` and `RequestID`. Use `portos.IsCode`, `portos.IsFamily` or `portos.IsStatus` to check them.

## Behaviour

- **Retries:** idempotent requests retry on network errors and 429/502/503/504, with exponential backoff and jitter. Other requests retry only on 429/503 that carry `Retry-After`. A `Retry-After` longer than `RetryPolicy.MaxRetryAfter` returns the error instead of waiting.
- **Idempotency keys:** writes (POST/PUT/PATCH/DELETE) send an `Idempotency-Key`, the same one on every retry of a call. To set your own, use `portos.WithIdempotencyKey(ctx, key)`.
- **Timeouts and headers:** every call takes a `context.Context`; each attempt has its own timeout (`WithTimeout`, default 30 s). The `User-Agent` is `portos-go/<version> contract/<contract version>`.

## Models

| Contract | Go |
|---|---|
| optional field | pointer (`portos.Ptr(v)` builds one) |
| nullable field | `portos.Opt[T]` (`Some(v)`, `Null[T]()`, unset) |
| enum | open string type with constants; unknown values round-trip |
| union | raw JSON plus `As<Variant>()` accessors and `Discriminator()` when the contract names one; unknown variants are kept |
| `additionalProperties` | `AdditionalProperties` map, merged into the JSON |

## Naming

A method is its operationId in Pascal case, with the noun of the operation's tag removed:
`enumerateEndpoints` → `Endpoints.Enumerate`, `endpointQuery` → `Endpoints.Query`,
`addEndpointGroupMembers` → `EndpointGroups.AddMembers`, `sendMessage` → `Messages.Send`.
If removing the noun would leave nothing, or two methods would collide, the full name is kept.
Paginated operations also have `<Method>All`, which returns an `iter.Seq2` over every page.
Params structs are `<OperationId>Params`. A capability interface is the package
`generated/capabilities/<name>`, with one builder per message and a `Decode<Attribute>` per attribute.

## Regenerate

`generated/` is written only by [portos-sdkgen](../portos-sdkgen) from the contract IR:

```sh
make generate      # or: go generate ./...
make test          # go vet + go test (fake transport and clock, no network)
PORTOS_ACCESS_TOKEN=... make live   # reads, plus one simulator it creates and deletes
```

## Examples

- `examples/list-endpoints` lists your endpoints.
- `examples/control-simulator` creates a simulated light, turns it on and off, then deletes it.
