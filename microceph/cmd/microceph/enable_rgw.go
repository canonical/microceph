package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/canonical/microcluster/v3/microcluster"
	"github.com/spf13/cobra"

	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/ceph"
	"github.com/canonical/microceph/microceph/client"
)

type cmdEnableRGW struct {
	common             *CmdControl
	wait               bool
	flagBindAddress    string
	bindAddressSet     bool
	flagPort           int
	flagSSLPort        int
	flagSSLCertificate string
	flagSSLPrivateKey  string
	flagTarget         string
}

func (c *cmdEnableRGW) Command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rgw [--bind-address <ip-address>] [--port <port>] [--ssl-port <port>] [--ssl-certificate <certificate material>] [--ssl-private-key <private key material>] [--target <server>] [--wait <bool>]",
		Short: "Enable the RGW service on the --target server (default: this server)",
		RunE:  c.Run,
	}
	cmd.PersistentFlags().StringVar(&c.flagBindAddress, "bind-address", "", "IP address the RGW service listens on (default: all addresses)")
	// The flagPort has a default value of 0 for the case where both the SSL certificate and private key are provided.
	cmd.PersistentFlags().IntVar(&c.flagPort, "port", 0, "Service non-SSL port (default: 80 if no SSL certificate and/or private key are provided)")
	cmd.PersistentFlags().IntVar(&c.flagSSLPort, "ssl-port", 443, "Service SSL port (default: 443)")
	cmd.PersistentFlags().StringVar(&c.flagSSLCertificate, "ssl-certificate", "", "base64 encoded SSL certificate")
	cmd.PersistentFlags().StringVar(&c.flagSSLPrivateKey, "ssl-private-key", "", "base64 encoded SSL private key")
	cmd.PersistentFlags().StringVar(&c.flagTarget, "target", "", "Server hostname (default: this server)")
	cmd.Flags().BoolVar(&c.wait, "wait", true, "Wait for rgw service to be up.")
	return cmd
}

// validateBindAddress rejects --bind-address with an empty value. Running
// with an unset variable, as in --bind-address "$RGW_IP", would otherwise move
// a bound gateway back to every address; leaving the flag out still does that.
func (c *cmdEnableRGW) validateBindAddress() error {
	if c.bindAddressSet && c.flagBindAddress == "" {
		return errors.New("--bind-address cannot be empty; omit the flag to listen on every address")
	}
	return nil
}

// Run handles the enable rgw command.
func (c *cmdEnableRGW) Run(cmd *cobra.Command, args []string) error {
	c.bindAddressSet = cmd.Flags().Changed("bind-address")
	err := c.validateBindAddress()
	if err != nil {
		return err
	}

	m, err := microcluster.App(microcluster.Args{StateDir: c.common.FlagStateDir})
	if err != nil {
		return err
	}

	cli, err := m.LocalClient()
	if err != nil {
		return err
	}

	if c.bindAddressSet {
		// An older target would ignore the address and listen everywhere.
		err = client.CheckRGWBindAddressSupport(context.Background(), cli, c.flagTarget)
		if err != nil {
			return err
		}
	}

	jsp, err := json.Marshal(ceph.RgwServicePlacement{BindAddress: c.flagBindAddress, Port: c.flagPort, SSLPort: c.flagSSLPort, SSLCertificate: c.flagSSLCertificate, SSLPrivateKey: c.flagSSLPrivateKey})
	if err != nil {
		return err
	}

	req := &types.EnableService{
		Name:    "rgw",
		Wait:    c.wait,
		Payload: string(jsp[:]),
	}

	err = client.SendServicePlacementReq(context.Background(), cli, req, c.flagTarget)
	if err != nil {
		return err
	}

	return nil
}
