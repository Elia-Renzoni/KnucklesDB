BIN     := bin/knuckles
HOST    := 127.0.0.1
PORT    := 5050
NODES   := 3
NODE    ?= 5050
EVERY   ?= 1
RUN_DIR := .cluster

# base64 of a value: the server reads key and value as []byte
b64 = $(shell printf %s '$(1)' | base64 | tr -d '\n')

.PHONY: build run cluster stop set set-loop get get-all test test-short test-race e2e clean

# build the server binary
build:
	go build -o $(BIN) ./server

# one node in the foreground: the seed by default, `make run PORT=5051` adds a node to it
run: build
	mkdir -p $(RUN_DIR)/n$(PORT)
	cp server/join.yaml $(RUN_DIR)/n$(PORT)/
	cd $(RUN_DIR)/n$(PORT) && $(CURDIR)/$(BIN) -h $(HOST) -p $(PORT)

# NODES nodes in the background (5050, 5051, ...), each in its own folder with its own log and wal.txt
cluster: build stop
	@mkdir -p $(RUN_DIR)
	@for i in $$(seq 0 $$(($(NODES)-1))); do \
		p=$$((5050+i)); d=$(RUN_DIR)/n$$p; \
		mkdir -p $$d; cp server/join.yaml $$d/; \
		(cd $$d; nohup $(CURDIR)/$(BIN) -h $(HOST) -p $$p > node.log 2>&1 & echo $$! >> $(CURDIR)/$(RUN_DIR)/pids); \
		echo "started $(HOST):$$p  (log: $$d/node.log)"; \
		sleep 1; \
	done

# stop the nodes started by `make cluster`
stop:
	@if [ -f $(RUN_DIR)/pids ]; then kill $$(cat $(RUN_DIR)/pids) 2>/dev/null; rm -f $(RUN_DIR)/pids; echo "cluster stopped"; fi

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

# stop the cluster and remove the binary, logs and WAL files
clean: stop
	rm -rf bin $(RUN_DIR)
