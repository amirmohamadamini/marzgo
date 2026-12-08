// Package panelpb contains the generated Marzneshin panel protocol bindings.
//
// The descriptor keeps the canonical marznode/service/service.proto name, so
// generate from api/proto as the include root.
//
//go:generate protoc -I../../../api/proto --go_out=../../.. --go_opt=module=marzgo --go_opt=Mmarznode/service/service.proto=marzgo/internal/gen/panelpb --go-grpc_out=../../.. --go-grpc_opt=module=marzgo --go-grpc_opt=Mmarznode/service/service.proto=marzgo/internal/gen/panelpb ../../../api/proto/marznode/service/service.proto
package panelpb
