# Security policy

Marzgo runs on proxy nodes and holds panel certificates and user credentials, so please report security problems privately.

## Reporting a vulnerability

Do not open a public issue. Use GitHub's private reporting instead: open the [Security tab](https://github.com/amirmohamadamini/marzgo/security) and choose **Report a vulnerability**.

Please include:

- the Marzgo version or image tag, and the Xray version,
- what an attacker can do and what access they need (network access to the panel port, a panel certificate, a local account on the node),
- steps or a proof of concept to reproduce it.

You should get a first answer within a week. Fixes are released as a new image tag and noted in the release notes.

## Supported versions

Only the latest release receives security fixes.

## Scope

In scope: the Marzgo node, its panel gRPC listener, its handling of the Xray management socket, certificates and the Docker image built from this repository.

Out of scope: vulnerabilities in Xray itself (report them to [XTLS/Xray-core](https://github.com/XTLS/Xray-core)) and in the Marzneshin panel.
