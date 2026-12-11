JAVAC ?= javac
JAR ?= jar
GO ?= go

WORKER_SRCS := $(shell find worker/src/main -name '*.java' | sort)
WORKER_JAR := cli/worker/ja-worker.jar
JA_BIN := cli/ja

.PHONY: all build worker test install bench clean

all: build

worker: $(WORKER_JAR)

$(WORKER_JAR): $(WORKER_SRCS)
	@rm -rf worker/.build
	@mkdir -p worker/.build/classes $(dir $(WORKER_JAR))
	$(JAVAC) --release 17 -encoding UTF-8 -parameters -d worker/.build/classes $(WORKER_SRCS)
	$(JAR) cf $(WORKER_JAR) -C worker/.build/classes .
	@rm -rf worker/.build

build: $(WORKER_JAR)
	$(GO) build -C cli -o ja .

test: build
	$(GO) vet -C cli ./...
	$(GO) test -C cli -race ./...
	./$(JA_BIN) lint worker
	./$(JA_BIN) test worker

install: build
	mkdir -p $(HOME)/.local/bin
	ln -sf $(CURDIR)/$(JA_BIN) $(HOME)/.local/bin/ja

bench: build
	./$(JA_BIN) run bench

clean:
	rm -rf worker/.build $(JA_BIN)
