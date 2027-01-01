.PHONY: clean build package test test-vm

all: build

RM		=	rm -rf
MKD		=	mkdir -p
TAR		=	tar
GO		=	go

NAME	=	instllr
BIN		=	./bin

GO_SRC	=	$(wildcard *.go) $(wildcard templates/*) go.mod go.sum

clean:
	$(RM) $(BIN)

build: $(BIN) $(BIN)/$(NAME)

package: build
	$(eval version := $(shell cat VERSION))
	$(TAR) cfJ $(NAME)-${version}.tar.xz $(BIN)/$(NAME) LICENSE README.md

$(BIN):
	$(MKD) $(BIN)

$(BIN)/$(NAME): $(GO_SRC)
	CGO_ENABLED=0 $(GO) build -o $(BIN)/$(NAME) .

test:
	$(GO) vet ./...
	$(GO) test ./...

# Opt-in, see test/vm/run.sh for requirements.
test-vm:
	./test/vm/run.sh
