// Package xray manages proxy accounts over Xray's local HandlerService.
package xray

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zeebo/xxh3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"marzgo/internal/discovery"
	"marzgo/internal/reconcile"
	"marzgo/internal/snapshot"
	"marzgo/internal/xray/wire"
	"marzgo/internal/xray/wire/shadowsocks"
	"marzgo/internal/xray/wire/trojan"
	"marzgo/internal/xray/wire/vmess"
)

const alterInbound = "/xray.app.proxyman.command.HandlerService/AlterInbound"

type Client struct {
	conn      *grpc.ClientConn
	algorithm string
	profiles  map[string]discovery.AccountProfile
}

// New opens one reusable connection to the local Xray management API.
func New(address, algorithm string, profiles map[string]discovery.AccountProfile) (*Client, error) {
	if address == "" {
		return nil, errors.New("empty Xray API address")
	}
	if algorithm != "plain" && algorithm != "xxh128" {
		return nil, fmt.Errorf("unknown auth generation algorithm %q", algorithm)
	}
	if err := validateProfiles(profiles); err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDisableRetry())
	if err != nil {
		return nil, err
	}
	return &Client{conn: conn, algorithm: algorithm, profiles: maps.Clone(profiles)}, nil
}

func validateProfiles(profiles map[string]discovery.AccountProfile) error {
	for tag, profile := range profiles {
		switch profile.Protocol {
		case "vless", "vmess", "trojan", "shadowsocks":
		default:
			return fmt.Errorf("unknown Xray protocol %q for %q", profile.Protocol, tag)
		}
		if profile.Flow != "" && (profile.Protocol != "vless" || profile.Flow != "xtls-rprx-vision") {
			return fmt.Errorf("unsupported %s flow %q for %q", profile.Protocol, profile.Flow, tag)
		}
	}
	return nil
}

func (c *Client) Close() error { return c.conn.Close() }

// UUID returns the same VMess or VLESS account ID as the Python node for a panel key.
func UUID(key, algorithm string) (string, error) {
	switch algorithm {
	case "xxh128":
		return uuid.UUID(xxh3.HashString128(key).Bytes()).String(), nil
	case "plain":
		key = strings.ReplaceAll(strings.ReplaceAll(key, "urn:", ""), "uuid:", "")
		key = strings.ReplaceAll(strings.Trim(key, "{}"), "-", "")
		if len(key) == 32 {
			if id, err := uuid.Parse(key); err == nil {
				return id.String(), nil
			}
		}
		// uuid.UUID also accepts 32-character strings that Python int(s, 16)
		// can parse, including decimal Unicode digits, prefixes and underscores.
		if utf8.RuneCountInString(key) == 32 {
			digits := strings.Map(asciiDigit, strings.TrimPrefix(strings.TrimSpace(key), "+"))
			if !strings.HasPrefix(digits, "0x") && !strings.HasPrefix(digits, "0X") {
				if strings.HasPrefix(digits, "_") {
					return "", errors.New("invalid plain UUID")
				}
				digits = "0x" + digits
			}
			if n, ok := new(big.Int).SetString(digits, 0); ok {
				var id uuid.UUID
				n.FillBytes(id[:])
				return id.String(), nil
			}
		}
		return "", errors.New("invalid plain UUID")
	default:
		return "", fmt.Errorf("unknown auth generation algorithm %q", algorithm)
	}
}

// Unicode decimal digits occur in contiguous sets of ten, in numeric order.
func asciiDigit(r rune) rune {
	if r <= unicode.MaxASCII || !unicode.IsDigit(r) {
		return r
	}
	first := r
	for unicode.IsDigit(first - 1) {
		first--
	}
	return '0' + (r-first)%10
}

func emailOf(user snapshot.Target) string {
	return strconv.FormatUint(uint64(user.ID), 10) + "." + user.Username
}

func accountFor(profile discovery.AccountProfile, key, algorithm string) (*wire.TypedMessage, error) {
	switch profile.Protocol {
	case "vless", "vmess":
		id, err := UUID(key, algorithm)
		if err != nil {
			return nil, err
		}
		if profile.Protocol == "vmess" {
			return pack(&vmess.Account{Id: id})
		}
		return pack(&wire.Account{Id: id, Flow: profile.Flow})
	case "trojan", "shadowsocks":
		password := key
		if algorithm == "xxh128" {
			digest := xxh3.HashString128(key).Bytes()
			password = hex.EncodeToString(digest[:])
		}
		if profile.Protocol == "trojan" {
			return pack(&trojan.Account{Password: password})
		}
		// The Python node uses ShadowsocksAccount's default for every user.
		return pack(&shadowsocks.Account{Password: password, CipherType: shadowsocks.CipherType_CHACHA20_POLY1305})
	default:
		return nil, fmt.Errorf("unsupported Xray protocol %q", profile.Protocol)
	}
}

func (c *Client) Add(ctx context.Context, user snapshot.Target, tag string) error {
	profile, ok := c.profiles[tag]
	if !ok {
		return fmt.Errorf("unknown Xray tag %q", tag)
	}
	account, err := accountFor(profile, user.Key, c.algorithm)
	if err != nil {
		return err
	}
	email := emailOf(user)
	return c.alter(ctx, tag, email, &wire.AddUserOperation{User: &wire.User{Email: email, Account: account}})
}

func (c *Client) Remove(ctx context.Context, user snapshot.Target, tag string) error {
	if _, ok := c.profiles[tag]; !ok {
		return fmt.Errorf("unknown Xray tag %q", tag)
	}
	email := emailOf(user)
	return c.alter(ctx, tag, email, &wire.RemoveUserOperation{Email: email})
}

func pack(msg proto.Message) (*wire.TypedMessage, error) {
	data, err := proto.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return &wire.TypedMessage{Type: string(msg.ProtoReflect().Descriptor().FullName()), Value: data}, nil
}

func (c *Client) alter(ctx context.Context, tag, email string, op proto.Message) error {
	operation, err := pack(op)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req := &wire.AlterInboundRequest{Tag: tag, Operation: operation}
	return classify(c.conn.Invoke(ctx, alterInbound, req, &wire.AlterInboundResponse{}), email)
}

func classify(err error, email string) error {
	if err == nil {
		return nil
	}
	s := status.Convert(err)
	switch s.Code() {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
		return errors.Join(reconcile.ErrUncertain, err)
	}
	// Xray wraps membership errors in package/context prefixes. Compare the
	// entire User clause before confirming an operation on this account.
	_, detail, found := strings.Cut(s.Message(), "User ")
	if found {
		switch detail {
		case email + " already exists.":
			return errors.Join(reconcile.ErrExists, err)
		case email + " not found.":
			return errors.Join(reconcile.ErrNotFound, err)
		}
	}
	return err
}
