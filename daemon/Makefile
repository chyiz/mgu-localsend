.PHONY: target host test clean

BINARY := mgu-localsend
VERSION := $(shell node -e "console.log(require('./component.json').version)" 2>/dev/null || python3 -c "import json; print(json.load(open('component.json'))['version'])" 2>/dev/null || echo dev)

target:
	mkdir -p build/target
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags headless -trimpath -ldflags="-s -w -X main.DaemonVersion=$(VERSION)" -o build/target/$(BINARY) .

host:
	mkdir -p build/host
	go build -tags headless -ldflags="-X main.DaemonVersion=$(VERSION)" -o build/host/$(BINARY) .

test:
	go test -tags headless -v -race ./...

clean:
	rm -rf build
