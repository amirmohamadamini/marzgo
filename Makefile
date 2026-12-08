.PHONY: proto

proto:
	go generate ./internal/gen/panelpb ./internal/gen/xraypb
