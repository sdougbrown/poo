package wire

import (
	"context"
	"io"
	"testing"

	"github.com/sdougbrown/poo/core"
)

func TestTransportFailureCancelsResolverBeforeReturningBytes(t *testing.T) {
	var srv *server
	srv = newServer(Options{ResolveAttachments: func(ctx context.Context, _ string, _ []string) ([][]byte, error) {
		srv.fail(io.ErrClosedPipe)
		if ctx.Err() != context.Canceled {
			t.Error("lookup still active after a failed write")
		}
		return [][]byte{[]byte("GIF89a")}, nil
	}})
	images := make([]core.Attachment, 1)
	if err := srv.resolveAttachments(&core.Session{}, []string{"photo"}, images); err == nil {
		t.Fatal("accepted bytes returned after a failed write")
	}
}
