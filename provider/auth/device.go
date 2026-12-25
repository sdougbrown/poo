package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

// CodexDeviceLogin is OpenAI's Codex sign-in for a machine with no browser: the operator
// enters the code on the provider's page, and this process polls for the grant. It is the
// Codex provider and the Codex CLI's client, with no loopback and no redirect.
var CodexDeviceLogin = Flow{
	Name:              "OpenAI Codex (device)",
	Provider:          Codex,
	Method:            MethodDevice,
	TokenURL:          DefaultTokenURL,
	ClientID:          DefaultClientID,
	DeviceUsercodeURL: "https://auth.openai.com/api/accounts/deviceauth/usercode",
	DevicePollURL:     "https://auth.openai.com/api/accounts/deviceauth/token",
	DeviceCallbackURL: "https://auth.openai.com/deviceauth/callback",
	DeviceVerifyURL:   "https://auth.openai.com/codex/device",
	Scopes:            []string{"openid", "profile", "email", "offline_access"},
	Originator:        "poo",
}

// deviceCode is the shape of a device code the operator enters on the provider's page.
var deviceCode = regexp.MustCompile(`^[A-Za-z0-9-]{4,32}$`)

// DeviceSignIn signs in through a device code: the operator enters the code on the provider's
// page, and this process polls for the grant. There is no redirect and no browser.
//
// The wait is bounded: a device code the operator never enters ends the sign-in when the
// bound is reached, not when the operator gives up.
func DeviceSignIn(ctx context.Context, flow Flow, client *http.Client, show func(page, code string)) (Credential, error) {
	if flow.Method != MethodDevice {
		return Credential{}, fmt.Errorf("%w: %s does not sign in through a device code", ErrSignIn, flow.Name)
	}
	if flow.DeviceUsercodeURL == "" {
		return Credential{}, fmt.Errorf("%w: %s names no device usercode endpoint", ErrSignIn, flow.Name)
	}
	if flow.DevicePollURL == "" {
		return Credential{}, fmt.Errorf("%w: %s names no device poll endpoint", ErrSignIn, flow.Name)
	}
	if flow.DeviceCallbackURL == "" {
		return Credential{}, fmt.Errorf("%w: %s names no device callback", ErrSignIn, flow.Name)
	}
	if flow.DeviceVerifyURL == "" {
		return Credential{}, fmt.Errorf("%w: %s names no verification page", ErrSignIn, flow.Name)
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	httpClient := refusingClient(client)

	answer, err := postJSON(ctx, ErrSignIn, httpClient, flow.DeviceUsercodeURL, map[string]string{"client_id": flow.ClientID})
	if err != nil {
		return Credential{}, err
	}
	if answer.status < 200 || answer.status > 299 {
		return Credential{}, fmt.Errorf("%w: %s: status %d", ErrSignIn, flow.DeviceUsercodeURL, answer.status)
	}
	var usercode struct {
		DeviceAuthID string      `json:"device_auth_id"`
		UserCode     string      `json:"user_code"`
		LegacyCode   string      `json:"usercode"`
		Interval     json.Number `json:"interval"`
	}
	if err := json.Unmarshal(answer.body, &usercode); err != nil {
		return Credential{}, fmt.Errorf("%w: %s: %w", ErrSignIn, flow.DeviceUsercodeURL, err)
	}
	if usercode.DeviceAuthID == "" {
		return Credential{}, fmt.Errorf("%w: %s: the answer carries no device id", ErrSignIn, flow.DeviceUsercodeURL)
	}
	code := usercode.UserCode
	if code == "" {
		code = usercode.LegacyCode
	}
	if !deviceCode.MatchString(code) {
		return Credential{}, fmt.Errorf("%w: %s: invalid device response", ErrSignIn, flow.DeviceUsercodeURL)
	}
	show(flow.DeviceVerifyURL, code)

	interval := 5
	if n, err := usercode.Interval.Int64(); err == nil {
		interval = int(n)
	}
	if interval < 1 {
		interval = 1
	}
	if interval > 900 {
		interval = 900
	}

	for {
		poll, err := postJSON(ctx, ErrSignIn, httpClient, flow.DevicePollURL, map[string]string{
			"device_auth_id": usercode.DeviceAuthID,
			"user_code":      code,
		})
		if err != nil {
			return Credential{}, err
		}
		switch {
		case poll.status == http.StatusForbidden || poll.status == http.StatusNotFound:
			// The grant is not ready: the operator has not entered the code yet.
		case poll.status < 200 || poll.status > 299:
			return Credential{}, fmt.Errorf("%w: %s: status %d", ErrSignIn, flow.DevicePollURL, poll.status)
		default:
			var grant struct {
				AuthorizationCode string `json:"authorization_code"`
				CodeVerifier      string `json:"code_verifier"`
			}
			if err := json.Unmarshal(poll.body, &grant); err != nil {
				return Credential{}, fmt.Errorf("%w: %s: %w", ErrSignIn, flow.DevicePollURL, err)
			}
			if grant.AuthorizationCode == "" || grant.CodeVerifier == "" {
				return Credential{}, fmt.Errorf("%w: %s: missing grant", ErrSignIn, flow.DevicePollURL)
			}
			signIn := flow
			signIn.RedirectURI = flow.DeviceCallbackURL
			return signIn.exchange(ctx, client, grant.AuthorizationCode, grant.CodeVerifier)
		}
		select {
		case <-ctx.Done():
			return Credential{}, fmt.Errorf("%w: the device sign-in did not come back in time", ErrSignIn)
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
}

// postJSON posts a JSON body to an endpoint and reads its answer.
//
// The answer is bounded, and a non-200 is reported with the endpoint's status and nothing
// else from the answer: an answer is untrusted, and a caller's log is no place for its words.
func postJSON(ctx context.Context, refused error, client *http.Client, endpoint string, body any) (jsonAnswer, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return jsonAnswer{}, fmt.Errorf("%w: %s: %w", refused, endpoint, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return jsonAnswer{}, fmt.Errorf("%w: %s: %w", refused, endpoint, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return jsonAnswer{}, fmt.Errorf("%w: %s: %w", refused, endpoint, err)
	}
	defer response.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, 65536))
	if err != nil {
		return jsonAnswer{}, fmt.Errorf("%w: %s: %w", refused, endpoint, err)
	}
	return jsonAnswer{status: response.StatusCode, body: bodyBytes}, nil
}

// jsonAnswer is an endpoint's answer: its status and its bounded body.
type jsonAnswer struct {
	// status is the endpoint's status.
	status int
	// body is the endpoint's answer, bounded.
	body []byte
}
