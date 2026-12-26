BIN     := bin/knuckles
HOST    := 127.0.0.1
PORT    := 5050
NODES   := 3
NODE    ?= 5050
EVERY   ?= 1
IMAGE   := localhost/knucklesdb:latest
COMPOSE := podman-compose -f podman-compose.yml
# number of services defined in podman-compose.yml
MAX_NODES := 5
SERVICES = $(shell seq -f 'knuckles-%.0f' 5050 $$((5049+$(NODES))))

# base64 of a value: the server reads key and value as []byte
b64 = $(shell printf %s '$(1)' | base64 | tr -d '\n')

.PHONY: build image run cluster check-nodes stop logs status monitor set set-loop get get-all test test-short test-race e2e clean

# build the server binary on the host (not needed by run and cluster)
build:
	go build -o $(BIN) ./server

# build the container image
image:
	$(COMPOSE) build knuckles-5050

# one node in a container, in the foreground: the seed by default, `make run PORT=5051` adds a node to it
run: image
	podman run --rm --name knuckles-$(PORT) --network host \
		-v knuckles-wal-$(PORT):/data $(IMAGE) -h $(HOST) -p $(PORT)

# NODES nodes in the background (5050, 5051, ...), each in its own container with its own WAL volume
cluster: check-nodes image stop
	$(COMPOSE) up -d $(SERVICES)

check-nodes:
	@if ! [ "$(NODES)" -ge 1 ] 2>/dev/null || [ "$(NODES)" -gt $(MAX_NODES) ]; then \
		echo "NODES must be from 1 to $(MAX_NODES): to have more, add services to podman-compose.yml"; exit 1; \
	fi

# stop the nodes started by `make cluster`; the WAL volumes are kept
# (podman-compose complains about the services that were not started: hide only that)
stop:
	@$(COMPOSE) down 2>&1 | grep -v 'no such \(container\|pod\)' || true

# follow the log of NODE (Ctrl+C to stop)
logs:
	podman logs -f knuckles-$(NODE)

# state of every node, the crashed ones included
status:
	@podman ps -a --filter name='^knuckles-[0-9]+$$' --sort names --format 'table {{.Names}}\t{{.Status}}'

# live CPU, memory, disk and processes of the running nodes, every EVERY seconds (Ctrl+C to stop)
monitor:
	@nodes=$$(podman ps --filter name='^knuckles-[0-9]+$$' --sort names --format '{{.Names}}'); \
	if [ -z "$$nodes" ]; then echo "no running nodes: start them with make cluster or make run"; exit 1; fi; \
	podman stats --interval $(EVERY) \
		--format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}\t{{.BlockIO}}\t{{.PIDS}}' $$nodes

# write KEY=VALUE on NODE, once
set:
	@printf '{"type":"set","key":"%s","value":"%s"}' "$(call b64,$(KEY))" "$(call b64,$(VALUE))" \
		| curl -s --max-time 2 telnet://$(HOST):$(NODE); echo

# write KEY=VALUE on NODE every EVERY seconds, as the client does (Ctrl+C to stop)
set-loop:
	@echo "set $(KEY)=$(VALUE) on $(HOST):$(NODE) every $(EVERY)s (Ctrl+C to stop)"
	@while true; do \
		printf '{"type":"set","key":"%s","value":"%s"}' "$(call b64,$(KEY))" "$(call b64,$(VALUE))" \
			| curl -s --max-time 2 telnet://$(HOST):$(NODE) > /dev/null; \
		sleep $(EVERY); \
	done

# read KEY from NODE
get:
	@printf '{"type":"get","key":"%s"}' "$(call b64,$(KEY))" \
		| curl -s --max-time 2 telnet://$(HOST):$(NODE); echo

# read KEY from every node of the cluster: shows the replication
get-all:
	@for i in $$(seq 0 $$(($(NODES)-1))); do \
		p=$$((5050+i)); printf "%s:%s -> " $(HOST) $$p; \
		printf '{"type":"get","key":"%s"}' "$(call b64,$(KEY))" \
			| curl -s --max-time 2 telnet://$(HOST):$$p; echo; \
	done

test:
	go test ./...

# unit tests only, without the end-to-end cluster
test-short:
	go test -short ./...

test-race:
	go test -race ./...

# only the end-to-end cluster tests, with output
e2e:
	go test -v -run E2E ./e2e

# stop the cluster and remove the binary, the image and the WAL volumes
clean: stop
	-podman volume ls -q --filter name=knuckles-wal- | xargs -r podman volume rm
	-podman rmi --ignore $(IMAGE)
	rm -rf bin
