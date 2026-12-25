package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sdougbrown/poo/provider/auth"
)

// deviceServer is a fake device-auth server: it hands out a code, holds the grant pending
// for two polls — once with a 403 and once with a 404 — and trades the code for a
// credential.
type deviceServer struct {
	*httptest.Server
	// mu guards the state.
	mu sync.Mutex
	// polls counts the token polls.
	polls int
	// form is the exchange's form.
	form url.Values
	// usercodeBody is the body the usercode request was posted.
	usercodeBody []byte
}

// newDeviceServer starts a fake device-auth server.
func newDeviceServer(t *testing.T) *deviceServer {
	t.Helper()
	fake := &deviceServer{}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			usercodeBody, _ := io.ReadAll(r.Body)
			fake.mu.Lock()
			fake.usercodeBody = usercodeBody
			fake.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_auth_id":"id","user_code":"TEST-1234","interval":"1"}`))
		case "/api/accounts/deviceauth/token":
			fake.mu.Lock()
			fake.polls++
			poll := fake.polls
			fake.mu.Unlock()
			switch poll {
			case 1:
				w.WriteHeader(http.StatusForbidden)
			case 2:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"authorization_code":"abc","code_verifier":"v"}`))
			}
		case "/oauth/token":
			_ = r.ParseForm()
			fake.mu.Lock()
			fake.form = r.PostForm
			fake.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(credentialAnswer(codexToken(t, "acct_device"), "a-device-refresh", time.Hour)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.Close)
	return fake
}

// exchangeForm is the form the token endpoint was posted.
func (s *deviceServer) exchangeForm() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.form
}

// usercodeBodyBytes is the body the usercode request was posted.
func (s *deviceServer) usercodeBodyBytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usercodeBody
}

// pollsCount is how many times the token endpoint was polled.
func (s *deviceServer) pollsCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polls
}

// flowForDevice points the Codex device sign-in at a fake server, with the same shape it
// declares in production.
func flowForDevice(server *deviceServer) auth.Flow {
	flow := auth.CodexDeviceLogin
	flow.TokenURL = server.URL + "/oauth/token"
	flow.DeviceUsercodeURL = server.URL + "/api/accounts/deviceauth/usercode"
	flow.DevicePollURL = server.URL + "/api/accounts/deviceauth/token"
	flow.DeviceCallbackURL = server.URL + "/deviceauth/callback"
	flow.DeviceVerifyURL = "https://auth.openai.com/codex/device"
	return flow
}

// TestTheDeviceSignInCoversTheWholeRound covers the device sign-in end to end: the code is
// shown, the grant is polled until it is ready, and the code is traded for a credential that
// records the client and the derived callback.
func TestTheDeviceSignInCoversTheWholeRound(t *testing.T) {
	server := newDeviceServer(t)
	flow := flowForDevice(server)

	var shownPage, shownCode string
	credential, err := auth.DeviceSignIn(context.Background(), flow, nil, func(page, code string) {
		shownPage, shownCode = page, code
	})
	if err != nil {
		t.Fatalf("the device sign-in: %v", err)
	}
	if shownCode != "TEST-1234" {
		t.Errorf("the shown code is %q, want TEST-1234", shownCode)
	}
	if shownPage != "https://auth.openai.com/codex/device" {
		t.Errorf("the shown page is %q, want the flow's declared verification page", shownPage)
	}
	if credential.AccountID != "acct_device" {
		t.Errorf("the credential names the account %q, want the token's", credential.AccountID)
	}
	if credential.Refresh != "a-device-refresh" {
		t.Errorf("the credential carries the refresh %q, want a-device-refresh", credential.Refresh)
	}
	if got := server.exchangeForm().Get("code_verifier"); got != "v" {
		t.Errorf("the trade sent code_verifier=%q, want v", got)
	}
	if got := server.exchangeForm().Get("redirect_uri"); got != server.URL+"/deviceauth/callback" {
		t.Errorf("the trade sent redirect_uri=%q, want the flow's declared callback", got)
	}
	if got := server.exchangeForm().Get("code"); got != "abc" {
		t.Errorf("the trade sent code=%q, want abc", got)
	}
	if got := server.pollsCount(); got != 3 {
		t.Errorf("the token was polled %d times, want 3", got)
	}
	// The usercode request names the client and the originator the flow declares: the
	// originator is a label the endpoint records, and the flow says it is poo.
	var usercodeRequest map[string]string
	if err := json.Unmarshal(server.usercodeBodyBytes(), &usercodeRequest); err != nil {
		t.Fatalf("reading the usercode request's body: %v", err)
	}
	if got := usercodeRequest["client_id"]; got != auth.DefaultClientID {
		t.Errorf("the usercode request sent client_id=%q, want the flow's client", got)
	}
	if got := usercodeRequest["originator"]; got != "poo" {
		t.Errorf("the usercode request sent originator=%q, want the flow's declared originator", got)
	}
}

// TestDeviceSignInRefusesABrowserFlow covers the guard that refuses a flow that is not a
// device sign-in: a browser flow is a misuse, not a device sign-in.
func TestDeviceSignInRefusesABrowserFlow(t *testing.T) {
	_, err := auth.DeviceSignIn(context.Background(), auth.CodexLogin, nil, func(string, string) {})
	if err == nil || !errors.Is(err, auth.ErrSignIn) {
		t.Fatalf("a browser flow was %v, want a sign-in refusal", err)
	}
}

// TestDeviceSignInRefusesAFlowWithNoDeviceEndpoints covers the guard that refuses a device
// flow that names no endpoints: a flow that cannot say where the code is requested has
// nowhere to send the request, and no endpoint to poll or trade with.
func TestDeviceSignInRefusesAFlowWithNoDeviceEndpoints(t *testing.T) {
	flow := auth.CodexDeviceLogin
	flow.DeviceUsercodeURL = ""
	flow.DevicePollURL = ""
	flow.DeviceCallbackURL = ""
	flow.DeviceVerifyURL = ""
	_, err := auth.DeviceSignIn(context.Background(), flow, nil, func(string, string) {})
	if err == nil || !errors.Is(err, auth.ErrSignIn) {
		t.Fatalf("a flow with no device endpoints was %v, want a sign-in refusal", err)
	}
	if !strings.Contains(err.Error(), "names no device usercode endpoint") {
		t.Errorf("the refusal is %v, want it to name the missing usercode endpoint", err)
	}
}

// TestDeviceSignInRefusesABadCode covers the guard that refuses a code the provider's answer
// does not carry: a code that is not the shape the operator would enter is an invalid
// device response.
func TestDeviceSignInRefusesABadCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/accounts/deviceauth/usercode" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_auth_id":"id","user_code":"no good"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	flow := auth.CodexDeviceLogin
	flow.TokenURL = server.URL + "/oauth/token"
	flow.DeviceUsercodeURL = server.URL + "/api/accounts/deviceauth/usercode"
	flow.DevicePollURL = server.URL + "/api/accounts/deviceauth/token"
	flow.DeviceCallbackURL = server.URL + "/deviceauth/callback"
	flow.DeviceVerifyURL = "https://auth.openai.com/codex/device"
	_, err := auth.DeviceSignIn(context.Background(), flow, nil, func(string, string) {})
	if err == nil || !errors.Is(err, auth.ErrSignIn) {
		t.Fatalf("a bad code was %v, want a sign-in refusal", err)
	}
	if !strings.Contains(err.Error(), "invalid device response") {
		t.Errorf("the refusal is %v, want it to name the invalid device response", err)
	}
}

// TestTheDeviceSignInGivesUpWhenTheContextCancels covers the bound on the poll loop: a
// context that cancels while the grant is still pending ends the sign-in with the bound's
// own error, promptly, not after the bound's own fifteen minutes.
func TestTheDeviceSignInGivesUpWhenTheContextCancels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_auth_id":"id","user_code":"TEST-1234","interval":"1"}`))
		case "/api/accounts/deviceauth/token":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	flow := auth.CodexDeviceLogin
	flow.TokenURL = server.URL + "/oauth/token"
	flow.DeviceUsercodeURL = server.URL + "/api/accounts/deviceauth/usercode"
	flow.DevicePollURL = server.URL + "/api/accounts/deviceauth/token"
	flow.DeviceCallbackURL = server.URL + "/deviceauth/callback"
	flow.DeviceVerifyURL = "https://auth.openai.com/codex/device"

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	_, err := auth.DeviceSignIn(ctx, flow, nil, func(string, string) {})
	elapsed := time.Since(started)
	if err == nil || !errors.Is(err, auth.ErrSignIn) {
		t.Fatalf("the device sign-in was %v, want a sign-in refusal", err)
	}
	if !strings.Contains(err.Error(), "did not come back in time") {
		t.Errorf("the sign-in is %v, want it to say the device sign-in did not come back in time", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the sign-in took %s, want it to give up when the context cancelled", elapsed)
	}
}
