# Targets: plan P1.0 D7, the same as arena's. Toolchain: tools/versions.env (identical to arena's; make doctor checks).
SHELL := bash
.DEFAULT_GOAL := help

include tools/versions.env

export PATH := $(CURDIR)/.tools/bin:$(CURDIR)/.tools/go/bin:$(CURDIR)/.tools/node/bin:$(PATH)
export GOTOOLCHAIN := local
# The .NET SDK and Kiota (arena-oss's C# contract clients, plan P1.2 T01): no telemetry, first-run text or hints.
export DOTNET_CLI_TELEMETRY_OPTOUT := 1
export DOTNET_NOLOGO := 1
export DOTNET_SKIP_FIRST_TIME_EXPERIENCE := 1
export KIOTA_TUTORIAL_ENABLED := false

# MOD=<path> limits tests to one component, e.g. MOD=agent or MOD=contract/testkit.
PKGS := $(if $(MOD),./$(MOD)/...,./...)

.PHONY: help bootstrap doctor sources sources-check gen gen-check lint test e2e ui ui-visual ui-a11y build image-probe image-mockagent image-agent image-runtime image-runtime-go image-sample image-webgame docs docs-serve check check-reset

# A step of `make check` with nothing to test yet prints SKIPPED and is listed again when check ends, so a pass
# never hides an empty layer (arena plan P1.0 D27).
SKIPPED := bin/.check-skipped
skip = mkdir -p bin && echo "SKIPPED $(1): $(2)" | tee -a $(SKIPPED)

help: ## List the targets
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/' | expand -t 16

bootstrap: ## Install the pinned toolchain into .tools/ (outside the dev container)
	tools/bootstrap.sh

doctor: ## Check every tool against tools/versions.env, and Docker
	@tools/doctor.sh

sources: ## Nothing to do: arena-oss cites no pinned Flux sources
	@echo "sources: nothing to do in arena-oss (the pinned Flux sources are checked out from arena)"

sources-check: ## Nothing to do: arena-oss cites no pinned Flux sources
	@echo "sources-check: nothing to do in arena-oss"

KIOTA := kiota generate -l CSharp --clean-output --exclude-backward-compatible --log-level Warning

gen: ## Generate from contract/openapi: JSON Schemas, the Go client and server, the TypeScript and C# clients (P1.2 T01); the Web SDK's modules into the web game's page (arena plan P2.3 T06); llms.txt from the guides (P2.10 T23)
	go run ./tools/genschema
	cd contract/agentapi && go tool oapi-codegen -config oapi-codegen.yaml ../openapi/agent.yaml
	cd contract/controlapi && go tool oapi-codegen -config oapi-codegen.yaml ../openapi/control.yaml
	cd contract/ts && npm ci --no-audit --no-fund --silent && npm run -s gen
	$(KIOTA) -d contract/openapi/agent.yaml -o contract/csharp/Generated/Agent -c AgentClient -n FluxArena.Contract.Agent >/dev/null
	$(KIOTA) -d contract/openapi/control.yaml -o contract/csharp/Generated/Control -c ControlClient -n FluxArena.Contract.Control >/dev/null
	cd sdk/web && npm ci --no-audit --no-fund --silent && npm run -s build
	mkdir -p examples/web-game/web/sdk && cp sdk/web/dist/src/{matchmaking,auth,net}.js examples/web-game/web/sdk/
	for game in coins planes; do mkdir -p examples/$$game/page/sdk && cp sdk/web/dist/src/*.js examples/$$game/page/sdk/ && rm examples/$$game/page/sdk/webhooks.js || exit 1; done
	go run ./tools/gendocs

gen-check: gen ## Fail if make gen changes any file
	@if [[ -n "$$(git status --porcelain)" ]]; then git status --short; echo "gen-check: make gen changed files; commit them"; exit 1; fi

# What a studio runs on its own computer, Windows and macOS included. No machine here has either, so lint vets and
# compiles it for them, tests too (arena plan P2.5-arena-dev, D5).
STUDIO := ./cli ./dev/... ./examples/... ./framework/... ./sdk/go/...

lint: ## vacuum on the contract's specs (every warning fails), golangci-lint; what studios run also vetted and compiled for Windows and macOS
	for spec in contract/openapi/agent.yaml contract/openapi/control.yaml launcher/api/launcher.yaml; do \
	  vacuum lint -r contract/openapi/vacuum.yaml --fail-severity warn -d --no-banner --no-style "$$spec" || exit 1; done
	golangci-lint run ./...
	cd tools/site && golangci-lint run ./...
	@for os in windows darwin; do echo "studio code for $$os"; \
	  GOOS=$$os go vet $(STUDIO) && GOOS=$$os go build -o /dev/null ./cli || exit 1; \
	  for p in $$(go list $(STUDIO)); do GOOS=$$os go test -c -o /dev/null "$$p" || exit 1; done; done

test: ## Unit and conformance tests (MOD= for one component, sdk/web for the Web SDK's, sdk/unity for the Unity SDK's, with .NET and arena dev, tools/site for the docs site's, with Node); the conformance suite's tests use Docker
	@if [[ "$(MOD)" != sdk/web && "$(MOD)" != sdk/unity && "$(MOD)" != tools/site ]]; then go test -race -count=1 -timeout 25m $(PKGS); fi
	@if [[ -z "$(MOD)" || "$(MOD)" == tools/site ]]; then cd tools/site && go test -count=1 ./...; fi
	@if [[ -z "$(MOD)" || "$(MOD)" == sdk/web ]]; then cd sdk/web && npm ci --no-audit --no-fund --silent && npm test; fi
	@if [[ -z "$(MOD)" || "$(MOD)" == sdk/unity ]]; then mkdir -p bin && go build -o bin/arena ./cli && ARENA=$(CURDIR)/bin/arena dotnet test sdk/unity-tests/Tests --nologo -v quiet --logger "console;verbosity=minimal" $(if $(T),--filter "$(T)"); fi

DOCS_BASE ?= /
DOCS_ADDR ?= 127.0.0.1:8790

docs: ## Build the docs site into bin/docs, plain files for any host, from docs/, the contract and the CLI (arena plan P2.10 T28); DOCS_BASE=/docs/ for one that does not stand at its address's root
	cd tools/site && go run . -out $(CURDIR)/bin/docs -base $(DOCS_BASE)

docs-serve: ## Build the docs site and show it on this computer, at DOCS_ADDR (127.0.0.1:8790)
	cd tools/site && go run . -out $(CURDIR)/bin/docs -base $(DOCS_BASE) -serve $(DOCS_ADDR)

e2e: ## Nothing to do: flow tests live in arena
	@echo "e2e: flow tests live in arena (test/e2e)"

ui: ## The Web SDK and arena dev in real Chromium, and the Unity SDK's client beside it (arena plans P2.5 T05, P2.5-arena-dev T4, P2.5-game-parts T4, P2.5-unity U2, P2.10 T26): SKIPPED where Playwright's pinned Chromium is not installed
	@cd sdk/web && npm ci --no-audit --no-fund --silent && npm run -s build
	@mkdir -p bin && go build -o bin/web-sdk-browser ./sdk/web/browser && go build -o bin/arena ./cli
	@dotnet build sdk/unity-tests/Play -o bin/unity-play -v quiet --nologo
	@if ! node -e 'process.exit(require("fs").existsSync(require("./sdk/web/node_modules/playwright-core").chromium.executablePath()) ? 0 : 1)'; then \
	  echo "ui: SKIPPED: no Chromium (npx playwright-core install chromium, in sdk/web)"; \
	else SERVER=$(CURDIR)/bin/web-sdk-browser node sdk/web/browser/run.mjs && SERVER=$(CURDIR)/bin/web-sdk-browser node sdk/web/browser/voice.mjs && ARENA=$(CURDIR)/bin/arena node sdk/web/browser/dev.mjs && ARENA=$(CURDIR)/bin/arena node sdk/web/browser/planes.mjs && ARENA=$(CURDIR)/bin/arena node sdk/web/browser/template.mjs && ARENA=$(CURDIR)/bin/arena node sdk/web/browser/dev-voice.mjs && ARENA=$(CURDIR)/bin/arena node sdk/web/browser/dev-social.mjs && UNITY_PLAY=$(CURDIR)/bin/unity-play/Play.dll ARENA=$(CURDIR)/bin/arena node sdk/web/browser/unity.mjs; fi

ui-visual: ## Nothing to do: no UI in arena-oss
	@echo "ui-visual: no UI in arena-oss"

ui-a11y: docs ## The docs site in real Chromium: keyboard, phone, no JavaScript, no other host, and axe with AXE=<axe.min.js>; SHOTS=<folder> takes pictures (arena plan P2.10 T28): SKIPPED where Playwright's pinned Chromium is not installed
	@cd sdk/web && npm ci --no-audit --no-fund --silent
	@if ! node -e 'process.exit(require("fs").existsSync(require("./sdk/web/node_modules/playwright-core").chromium.executablePath()) ? 0 : 1)'; then \
	  echo "ui-a11y: SKIPPED: no Chromium (npx playwright-core install chromium, in sdk/web)"; \
	else node tools/site/browser/run.mjs; fi

build: ## Build the commands into bin/ (the CLI as bin/arena, the agent as bin/agent, the example games as bin/echo-game, bin/echo-client, bin/web-game and bin/web-game-client), the contract's TypeScript and C# clients, and the example server in C#
	go build -o bin/arena ./cli
	go build -o bin/agent ./agent/cmd/agent
	go build -o bin/ ./contract/testkit/cmd/... ./images/...
	go build -o bin/echo-game ./examples/echo-game
	go build -o bin/echo-client ./examples/echo-game/client
	go build -o bin/web-game ./examples/web-game
	go build -o bin/web-game-client ./examples/web-game/client
	cd contract/ts && npm ci --no-audit --no-fund --silent && npm run -s build
	cd sdk/web && npm ci --no-audit --no-fund --silent && npm run -s build
	dotnet build contract/csharp -c Release -v quiet
	dotnet build examples/dotnet-server -c Release -v quiet

PROBE_VERSION = $(shell tr -d '[:space:]' < images/probe/VERSION)

image-probe: ## Build the staging probe image locally as arena:probe-<version> (arena plan P1.1 T12); CI publishes it (D30)
	docker build -q --platform linux/amd64 --build-arg GO_VERSION=$(GO_VERSION) -f images/probe/Dockerfile -t arena:probe-$(PROBE_VERSION) .

MOCKAGENT_VERSION = $(shell tr -d '[:space:]' < images/mockagent/VERSION)

image-mockagent: ## Build the conformance suite's mock agent locally as arena:mockagent-<version> (P1.2 T02); CI publishes it (D11)
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) -f images/mockagent/Dockerfile -t arena:mockagent-$(MOCKAGENT_VERSION) .

AGENT_VERSION = $(shell tr -d '[:space:]' < images/agent/VERSION)

image-agent: ## Build the agent locally as arena:agent-<version> (P1.2 T03, T04); CI publishes it (T08)
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(AGENT_VERSION) -f images/agent/Dockerfile -t arena:agent-$(AGENT_VERSION) .

RUNTIME_GO_VERSION = $(shell tr -d '[:space:]' < images/runtime-go/VERSION)

image-runtime-go: ## Build the Go runtime locally as arena:runtime-go-<version>, for arena check (arena plan P2.8 T05, P2.10 T33); CI publishes it
	docker build -q --platform linux/amd64 --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(RUNTIME_GO_VERSION) -f images/runtime-go/Dockerfile -t arena:runtime-go-$(RUNTIME_GO_VERSION) .

RUNTIME_VERSION = $(shell tr -d '[:space:]' < images/runtime/VERSION)

image-runtime: ## Build the fleet's runtime, for Go and native servers, locally as arena:runtime-<version> (arena plan P2.8 container lending T10); CI publishes it
	docker build -q --platform linux/amd64 --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(RUNTIME_VERSION) -f images/runtime/Dockerfile -t arena:runtime-$(RUNTIME_VERSION) .

SAMPLE_VERSION = $(shell tr -d '[:space:]' < images/sample/VERSION)

image-sample: ## Build the sample game and its test client locally as arena:sample-<version> and arena:sample-client-<version> (P1.2 T08); CI publishes them
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target game -f images/sample/Dockerfile -t arena:sample-$(SAMPLE_VERSION) .
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target client -f images/sample/Dockerfile -t arena:sample-client-$(SAMPLE_VERSION) .

WEBGAME_VERSION = $(shell tr -d '[:space:]' < images/webgame/VERSION)

image-webgame: ## Build the sample web game and its test client locally as arena:webgame-<version> and arena:webgame-client-<version> (arena plan P2.G T14); CI publishes them
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target game -f images/webgame/Dockerfile -t arena:webgame-$(WEBGAME_VERSION) .
	docker build -q --build-arg GO_VERSION=$(GO_VERSION) --target client -f images/webgame/Dockerfile -t arena:webgame-client-$(WEBGAME_VERSION) .

check: check-reset doctor gen-check lint test build ## The gate before every push (arena plan P1.0 D24): doctor, gen-check, lint, test, build; lists skipped steps (D27)
	@if [ -s $(SKIPPED) ]; then n=$$(wc -l < $(SKIPPED)); echo "check: $$n step(s) tested nothing:"; sed 's/^/  /' $(SKIPPED); fi
	@echo "check: passed; the branch may be pushed"

check-reset:
	@rm -f $(SKIPPED)
