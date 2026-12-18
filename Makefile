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

LOCAL     = docker compose -f deploy/local/compose.yaml

.PHONY: local local-sso local-down

# The same with sign-in through a local authentik (deploy/local/compose.sso.yaml):
# ann may sign in, bob is turned away. Its admin UI is at http://127.0.0.1:9000.
local-sso: LOCAL = docker compose -f deploy/local/compose.yaml -f deploy/local/compose.sso.yaml
local-sso: local

# The whole thing on one machine, at http://127.0.0.1:7787: two throwaway
# Docker hosts, their agents and the server (deploy/local). To follow a change
# on its way, run the steps of deploy/local/try.sh in a host:
#
#	make local-alpha-change  a change to alpha's 50-apps arrives in Git
#	make local-alpha-pull    someone pulls on alpha
#	make local-alpha-up      someone brings alpha's stacks up
#	make local-beta-rules    a change to a file beta's 40-monitoring mounts
#	make local-alpha-broken  an image that does not exist, for a sync that fails
#	make local-alpha-dirty   an uncommitted edit on alpha, which a sync refuses
#	                         (local-alpha-clean undoes it)
#	make local-alpha-gone    a container removed by hand on alpha, which is not
#	                         synced on its own: Discord hears of it two polls
#	                         later (local-alpha-up brings it back)
#
# Each step that pushes tells the server as GitHub's webhook would, so the
# agents fetch at once; what changes on a host by hand shows at the next poll,
# a minute at most. What the agents tell Discord shows on the web UI's
# Notifications page.
local: local-down
	docker build -q --target server --build-arg VERSION=$(VERSION) -t mizusaki:local .
	docker build -q --target agent --build-arg VERSION=$(VERSION) -t mizusaki-agent:local .
	$(LOCAL) up -d --wait alpha beta
	$(LOCAL) exec -T alpha /local/seed.sh
	$(LOCAL) exec -T alpha /local/setup.sh
	$(LOCAL) exec -T beta /local/setup.sh
	$(LOCAL) exec -T alpha /local/try.sh change
	$(LOCAL) exec -T beta /local/try.sh new
	$(LOCAL) exec -T beta /local/try.sh file
	$(LOCAL) exec -T beta /local/try.sh orphan
	$(LOCAL) up -d --wait
	@echo "open http://127.0.0.1:7787; Notifications shows what Discord would get"
	@case "$(LOCAL)" in *compose.sso.yaml*) echo "sign in as ann (local-ann-password); bob (local-bob-password) is turned away";; esac

local-alpha-%:
	@$(LOCAL) exec -T alpha /local/try.sh $*

local-beta-%:
	@$(LOCAL) exec -T beta /local/try.sh $*

local-down:
	$(LOCAL) down -v --remove-orphans
