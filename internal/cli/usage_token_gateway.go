package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/yetone/magpie/internal/tokengateway"
)

const reportTokenGatewayUsage = "usage: magpie usage report-token-gateway"

func usageTokenGatewayTo(in io.Reader, out io.Writer, args []string) error {
	if len(args) != 0 {
		return errors.New(reportTokenGatewayUsage)
	}
	observation, err := tokengateway.DecodeObservation(in)
	if err != nil {
		return fmt.Errorf("%s: %w", reportTokenGatewayUsage, err)
	}
	cfg, ok, err := tokengateway.LoadFromEnv()
	if err != nil {
		return err
	}
	if !ok || cfg.Mode != "external" {
		return errors.New("tokengateway: report-token-gateway requires external mode")
	}
	externalCfg, err := cfg.External()
	if err != nil {
		return err
	}
	client, closeFn, err := tokengateway.DialExternal(context.Background(), externalCfg)
	if err != nil {
		return err
	}
	defer closeFn()
	reporter, ok := client.(tokengateway.Reporter)
	if !ok {
		return errors.New("tokengateway: external client has no reporter")
	}
	ack, err := (tokengateway.Observer{Reporter: reporter}).ReportObservation(context.Background(), observation)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(ack)
}
