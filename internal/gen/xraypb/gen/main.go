// Command gen rebuilds the checked-in Xray bindings from the canonical
// descriptor subset extracted from Xray v1.8.13. Run in internal/gen/xraypb.
package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"strings"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
)

func main() {
	if err := generate(); err != nil {
		log.Fatal(err)
	}
}

func generate() error {
	data, err := os.ReadFile("xray.prototxt")
	if err != nil {
		return err
	}
	var set descriptorpb.FileDescriptorSet
	if err := prototext.Unmarshal(data, &set); err != nil {
		return err
	}
	request := &pluginpb.CodeGeneratorRequest{ProtoFile: set.File, Parameter: proto.String("paths=source_relative")}
	destinations := make(map[string]string)
	for _, file := range set.File {
		request.FileToGenerate = append(request.FileToGenerate, file.GetName())
		source := strings.TrimSuffix(file.GetName(), ".proto") + ".pb.go"
		name := path.Base(source)
		if file.GetPackage() == "xray.app.stats.command" {
			name = "stats.pb.go"
		}
		dir := strings.TrimPrefix(file.GetOptions().GetGoPackage(), "marzgo/internal/gen/xraypb")
		destinations[source] = path.Join(strings.TrimPrefix(dir, "/"), name)
	}
	input, err := proto.Marshal(request)
	if err != nil {
		return err
	}
	cmd := exec.Command("go", "run", "-mod=readonly", "google.golang.org/protobuf/cmd/protoc-gen-go")
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return err
	}
	var response pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(output, &response); err != nil {
		return err
	}
	if response.Error != nil {
		return fmt.Errorf("protoc-gen-go: %s", response.GetError())
	}
	for _, file := range response.File {
		dest, ok := destinations[file.GetName()]
		if !ok {
			return fmt.Errorf("unexpected generated file %q", file.GetName())
		}
		if err := os.WriteFile(dest, []byte(file.GetContent()), 0644); err != nil {
			return err
		}
		delete(destinations, file.GetName())
	}
	if len(destinations) != 0 {
		return fmt.Errorf("missing generated files: %v", destinations)
	}
	return nil
}
