# Regenerate generated/ from the contract IR with portos-sdkgen (a sibling checkout).
SDKGEN ?= ../portos-sdkgen
IR ?= ../_contract/portos.ir.json

.PHONY: generate vet test live
generate:
	go run -C $(SDKGEN) ./cmd/portos-sdkgen emit --lang go --ir $(abspath $(IR)) --out $(abspath generated)
	gofmt -l generated

vet:
	go vet ./...

test: vet
	go test ./...

# Needs PORTOS_ACCESS_TOKEN; reads, plus one simulator it creates and deletes.
live:
	go test -count=1 -run Live -v .
