GO_IMAGE ?= golang:1.26-alpine
# The race detector needs cgo, which the alpine image lacks; CI runs it too.
GO_RACE_IMAGE ?= golang:1.26
VERSION  ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)
DOCKER_GO = docker run --rm \
	-v mizusaki-gomod:/go/pkg/mod -v mizusaki-gocache:/root/.cache/go-build \
	-v "$(CURDIR):/src" -w /src $(GO_IMAGE)

.PHONY: test race vet fmt fmt-check tidy image

test:
	$(DOCKER_GO) go test ./...

race:
	docker run --rm -v mizusaki-gomod:/go/pkg/mod -v mizusaki-gocache-race:/root/.cache/go-build \
		-v "$(CURDIR):/src" -w /src $(GO_RACE_IMAGE) go test -race ./...

vet:
	$(DOCKER_GO) go vet ./...

fmt:
	$(DOCKER_GO) gofmt -w .

fmt-check:
	$(DOCKER_GO) sh -c 'test -z "$$(gofmt -l .)"'

tidy:
	$(DOCKER_GO) go mod tidy

image:
	docker build --target server --build-arg VERSION=$(VERSION) -t mizusaki:$(VERSION) .
	docker build --target agent --build-arg VERSION=$(VERSION) -t mizusaki-agent:$(VERSION) .

E2E       = docker compose -f deploy/compose/compose.e2e.yaml

.PHONY: e2e e2e-down

# Integration tests inside throwaway Docker-in-Docker daemons, never against
# the Docker that runs them.
e2e:
	mkdir -p .e2e
	docker run --rm -e CGO_ENABLED=0 \
		-v mizusaki-gomod:/go/pkg/mod -v mizusaki-gocache:/root/.cache/go-build \
		-v "$(CURDIR):/src" -w /src $(GO_IMAGE) go test -tags e2e -c -o .e2e/agent.test ./internal/agent
	$(E2E) up -d --wait
	$(E2E) exec -T docker29 /e2e/agent.test -test.v -test.timeout 5m -test.run E2E
	$(E2E) exec -T -e MIZUSAKI_E2E_OLD=1 docker24 /e2e/agent.test -test.v -test.timeout 5m -test.run E2E

e2e-down:
	$(E2E) down -v
