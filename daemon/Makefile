.PHONY: target host test clean

BINARY := mgu-localsend

target:
	mkdir -p build/target
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o build/target/$(BINARY) .

host:
	mkdir -p build/host
	go build -o build/host/$(BINARY) .

test:
	go test -v -race ./...

clean:
	rm -rf build
