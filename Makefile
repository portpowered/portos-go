# Regenerate generated/ from the contract release contract.json names, with the portos-sdkgen it pins
# (PORTOS_SDKGEN=<checkout> uses a local portos-sdkgen instead).
.PHONY: generate vet test live
generate:
	bash scripts/generate.sh
	gofmt -l generated

vet:
	go vet ./...

test: vet
	go test ./...

# Needs PORTOS_ACCESS_TOKEN; reads, plus one simulator it creates and deletes.
live:
	go test -count=1 -run Live -v .
