package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	sdkjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/feed"
)

const (
	channelCapability = "claude/channel"
	channelMethod     = "notifications/claude/channel"
	channelBuffer     = 16
)

type channelInbox struct {
	text     chan string
	invalid  atomic.Uint64
	overflow atomic.Uint64
}

func advertisesChannel(caps *sdkmcp.ServerCapabilities) bool {
	if caps == nil {
		return false
	}
	_, ok := caps.Experimental[channelCapability]
	return ok
}

func (c *serverConnection) Read(ctx context.Context) (sdkjsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		req, ok := msg.(*sdkjsonrpc.Request)
		if err != nil || c.channel == nil || !ok || req.ID.IsValid() || req.Method != channelMethod {
			return msg, err
		}
		// Unknown methods are rejected before the SDK calls receiving middleware.
		var params struct{ Content string }
		if json.Unmarshal(req.Params, &params) != nil || params.Content == "" || len(params.Content) > feed.MaxLineBytes {
			c.channel.invalid.Add(1)
			continue
		}
		// A slow feed must not block MCP replies on the same connection.
		select {
		case c.channel.text <- params.Content:
		default:
			c.channel.overflow.Add(1)
		}
	}
}

// ChannelFeed drains text notifications from the named server's current generation.
func ChannelFeed(g *Group, server string) core.FeedRunner {
	return generationFeed(g, server, func(ctx context.Context, io core.FeedIO, snap serverSnapshot) error {
		if snap.gen.channel == nil {
			return &core.FeedFault{Code: core.FeedFaultServer, Message: fmt.Sprintf("the mcp server %q has no channel feed enabled", server)}
		}
		if !advertisesChannel(snap.gen.result.Capabilities) {
			return &core.FeedFault{Code: core.FeedFaultServer, Message: fmt.Sprintf("the mcp server %q does not advertise %q", server, channelCapability)}
		}
		inbox := snap.gen.channel
		reportDrops := func() {
			invalid, overflow := inbox.invalid.Swap(0), inbox.overflow.Swap(0)
			if invalid != 0 || overflow != 0 {
				io.Log.Warn("discarded channel notifications", "server", server, "invalid", invalid, "overflow", overflow)
			}
		}
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		defer reportDrops()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				reportDrops()
			case text := <-inbox.text:
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := io.Emit(server, text, nil, nil); err != nil {
					return err
				}
			}
		}
	})
}
