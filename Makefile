.PHONY: build install test vet fmt clean

build:
	CGO_ENABLED=0 go build -ldflags="-s -w" -o rmc .

install: build
	install -m 0755 rmc $(HOME)/.local/bin/rmc

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l .

clean:
	rm -f rmc
