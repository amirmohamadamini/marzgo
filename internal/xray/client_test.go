package xray

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"marzgo/internal/discovery"
	"marzgo/internal/reconcile"
)

func TestUUID(t *testing.T) {
	// Golden values from uuid.UUID(bytes=xxhash.xxh128(key.encode()).digest())
	// and uuid.UUID(key) in marznode/utils/key_gen.py.
	for _, tc := range []struct{ mode, key, want string }{
		{"xxh128", "", "99aa06d3-0147-98d8-6001-c324468d497f"},
		{"xxh128", "seed", "ad2a2f84-aeac-24e6-495b-7d56acb64e72"},
		{"xxh128", "سلام", "4df472c8-0cfb-5932-9497-be1a6ec58fe3"},
		{"xxh128", strings.Repeat("z", 256), "17e97c43-967d-3536-2c6a-a7f4e9502333"},
		{"plain", "urn:uuid:{AD2A2F84-AEAC-24E6-495B-7D56ACB64E72}", "ad2a2f84-aeac-24e6-495b-7d56acb64e72"},
		{"plain", strings.Repeat("۰", 31) + "۱", "00000000-0000-0000-0000-000000000001"},
		{"plain", "0x_" + strings.Repeat("A", 29), "000aaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"},
		{"plain", "bad", ""},
		{"plain", "_" + strings.Repeat("0", 31), ""},
		{"plain", strings.Repeat("1", 30) + "__", ""},
		{"plain", strings.Repeat("f", 31) + "?", ""},
	} {
		got, err := UUID(tc.key, tc.mode)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("UUID(%q, %q) = %q, %v; want %q", tc.key, tc.mode, got, err, tc.want)
		}
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		msg  string
		want error
	}{
		{codes.Unknown, "proxy/vless: User 7.demo already exists.", reconcile.ErrExists},
		{codes.Unknown, "proxy/vless: User 7.demo not found.", reconcile.ErrNotFound},
		{codes.Unknown, "proxy/vless: User 7.other User 7.demo not found.", nil},
		{codes.Unknown, "handler not found: vpn", nil},
		{codes.Unavailable, "proxy/vless: User 7.demo not found.", reconcile.ErrUncertain},
		{codes.Canceled, "canceled", reconcile.ErrUncertain},
		{codes.DeadlineExceeded, "timeout", reconcile.ErrUncertain},
	} {
		rpcErr := status.Error(tc.code, tc.msg)
		err := classify(rpcErr, "7.demo")
		if !errors.Is(err, rpcErr) || (tc.want != nil && !errors.Is(err, tc.want)) || (tc.want == nil && err != rpcErr) {
			t.Errorf("classify(%v, %q) = %v; want %v", tc.code, tc.msg, err, tc.want)
		}
	}
}

func TestPythonAccountMessages(t *testing.T) {
	// These protobuf payloads were emitted by the Python node's four account
	// classes. Keep the UUID and password vectors legible in their wire form.
	const plainID = "urn:uuid:{AD2A2F84-AEAC-24E6-495B-7D56ACB64E72}"
	const id = "\x0a\x24ad2a2f84-aeac-24e6-495b-7d56acb64e72"
	const hashID = "\x0a\x244df472c8-0cfb-5932-9497-be1a6ec58fe3"
	const hashPassword = "\x0a\x204df472c80cfb59329497be1a6ec58fe3"
	const vision = "\x12\x10xtls-rprx-vision"
	const chacha = "\x10\x07"
	for _, tc := range []struct{ protocol, algorithm, key, flow, payload string }{
		{"vless", "plain", plainID, "xtls-rprx-vision", id + vision},
		{"vmess", "plain", plainID, "", id},
		{"trojan", "plain", "سلام", "", "\x0a\x08سلام"},
		{"shadowsocks", "plain", "سلام", "", "\x0a\x08سلام" + chacha},
		{"vless", "xxh128", "سلام", "xtls-rprx-vision", hashID + vision},
		{"vmess", "xxh128", "سلام", "", hashID},
		{"trojan", "xxh128", "سلام", "", hashPassword},
		{"shadowsocks", "xxh128", "سلام", "", hashPassword + chacha},
	} {
		t.Run(tc.protocol+"/"+tc.algorithm, func(t *testing.T) {
			got, err := accountFor(discovery.AccountProfile{Protocol: tc.protocol, Flow: tc.flow}, tc.key, tc.algorithm)
			if err != nil || got.GetType() != "xray.proxy."+tc.protocol+".Account" || string(got.GetValue()) != tc.payload {
				t.Fatalf("account = %v, %v; want Python account payload %x", got, err, tc.payload)
			}
		})
	}
}
