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
