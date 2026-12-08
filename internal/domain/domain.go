// Package domain holds the node's core types. It is the bottom layer: it
// imports no gRPC, protobuf, Xray or other Marzgo package, so every other
// layer can depend on it.
package domain

import "fmt"

// User is the identity and ordered inbound tags of a decoded panel UserData
// entry: the state the node should converge Xray to for one user.
type User struct {
	ID       uint32
	Username string
	Key      string
	Tags     []string
}

// UnknownTagsError lists all unregistered tags in sorted order.
type UnknownTagsError []string

func (e UnknownTagsError) Error() string {
	return fmt.Sprintf("unknown inbound tags: %q", []string(e))
}

// AccountProfile describes the account Xray expects for a managed tag.
type AccountProfile struct {
	Protocol string
	Flow     string
}
