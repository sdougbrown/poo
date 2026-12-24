// Package ollamacloud holds what is particular to the Ollama Cloud provider
// beyond the wire APIs it shares with other endpoints.
package ollamacloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sdougbrown/poo/core"
)

// balanceTimeout bounds the balance lookup, so a slow endpoint cannot hold
// up the failure it describes.
const balanceTimeout = 5 * time.Second

// maxBalance bounds how much of a balance is read.
const maxBalance = 1 << 16

// Transport wraps next so that a usage limit says when it resets.
//
// Ollama Cloud's refusal names no reset time; its balance endpoint does. A
// refusal next classified as a usage limit is looked up there, on endpoint's
// host and with the same key. A lookup that fails leaves the failure as it
// was. A nil client is the default one.
func Transport(next core.ChatTransport, endpoint, key string, client *http.Client) core.ChatTransport {
	lookup := http.Client{}
	if client != nil {
		lookup = *client
	}
	// The key goes only to the configured host.
	lookup.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return transport{next: next, endpoint: endpoint, key: key, client: &lookup}
}

type transport struct {
	next          core.ChatTransport
	endpoint, key string
	client        *http.Client
}

func (t transport) Stream(ctx context.Context, req core.ChatRequest) (core.StreamReader, core.Rendered, error) {
	reader, rendered, err := t.next.Stream(ctx, req)
	t.describe(ctx, err)
	return reader, rendered, err
}

func (t transport) Fork(ctx context.Context, prev core.Rendered, appended []core.Message, maxTokens int, opts core.ForkOptions) (core.StreamReader, error) {
	reader, err := t.next.Fork(ctx, prev, appended, maxTokens, opts)
	t.describe(ctx, err)
	return reader, err
}

// Unwrap returns the wire transport underneath.
func (t transport) Unwrap() core.ChatTransport { return t.next }

// describe fills in when a usage limit resets.
func (t transport) describe(ctx context.Context, err error) {
	var perr *core.ProviderError
	if !errors.As(err, &perr) || perr.Kind != core.ProviderKindUsageLimit || !perr.ResetsAt.IsZero() {
		return
	}
	if got, ok := t.balance(ctx); ok {
		perr.ResetsAt = got.reset(strings.ToLower(perr.Message))
	}
}

// limitWindow is one of the windows a plan with session and weekly limits has.
type limitWindow struct {
	RemainingPercent *float64  `json:"remaining_percent"`
	ResetsAt         time.Time `json:"resets_at"`
}

// balance is the body of GET /api/balance, which has one shape for each kind
// of plan.
type balance struct {
	Included struct {
		Session *limitWindow `json:"session"`
		Weekly  *limitWindow `json:"weekly"`
		USD     *float64     `json:"balance_usd"`
		Period  struct {
			Until time.Time `json:"until"`
		} `json:"period"`
	} `json:"included"`
	Purchased struct {
		USD float64 `json:"balance_usd"`
	} `json:"purchased"`
}

func (t transport) balance(ctx context.Context) (balance, bool) {
	var got balance
	target, err := url.Parse(t.endpoint)
	if err != nil {
		return got, false
	}
	target.Path, target.RawPath, target.RawQuery = "/api/balance", "", ""
	ctx, cancel := context.WithTimeout(ctx, balanceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return got, false
	}
	req.Header.Set("Authorization", "Bearer "+t.key)
	resp, err := t.client.Do(req)
	if err != nil {
		return got, false
	}
	defer resp.Body.Close()
	ok := resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, maxBalance)).Decode(&got) == nil
	return got, ok
}

// reset is the latest reset among the limits that block the account: the ones
// with nothing left, and the one the refusal names. It is the zero time when
// none is known to block.
func (b balance) reset(message string) time.Time {
	var latest time.Time
	later := func(at time.Time) {
		if at.After(latest) {
			latest = at
		}
	}
	for name, window := range map[string]*limitWindow{"session": b.Included.Session, "weekly": b.Included.Weekly} {
		if window == nil {
			continue
		}
		spent := window.RemainingPercent != nil && *window.RemainingPercent <= 0
		if spent || strings.Contains(message, name+" usage limit") {
			later(window.ResetsAt)
		}
	}
	if usd := b.Included.USD; usd != nil && *usd <= 0 && b.Purchased.USD <= 0 {
		later(b.Included.Period.Until)
	}
	return latest
}
