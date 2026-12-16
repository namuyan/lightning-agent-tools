// Package nodegrpc connects directly to lnd over gRPC with a TLS
// certificate and a macaroon file. It is used by serve (--live=grpc, with
// readonly.macaroon), collect (readonly.macaroon) and execute (a restricted
// macaroon baked for UpdateChannelPolicy).
package nodegrpc

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Config describes how to reach lnd.
type Config struct {
	Host         string // host:port, default localhost:10009
	TLSCertPath  string
	MacaroonPath string
	Timeout      time.Duration
}

// FromEnv fills unset fields from LND_GRPC_HOST, LND_TLS_CERT and
// LND_MACAROON.
func (c *Config) FromEnv() {
	if c.Host == "" {
		c.Host = os.Getenv("LND_GRPC_HOST")
	}
	if c.Host == "" {
		c.Host = "localhost:10009"
	}
	if c.TLSCertPath == "" {
		c.TLSCertPath = os.Getenv("LND_TLS_CERT")
	}
	if c.MacaroonPath == "" {
		c.MacaroonPath = os.Getenv("LND_MACAROON")
	}
	if c.Timeout == 0 {
		c.Timeout = 15 * time.Second
	}
}

type macaroonCred struct{ hex string }

func (m macaroonCred) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{"macaroon": m.hex}, nil
}

func (m macaroonCred) RequireTransportSecurity() bool { return true }

// Dial opens a gRPC connection to lnd. The macaroon file is read once and
// never logged.
func Dial(cfg Config) (*grpc.ClientConn, error) {
	cfg.FromEnv()
	if cfg.TLSCertPath == "" || cfg.MacaroonPath == "" {
		return nil, fmt.Errorf("lnd gRPC needs a TLS cert and a macaroon (--lnd-tlscert / --lnd-macaroon or LND_TLS_CERT / LND_MACAROON)")
	}
	if strings.Contains(cfg.MacaroonPath, "admin.macaroon") {
		return nil, fmt.Errorf("refusing to use admin.macaroon: bake a restricted macaroon (see docs/lnops.md)")
	}
	creds, err := credentials.NewClientTLSFromFile(cfg.TLSCertPath, "")
	if err != nil {
		return nil, fmt.Errorf("load TLS cert: %w", err)
	}
	mac, err := os.ReadFile(cfg.MacaroonPath)
	if err != nil {
		return nil, fmt.Errorf("read macaroon: %w", err)
	}
	return grpc.Dial(cfg.Host,
		grpc.WithTransportCredentials(creds),
		grpc.WithPerRPCCredentials(macaroonCred{hex: hex.EncodeToString(mac)}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(200*1024*1024)),
	)
}
