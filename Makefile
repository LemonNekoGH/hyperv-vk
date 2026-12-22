BIN_DIR := bin

.PHONY: test vet build-windows clean

test:
	go test -race -v ./...

vet:
	go vet ./...

build-windows:
	@mkdir -p $(BIN_DIR)
	GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o $(BIN_DIR)/hyperv-vk.exe ./cmd/hyperv-vk
	GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o $(BIN_DIR)/rc-vm-exec.exe ./cmd/rc-vm-exec

clean:
	rm -rf $(BIN_DIR)
