package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestEnableRGWValidateBindAddress verifies an explicitly empty --bind-address
// is refused, while an omitted flag keeps listening on every address.
func TestEnableRGWValidateBindAddress(t *testing.T) {
	tests := []struct {
		name    string
		set     bool
		value   string
		wantErr bool
	}{
		{name: "omitted", set: false, value: ""},
		{name: "address", set: true, value: "10.75.254.1"},
		{name: "empty", set: true, value: "", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := cmdEnableRGW{flagBindAddress: tc.value, bindAddressSet: tc.set}
			err := c.validateBindAddress()
			if tc.wantErr {
				assert.ErrorContains(t, err, "--bind-address cannot be empty")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestEnableRGWBindAddressFlagChanged verifies the command sees an explicitly
// empty --bind-address as set, so it is not mistaken for an omitted flag.
func TestEnableRGWBindAddressFlagChanged(t *testing.T) {
	c := &cmdEnableRGW{}
	cmd := c.Command()
	err := cmd.ParseFlags([]string{"--bind-address="})
	assert.NoError(t, err)
	assert.True(t, cmd.Flags().Changed("bind-address"))
	assert.Empty(t, c.flagBindAddress)
}
