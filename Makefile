.PHONY: run test race vet demo

run:
	go run ./cmd/server

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

demo:
	./scripts/demo.sh
