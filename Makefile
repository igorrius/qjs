.PHONY: wasm test lint

# Rebuild qjs.wasm from the QuickJS-NG submodule and qjswasm/ (needs cmake,
# make, curl; the WASI SDK and binaryen are fetched and checked by the script).
wasm:
	git submodule update --init
	scripts/build-wasm.sh

test:
	go test -race -count=1 ./...

lint:
	go vet ./...
	golangci-lint run
