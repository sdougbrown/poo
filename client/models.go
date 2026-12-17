package client

import (
	"context"

	"github.com/sdougbrown/poo/wire/protocol"
)

// ModelsReady coalesces catalog changes until the caller reads the channel.
// The channel closes with the connection.
func (c *Conn) ModelsReady() <-chan struct{} {
	return c.models
}

// ReadModels lists models without probing. It consumes pending changes,
// leaving any change during the call queued for the next read.
func (c *Conn) ReadModels(ctx context.Context) (protocol.ModelsResult, error) {
	c.takeModelsWake()
	var result protocol.ModelsResult
	if err := c.call(ctx, protocol.MethodModelsList, protocol.ModelsParams{}, &result); err != nil {
		return protocol.ModelsResult{}, err
	}
	return result, nil
}

func (c *Conn) takeModelsWake() {
	select {
	case <-c.models:
	default:
	}
}

func (c *Conn) changedModels() {
	select {
	case c.models <- struct{}{}:
	default:
	}
}
