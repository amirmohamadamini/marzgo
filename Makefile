.PHONY: proto

proto:
	go generate ./internal/panel ./internal/xray/wire
