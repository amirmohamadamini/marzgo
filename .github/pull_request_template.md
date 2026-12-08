## What and why

<!-- What does this change, and why is it needed? Link the issue if there is one. -->

## Panel compatibility

<!-- Does this change anything the Marzneshin panel sees (RPCs, inbound tags, discovery JSON, error messages)? If yes, say how you checked it still works. -->

## Checklist

- [ ] `go vet ./...` passes
- [ ] `go test -race ./...` passes
- [ ] Live tests run with `XRAY_BIN` set, if this touches Xray, the panel transport or user sync
- [ ] Operator-facing changes are documented in README.md or OPERATIONS.md
- [ ] GO-REWRITE.md is updated if compatibility evidence changed
- [ ] No real user data, keys or credentials in fixtures
