// Package ollamacloud holds what is particular to the Ollama Cloud provider
// beyond the wire APIs it shares with other endpoints.
package ollamacloud

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// balanceTimeout bounds the balance lookup, so a slow endpoint cannot hold
// up the failure it describes.
const balanceTimeout = 5 * time.Second

// maxBody bounds how much of a refusal or a balance is read.
const maxBody = 1 << 16

// resetHeader is the header the shared error classification reads a reset
// time from.
const resetHeader = "X-Ratelimit-Reset"

// Client returns a copy of base that says when an exhausted usage limit
// resets. A nil base gets the bounds the transports give their own clients.
//
// Ollama Cloud's refusal names no reset time; its balance endpoint does. The
// returned client looks it up and adds it to the refusal as a reset header.
// A lookup that fails leaves the refusal as it arrived.
func Client(base *http.Client) *http.Client {
	client := http.Client{}
	if base != nil {
		client = *base
	} else {
		client.Transport = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		}
	}
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	client.Transport = roundTripper{next: next}
	return &client
}

type roundTripper struct{ next http.RoundTripper }

func (t roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	message := strings.ToLower(string(body))
	if !strings.Contains(message, "usage limit") {
		return resp, nil
	}
	if reset, ok := t.reset(req, message); ok {
		resp.Header.Set(resetHeader, strconv.FormatInt(reset.Unix(), 10))
	}
	return resp, nil
}

// limitWindow is one of the windows a plan with session and weekly limits has.
type limitWindow struct {
	RemainingPercent float64   `json:"remaining_percent"`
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

// reset asks the endpoint the refused request went to when its account can be
// used again, with the same credential.
func (t roundTripper) reset(refused *http.Request, message string) (time.Time, bool) {
	ctx, cancel := context.WithTimeout(refused.Context(), balanceTimeout)
	defer cancel()
	target := *refused.URL
	target.Path, target.RawPath, target.RawQuery = "/api/balance", "", ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return time.Time{}, false
	}
	req.Header.Set("Authorization", refused.Header.Get("Authorization"))
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return time.Time{}, false
	}
	defer resp.Body.Close()
	var got balance
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&got) != nil {
		return time.Time{}, false
	}
	return got.reset(message)
}

// reset is the latest reset among the limits that block the account: the ones
// with nothing left, and the one the refusal names.
func (b balance) reset(message string) (time.Time, bool) {
	var latest time.Time
	for name, window := range map[string]*limitWindow{"session": b.Included.Session, "weekly": b.Included.Weekly} {
		if window == nil {
			continue
		}
		blocks := window.RemainingPercent <= 0 || strings.Contains(message, name+" usage limit")
		if blocks && window.ResetsAt.After(latest) {
			latest = window.ResetsAt
		}
	}
	if usd := b.Included.USD; usd != nil && *usd <= 0 && b.Purchased.USD <= 0 {
		latest = b.Included.Period.Until
	}
	return latest, !latest.IsZero()
}
