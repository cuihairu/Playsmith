package sdk

import (
	"context"
	"errors"
	"testing"
)

// A zero GatewayClient models a closed client: the guards must reject every
// call instead of panicking on the nil network.
func TestClosedGatewayClientRejectsCalls(t *testing.T) {
	c := &GatewayClient{}
	if _, _, err := c.Submit("cc", "Mint", "a"); !errors.Is(err, errClosed) {
		t.Fatalf("Submit on closed client = %v, want errClosed", err)
	}
	if _, _, err := c.SubmitWithTransient("cc", "Mint", nil, "a"); !errors.Is(err, errClosed) {
		t.Fatalf("SubmitWithTransient on closed client = %v, want errClosed", err)
	}
	if _, err := c.Evaluate("cc", "URI", "t"); !errors.Is(err, errClosed) {
		t.Fatalf("Evaluate on closed client = %v, want errClosed", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close on closed client = %v, want nil", err)
	}
}

// The channel name is the one field GetNetwork cannot validate: catch it at
// construction instead of on the first submit.
func TestNewGatewayClientRequiresChannelName(t *testing.T) {
	if _, err := NewGatewayClient(context.Background(), Config{}); err == nil {
		t.Fatal("empty channel name was accepted")
	}
}
