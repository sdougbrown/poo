package host_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/perm"
	"github.com/sdougbrown/poo/tool/read"
	"github.com/sdougbrown/poo/tool/write"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

// callFields builds one raw authenticated protocol call body. Nil fields are
// omitted from the JSON, so a test can send a request with no policy or no
// environment at all.
type callFields struct {
	Workspace    string
	Tool         string
	Arguments    json.RawMessage
	Path         string
	ExpectedRoot string
	Policy       *protocol.Policy
	PolicyRaw    json.RawMessage
	Env          *[]string
	Settings     *protocol.Settings
	Call         *protocol.Call
	CallID       string
}

func (c callFields) body() ([]byte, error) {
	m := map[string]any{
		"version":   protocol.Version,
		"workspace": c.Workspace,
		"tool":      c.Tool,
	}
	id := c.CallID
	if id == "" {
		id = "call-1"
	}
	m["call_id"] = id
	if len(c.Arguments) > 0 {
		m["arguments"] = c.Arguments
	}
	if c.Path != "" {
		m["path"] = c.Path
	}
	if c.ExpectedRoot != "" {
		m["expected_root"] = c.ExpectedRoot
	}
	switch {
	case len(c.PolicyRaw) > 0:
		m["policy"] = c.PolicyRaw
	case c.Policy != nil:
		m["policy"] = c.Policy
	}
	if c.Env != nil {
		m["env"] = *c.Env
	}
	if c.Settings != nil {
		m["settings"] = c.Settings
	}
	if c.Call != nil {
		m["call"] = c.Call
	}
	return json.Marshal(m)
}

type callReply struct {
	status  int
	result  protocol.Result
	message string
	data    []byte
}

func argsJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	switch typed := value.(type) {
	case nil:
		return nil
	case json.RawMessage:
		return typed
	default:
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal arguments: %v", err)
		}
		return data
	}
}

func infoReply(t *testing.T, client *http.Client, base, binding string) (int, protocol.InfoResponse, []byte) {
	t.Helper()
	body, err := json.Marshal(protocol.InfoRequest{Version: protocol.Version, Path: binding})
	if err != nil {
		t.Fatalf("marshal info: %v", err)
	}
	resp, data := rawDo(t, client, base, http.MethodGet, protocol.RouteInfo, body, validAuth())
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, protocol.InfoResponse{}, data
	}
	var info protocol.InfoResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &info); err != nil {
		t.Fatalf("decode info for path %q: %v", binding, err)
	}
	return resp.StatusCode, info, data
}

func handshakeRoot(t *testing.T, client *http.Client, base, binding string) protocol.InfoResponse {
	t.Helper()
	status, info, data := infoReply(t, client, base, binding)
	if status != http.StatusOK {
		t.Fatalf("info path %q status = %d, body %s", binding, status, data)
	}
	return info
}

func callBytes(client *http.Client, base string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodPost, base+protocol.RouteCall, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set(protocol.HeaderAuthorization, validAuth())
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	req.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}

func parseCallReply(t *testing.T, status int, data []byte, err error) callReply {
	t.Helper()
	if err != nil {
		t.Fatalf("call request: %v", err)
	}
	if bytes.Contains(data, []byte(testCredential)) {
		t.Fatalf("call response leaked the host credential: %s", data)
	}
	r := callReply{status: status, data: data}
	if status >= 200 && status < 300 {
		var answer protocol.CallResponse
		if decErr := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); decErr != nil {
			t.Fatalf("decoding call response %q: %v", data, decErr)
		}
		r.result = answer.Result
	} else {
		r.message = decodeError(t, data).Message
	}
	return r
}

func postCall(t *testing.T, client *http.Client, base string, f callFields) callReply {
	t.Helper()
	body, err := f.body()
	if err != nil {
		t.Fatalf("marshal call: %v", err)
	}
	status, data, err := callBytes(client, base, body)
	return parseCallReply(t, status, data, err)
}

type hostCaller struct {
	t            *testing.T
	client       *http.Client
	base         string
	binding      string
	expectedRoot string
}

func newCaller(t *testing.T, client *http.Client, base, binding string) hostCaller {
	t.Helper()
	info := handshakeRoot(t, client, base, binding)
	return hostCaller{t: t, client: client, base: base, binding: binding, expectedRoot: info.Root}
}

func (c hostCaller) call(tool string, args any, mutate ...func(*callFields)) callReply {
	c.t.Helper()
	f := callFields{
		Workspace:    "ws",
		Tool:         tool,
		Arguments:    argsJSON(c.t, args),
		Path:         c.binding,
		ExpectedRoot: c.expectedRoot,
	}
	for _, apply := range mutate {
		apply(&f)
	}
	return postCall(c.t, c.client, c.base, f)
}

func (r callReply) ok(t *testing.T) protocol.Result {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", r.status, r.data)
	}
	if r.result.IsError {
		t.Fatalf("result is an error: %s", r.result.Text)
	}
	return r.result
}

func (r callReply) toolError(t *testing.T, forbidden ...string) string {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 tool refusal; body %s", r.status, r.data)
	}
	if !r.result.IsError {
		t.Fatalf("result is not an error: %q", r.result.Text)
	}
	assertAbsent(t, r.data, forbidden...)
	return r.result.Text
}

func (r callReply) hostError(t *testing.T, want ...string) string {
	t.Helper()
	if r.status == http.StatusOK {
		t.Fatalf("status = 200, want host error; body %s", r.data)
	}
	for _, value := range want {
		if !strings.Contains(r.message, value) {
			t.Fatalf("host error %q does not contain %q", r.message, value)
		}
	}
	return r.message
}

func assertAbsent(t *testing.T, data []byte, values ...string) {
	t.Helper()
	for _, value := range values {
		if value == "" {
			continue
		}
		if bytes.Contains(data, []byte(value)) {
			t.Fatalf("response leaked %q: %s", value, data)
		}
	}
}

func canonicalDir(t *testing.T) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolving temp dir: %v", err)
	}
	return resolved
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists: %v", path, err)
	}
}

func hostConfig(t *testing.T, root string) host.Config {
	t.Helper()
	return host.Config{
		Root:          root,
		CredentialEnv: "TOKEN",
		LookupEnv:     envLookup(map[string]string{"TOKEN": testCredential}),
	}
}

// TestHostRunsEveryWorkspaceDependentTool drives every standard file tool
// through raw protocol calls against one host tree.
func TestHostRunsEveryWorkspaceDependentTool(t *testing.T) {
	root := canonicalDir(t)
	mustWrite(t, filepath.Join(root, "hello.txt"), "hello world\n")
	mustWrite(t, filepath.Join(root, "sample.go"), "package sample\n\nfunc Sample() {}\n")
	png := []byte("\x89PNG\r\n\x1a\nimage-bytes")
	if err := os.WriteFile(filepath.Join(root, "image.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	_, addr := startHost(t, hostConfig(t, root))
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	if want := []string{"bash", "codegraph", "edit", "grep", "patch", "read", "write"}; !slices.Equal(handshakeRoot(t, client, base, "").Tools, want) {
		t.Fatalf("default linked tools = %v, want %v", handshakeRoot(t, client, base, "").Tools, want)
	}
	bash := caller.call("bash", map[string]any{"command": "printf bash-ok"}).ok(t)
	if !strings.Contains(bash.Text, "bash-ok") {
		t.Fatalf("bash text = %q, want the contained command output", bash.Text)
	}

	got := caller.call("read", map[string]any{"path": "hello.txt"}).ok(t)
	if !strings.Contains(got.Text, "hello world") {
		t.Fatalf("read text = %q", got.Text)
	}
	capped := caller.call("read", map[string]any{"path": "hello.txt"}, func(f *callFields) {
		f.Settings = &protocol.Settings{ReadOutputCapChars: 5}
	}).ok(t)
	if !strings.Contains(capped.Text, "capped") {
		t.Fatalf("read with request output cap = %q, want capped output", capped.Text)
	}

	got = caller.call("write", map[string]any{"path": "written.txt", "content": "first line\nsecond line\n"}).ok(t)
	if !strings.Contains(got.Text, "written.txt") {
		t.Fatalf("write text = %q", got.Text)
	}
	if content := mustRead(t, filepath.Join(root, "written.txt")); content != "first line\nsecond line\n" {
		t.Fatalf("written.txt = %q", content)
	}

	got = caller.call("edit", map[string]any{"path": "written.txt", "old": "first line", "new": "edited line"}).ok(t)
	if !strings.Contains(got.Text, "edited written.txt") {
		t.Fatalf("edit text = %q", got.Text)
	}
	if content := mustRead(t, filepath.Join(root, "written.txt")); content != "edited line\nsecond line\n" {
		t.Fatalf("written.txt after edit = %q", content)
	}

	got = caller.call("grep", map[string]any{"pattern": "edited line", "path": "."}).ok(t)
	if !strings.Contains(got.Text, "written.txt:1:edited line") {
		t.Fatalf("grep text = %q", got.Text)
	}

	doc := "*** Begin Patch\n*** Update File: written.txt\n@@\n-edited line\n+patched line\n second line\n*** Add File: patched.txt\n+new file\n"
	got = caller.call("patch", map[string]any{"patch": doc}).ok(t)
	if content := mustRead(t, filepath.Join(root, "written.txt")); content != "patched line\nsecond line\n" {
		t.Fatalf("written.txt after patch = %q", content)
	}
	if content := mustRead(t, filepath.Join(root, "patched.txt")); content != "new file\n" {
		t.Fatalf("patched.txt = %q", content)
	}

	got = caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "Sample", "path": "."}).ok(t)
	if !strings.Contains(got.Text, "sample.go:3-3 func Sample") {
		t.Fatalf("codegraph text = %q, want the sample.go declaration row", got.Text)
	}
	semantic := caller.call("codegraph", map[string]any{"verb": "semantic", "symbol": "sample", "path": "."})
	if text := semantic.toolError(t); !strings.Contains(text, "semantic needs an embed role") {
		t.Fatalf("tree-only codegraph semantic refusal = %q", text)
	}

	image := caller.call("read", map[string]any{"path": "image.png"}, func(f *callFields) {
		f.Call = &protocol.Call{Inputs: []string{"image"}}
	}).ok(t)
	if len(image.Attachments) != 1 {
		t.Fatalf("read image attachments = %d, want 1", len(image.Attachments))
	}
	attachment := image.Attachments[0]
	if attachment.Modality != string(core.ModalityImage) || attachment.MediaType != "image/png" || !bytes.Equal(attachment.Data, png) {
		t.Fatalf("read image attachment = %+v", attachment)
	}
	noImage := caller.call("read", map[string]any{"path": "image.png"}).ok(t)
	if !strings.Contains(noImage.Text, "does not accept image") {
		t.Fatalf("read image without modality = %q", noImage.Text)
	}

	unlinked := caller.call("fetch", map[string]any{"url": "http://127.0.0.1:1"}).hostError(t, `workspace "ws"`)
	if !strings.Contains(unlinked, "fetch") {
		t.Fatalf("unlinked refusal %q does not name the tool", unlinked)
	}
}

// TestHostOwnsMandatoryPolicy proves a raw request cannot weaken the host's
// own policy. It also covers additive request policy, concurrent isolation,
// malformed policy and the immutability of the host policy.
func TestHostOwnsMandatoryPolicy(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	vaultSentinel := "VAULT-SENTINEL-0123456789"
	outsideSentinel := "OUTSIDE-SENTINEL-0123456789"
	publicSentinel := "PUBLIC-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(root, "vault", "secret.txt"), vaultSentinel+"\n")
	mustWrite(t, filepath.Join(root, "vault", "secret.go"), "package vault\n\nfunc VaultDecl() {}\n")
	mustWrite(t, filepath.Join(root, "pub", "readable.txt"), publicSentinel+"\n")
	mustWrite(t, filepath.Join(root, "extra", "added.txt"), "EXTRA-SENTINEL-0123456789\n")
	mustWrite(t, filepath.Join(outside, "outside.txt"), outsideSentinel+"\n")

	cfg := hostConfig(t, root)
	cfg.ProtectedPaths = []string{filepath.Join(root, "vault")}
	cfg.RestrictRead = true
	cfg.RestrictGrep = true
	cfg.RestrictEdit = true
	cfg.RestrictWrite = true
	cfg.RestrictPatch = true
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	weakPolicyCallback := func(t *testing.T, policyRaw json.RawMessage) {
		reply := caller.call("read", map[string]any{"path": "vault/secret.txt"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		})
		reply.toolError(t, vaultSentinel)
		reply = caller.call("read", map[string]any{"path": filepath.Join(outside, "outside.txt")}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		})
		reply.toolError(t, outsideSentinel)
		reply = caller.call("grep", map[string]any{"pattern": "VAULT-SENTINEL", "path": "vault"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		})
		if reply.status != http.StatusOK {
			t.Fatalf("grep vault status = %d", reply.status)
		}
		assertAbsent(t, reply.data, vaultSentinel)
		if !reply.result.IsError && !strings.Contains(reply.result.Text, "protected files skipped") {
			t.Fatalf("grep vault result = %q, want refusal or skipped protection", reply.result.Text)
		}
		reply = caller.call("grep", map[string]any{"pattern": "OUTSIDE-SENTINEL", "path": outside}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		})
		reply.toolError(t, outsideSentinel)
		caller.call("write", map[string]any{"path": "vault/new.txt", "content": "new"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		}).toolError(t)
		mustNotExist(t, filepath.Join(root, "vault", "new.txt"))
		caller.call("write", map[string]any{"path": filepath.Join(outside, "new.txt"), "content": "new"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		}).toolError(t)
		mustNotExist(t, filepath.Join(outside, "new.txt"))
		caller.call("edit", map[string]any{"path": "vault/secret.txt", "old": vaultSentinel, "new": "changed"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		}).toolError(t, vaultSentinel)
		if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
			t.Fatalf("protected file changed: %q", got)
		}
		caller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Add File: vault/patched.txt\n+new\n"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		}).toolError(t)
		mustNotExist(t, filepath.Join(root, "vault", "patched.txt"))
		caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "VaultDecl", "path": "vault/secret.go"}, func(f *callFields) {
			if policyRaw != nil {
				f.PolicyRaw = policyRaw
			}
		}).toolError(t, "VaultDecl")
	}

	t.Run("policy omitted", func(t *testing.T) {
		weakPolicyCallback(t, nil)
	})
	t.Run("false restrictions", func(t *testing.T) {
		weakPolicyCallback(t, json.RawMessage(`{"protected_paths":[],"restrict_read":false,"restrict_grep":false,"restrict_edit":false,"restrict_write":false,"restrict_patch":false}`))
	})
	t.Run("empty protected globs", func(t *testing.T) {
		weakPolicyCallback(t, json.RawMessage(`{"protected_paths":[]}`))
	})
	t.Run("outside read roots", func(t *testing.T) {
		weakPolicyCallback(t, json.RawMessage(fmt.Sprintf(`{"read_roots":[%q],"restrict_read":false}`, outside)))
		weakPolicyCallback(t, json.RawMessage(fmt.Sprintf(`{"read_roots":[%q],"restrict_read":true}`, outside)))
	})

	t.Run("additive stricter request policies", func(t *testing.T) {
		policy := protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "extra")}}
		caller.call("read", map[string]any{"path": "extra/added.txt"}, func(f *callFields) {
			f.Policy = &policy
		}).toolError(t, "EXTRA-SENTINEL-0123456789")
		caller.call("read", map[string]any{"path": "vault/secret.txt"}, func(f *callFields) {
			f.Policy = &policy
		}).toolError(t, vaultSentinel)
		got := caller.call("read", map[string]any{"path": "pub/readable.txt"}, func(f *callFields) {
			f.Policy = &policy
		}).ok(t)
		if !strings.Contains(got.Text, publicSentinel) {
			t.Fatalf("read with additive policy = %q", got.Text)
		}
	})

	t.Run("concurrent isolation", func(t *testing.T) {
		protectPub := protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "pub", "readable.txt")}}
		const workers = 6
		const iterations = 8
		var seq atomic.Int64
		bodyFor := func(protected bool) ([]byte, error) {
			fields := callFields{
				Workspace:    "ws",
				Tool:         "read",
				Arguments:    argsJSON(t, map[string]any{"path": "pub/readable.txt"}),
				ExpectedRoot: caller.expectedRoot,
				CallID:       fmt.Sprintf("call-%d", seq.Add(1)),
			}
			if protected {
				fields.Policy = &protectPub
			}
			return fields.body()
		}
		start := make(chan struct{})
		errCh := make(chan error, workers*iterations*2)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				for range iterations {
					body, err := bodyFor(true)
					if err != nil {
						errCh <- err
						return
					}
					status, data, err := callBytes(client, base, body)
					if err != nil {
						errCh <- err
						return
					}
					if status != http.StatusOK {
						errCh <- fmt.Errorf("protected request status %d: %s", status, data)
						return
					}
					var answer protocol.CallResponse
					if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
						errCh <- err
						return
					}
					if !answer.Result.IsError {
						errCh <- fmt.Errorf("protected request succeeded: %q", answer.Result.Text)
						return
					}
					if bytes.Contains(data, []byte(publicSentinel)) {
						errCh <- fmt.Errorf("protected request leaked %q: %s", publicSentinel, data)
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				for range iterations {
					body, err := bodyFor(false)
					if err != nil {
						errCh <- err
						return
					}
					status, data, err := callBytes(client, base, body)
					if err != nil {
						errCh <- err
						return
					}
					if status != http.StatusOK {
						errCh <- fmt.Errorf("plain request status %d: %s", status, data)
						return
					}
					var answer protocol.CallResponse
					if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
						errCh <- err
						return
					}
					if answer.Result.IsError || !strings.Contains(answer.Result.Text, publicSentinel) {
						errCh <- fmt.Errorf("plain request result = %+v", answer.Result)
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})

	t.Run("malformed policy starts no tool", func(t *testing.T) {
		probe := &fakeTool{}
		probeCfg := hostConfig(t, root)
		probeCfg.Tools = map[string]core.Tool{"probe": probe}
		_, probeAddr := startHost(t, probeCfg)
		probeClient := rawHTTPClient(t, probeAddr)
		probeBase := httpBase(t, probeAddr)
		probeCaller := newCaller(t, probeClient, probeBase, "")
		for _, policyRaw := range []json.RawMessage{
			json.RawMessage(`{"protected_paths":["relative/**"]}`),
			json.RawMessage(`{"protected_paths":["["]}`),
			json.RawMessage(`{"protected_paths":["bad\u0000glob"]}`),
		} {
			reply := probeCaller.call("probe", map[string]any{}, func(f *callFields) {
				f.PolicyRaw = policyRaw
			})
			reply.hostError(t, `workspace "ws"`)
			if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
				t.Fatalf("malformed policy started a tool: prepared=%d called=%d", probe.prepared.Load(), probe.called.Load())
			}
		}
	})

	t.Run("host policy is immutable", func(t *testing.T) {
		immutableRoot := canonicalDir(t)
		mustWrite(t, filepath.Join(immutableRoot, "vault-mut", "secret.txt"), "VAULT-MUT-SENTINEL\n")
		mustWrite(t, filepath.Join(immutableRoot, "pub-mut", "ok.txt"), "PUB-MUT-SENTINEL\n")
		globs := []string{filepath.Join(immutableRoot, "vault-mut")}
		immutableCfg := hostConfig(t, immutableRoot)
		immutableCfg.ProtectedPaths = globs
		_, immutableAddr := startHost(t, immutableCfg)
		globs[0] = filepath.Join(immutableRoot, "pub-mut")
		immutableClient := rawHTTPClient(t, immutableAddr)
		immutableBase := httpBase(t, immutableAddr)
		immutableCaller := newCaller(t, immutableClient, immutableBase, "")
		immutableCaller.call("read", map[string]any{"path": "vault-mut/secret.txt"}).toolError(t, "VAULT-MUT-SENTINEL")
		got := immutableCaller.call("read", map[string]any{"path": "pub-mut/ok.txt"}).ok(t)
		if !strings.Contains(got.Text, "PUB-MUT-SENTINEL") {
			t.Fatalf("read after policy slice mutation = %q", got.Text)
		}
	})
}

// TestHostEffectiveRootRevalidation covers the binding path handshake and
// the expected-root check on every call.
func TestHostEffectiveRootRevalidation(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	sub := filepath.Join(root, "sub")
	other := filepath.Join(root, "other")
	gone := filepath.Join(root, "gone")
	becomes := filepath.Join(root, "becomes")
	for _, dir := range []string{sub, other, gone, becomes} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	subSentinel := "SUB-SENTINEL"
	otherSentinel := "OTHER-SENTINEL"
	mustWrite(t, filepath.Join(root, "root.txt"), "ROOT-CONTENT\n")
	mustWrite(t, filepath.Join(sub, "inner.txt"), subSentinel+"\n")
	mustWrite(t, filepath.Join(other, "other.txt"), otherSentinel+"\n")
	mustWrite(t, filepath.Join(outside, "secret.txt"), "OUTSIDE-SECRET\n")
	mustSymlink(t, "sub", filepath.Join(root, "sub-link"))
	mustSymlink(t, "sub", filepath.Join(root, "changed-link"))
	mustSymlink(t, outside, filepath.Join(root, "escape"))

	_, addr := startHost(t, hostConfig(t, root))
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)

	rootInfo := handshakeRoot(t, client, base, "")
	if rootInfo.Root != root {
		t.Fatalf("host root = %q, want %q", rootInfo.Root, root)
	}
	for _, binding := range []string{"sub", sub, "sub-link", "other"} {
		info := handshakeRoot(t, client, base, binding)
		want := sub
		if binding == "other" {
			want = other
		}
		if info.Root != want {
			t.Fatalf("binding %q root = %q, want %q", binding, info.Root, want)
		}
	}
	subInfo := handshakeRoot(t, client, base, "sub")
	otherInfo := handshakeRoot(t, client, base, "other")
	if subInfo.Root == rootInfo.Root || otherInfo.Root == rootInfo.Root || subInfo.Root == otherInfo.Root {
		t.Fatalf("bindings collapsed: host=%q sub=%q other=%q", rootInfo.Root, subInfo.Root, otherInfo.Root)
	}

	rootCaller := newCaller(t, client, base, "")
	subCaller := newCaller(t, client, base, "sub")
	rootRead := rootCaller.call("read", map[string]any{"path": "sub/inner.txt"}).ok(t)
	if !strings.Contains(rootRead.Text, subSentinel) {
		t.Fatalf("host-root read = %q", rootRead.Text)
	}
	subRead := subCaller.call("read", map[string]any{"path": "inner.txt"}).ok(t)
	if !strings.Contains(subRead.Text, subSentinel) {
		t.Fatalf("sub-binding read = %q", subRead.Text)
	}
	subCaller.call("read", map[string]any{"path": "../other/other.txt"}).toolError(t, otherSentinel)
	subCaller.call("read", map[string]any{"path": filepath.Join(other, "other.txt")}).toolError(t, otherSentinel)

	t.Run("binding path outside the host root", func(t *testing.T) {
		rel, err := filepath.Rel(root, outside)
		if err != nil {
			t.Fatal(err)
		}
		for _, binding := range []string{rel, outside, "escape", "bad\x00path", "missing"} {
			status, _, data := infoReply(t, client, base, binding)
			if status == http.StatusOK {
				t.Errorf("info binding %q succeeded", binding)
			}
			assertAbsent(t, data, outside, root)
		}
		probe := &fakeTool{}
		probeCfg := hostConfig(t, root)
		probeCfg.Tools = map[string]core.Tool{"probe": probe}
		_, probeAddr := startHost(t, probeCfg)
		probeClient := rawHTTPClient(t, probeAddr)
		probeBase := httpBase(t, probeAddr)
		probeCaller := newCaller(t, probeClient, probeBase, "")
		for _, binding := range []string{rel, outside, "escape", "bad\x00path", "missing"} {
			reply := probeCaller.call("probe", map[string]any{}, func(f *callFields) {
				f.Path = binding
				f.ExpectedRoot = rootInfo.Root
			})
			message := reply.hostError(t, `workspace "ws"`)
			assertAbsent(t, reply.data, outside, root)
			if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
				t.Fatalf("binding %q started a tool: %q", binding, message)
			}
		}
	})

	t.Run("missing and mismatched expected root", func(t *testing.T) {
		probe := &fakeTool{}
		probeCfg := hostConfig(t, root)
		probeCfg.Tools = map[string]core.Tool{"probe": probe}
		_, probeAddr := startHost(t, probeCfg)
		probeClient := rawHTTPClient(t, probeAddr)
		probeBase := httpBase(t, probeAddr)
		probeCaller := newCaller(t, probeClient, probeBase, "sub")
		probeCaller.call("probe", map[string]any{}, func(f *callFields) {
			f.ExpectedRoot = ""
		}).hostError(t, `workspace "ws"`, "expected effective root")
		probeCaller.call("probe", map[string]any{}, func(f *callFields) {
			f.ExpectedRoot = rootInfo.Root
		}).hostError(t, `workspace "ws"`)
		probeCaller.call("probe", map[string]any{}, func(f *callFields) {
			f.ExpectedRoot = otherInfo.Root
		}).hostError(t, `workspace "ws"`)
		if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
			t.Fatalf("bad expected root started a tool: prepared=%d called=%d", probe.prepared.Load(), probe.called.Load())
		}
	})

	t.Run("changed root", func(t *testing.T) {
		caller := newCaller(t, client, base, "changed-link")
		if caller.expectedRoot != sub {
			t.Fatalf("changed-link handshake = %q, want %q", caller.expectedRoot, sub)
		}
		if err := os.Remove(filepath.Join(root, "changed-link")); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, "other", filepath.Join(root, "changed-link"))
		reply := caller.call("read", map[string]any{"path": "other.txt"})
		reply.hostError(t, `workspace "ws"`)
		assertAbsent(t, reply.data, otherSentinel)
	})

	t.Run("missing root", func(t *testing.T) {
		caller := newCaller(t, client, base, "gone")
		if caller.expectedRoot != gone {
			t.Fatalf("gone handshake = %q, want %q", caller.expectedRoot, gone)
		}
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
		caller.call("read", map[string]any{"path": "inner.txt"}).hostError(t, `workspace "ws"`)
	})

	t.Run("non-directory root", func(t *testing.T) {
		caller := newCaller(t, client, base, "becomes")
		if caller.expectedRoot != becomes {
			t.Fatalf("becomes handshake = %q, want %q", caller.expectedRoot, becomes)
		}
		if err := os.RemoveAll(becomes); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, becomes, "now a file\n")
		caller.call("read", map[string]any{"path": "inner.txt"}).hostError(t, `workspace "ws"`)
	})

	t.Run("two bindings stay distinct", func(t *testing.T) {
		subCaller.call("read", map[string]any{"path": "inner.txt"}, func(f *callFields) {
			f.ExpectedRoot = otherInfo.Root
		}).hostError(t, `workspace "ws"`)
		otherCaller := newCaller(t, client, base, "other")
		otherCaller.call("read", map[string]any{"path": "other.txt"}, func(f *callFields) {
			f.ExpectedRoot = subInfo.Root
		}).hostError(t, `workspace "ws"`)
	})
}

// TestHostEnforcesProtectedPaths sends raw calls against a protected tree for
// every file tool and asserts no source and no file effect.
func TestHostEnforcesProtectedPaths(t *testing.T) {
	root := canonicalDir(t)
	vaultSentinel := "PROTECTED-SENTINEL-0123456789"
	singleSentinel := "SINGLE-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(root, "vault", "secret.txt"), vaultSentinel+"\n")
	mustWrite(t, filepath.Join(root, "vault", "secret.go"), "package vault\n\nfunc ProtectedDecl() {}\n")
	mustWrite(t, filepath.Join(root, "single.txt"), singleSentinel+"\n")
	mustWrite(t, filepath.Join(root, "plain.txt"), "PLAIN-CONTENT\n")
	mustSymlink(t, filepath.Join("vault", "secret.txt"), filepath.Join(root, "link-to-secret"))
	mustSymlink(t, filepath.Join("vault", "secret.go"), filepath.Join(root, "link-to-secret-go"))

	cfg := hostConfig(t, root)
	cfg.ProtectedPaths = []string{filepath.Join(root, "vault"), filepath.Join(root, "single.txt")}
	cfg.RestrictRead = true
	cfg.RestrictGrep = true
	cfg.RestrictEdit = true
	cfg.RestrictWrite = true
	cfg.RestrictPatch = true
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	caller.call("read", map[string]any{"path": "vault/secret.txt"}).toolError(t, vaultSentinel)
	caller.call("read", map[string]any{"path": "link-to-secret"}).toolError(t, vaultSentinel)
	caller.call("read", map[string]any{"path": "single.txt"}).toolError(t, singleSentinel)

	caller.call("write", map[string]any{"path": "vault/new.txt", "content": "new"}).toolError(t)
	mustNotExist(t, filepath.Join(root, "vault", "new.txt"))
	caller.call("write", map[string]any{"path": "vault/secret.txt", "content": "overwritten"}).toolError(t, vaultSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
		t.Fatalf("protected file changed: %q", got)
	}
	caller.call("write", map[string]any{"path": "link-to-secret", "content": "overwritten"}).toolError(t, vaultSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
		t.Fatalf("symlinked protected file changed: %q", got)
	}

	caller.call("edit", map[string]any{"path": "vault/secret.txt", "old": vaultSentinel, "new": "changed"}).toolError(t, vaultSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
		t.Fatalf("protected file changed by edit: %q", got)
	}
	caller.call("edit", map[string]any{"path": "vault/created.txt", "old": "", "new": "created"}).toolError(t)
	mustNotExist(t, filepath.Join(root, "vault", "created.txt"))

	patchDoc := "*** Begin Patch\n*** Update File: vault/secret.txt\n@@\n-" + vaultSentinel + "\n+changed\n*** Add File: vault/patched.txt\n+new\n"
	caller.call("patch", map[string]any{"patch": patchDoc}).toolError(t, vaultSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
		t.Fatalf("protected file changed by patch: %q", got)
	}
	mustNotExist(t, filepath.Join(root, "vault", "patched.txt"))
	caller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Add File: single.txt\n+new\n"}).toolError(t)
	if got := mustRead(t, filepath.Join(root, "single.txt")); got != singleSentinel+"\n" {
		t.Fatalf("single protected file changed: %q", got)
	}

	for _, args := range []map[string]any{
		{"pattern": "SENTINEL", "path": "vault/secret.txt"},
		{"pattern": "SENTINEL", "path": "vault"},
		{"pattern": "SENTINEL", "path": "link-to-secret"},
		{"pattern": "SENTINEL", "path": "single.txt"},
	} {
		reply := caller.call("grep", args)
		if reply.status != http.StatusOK {
			t.Fatalf("grep %v status = %d", args, reply.status)
		}
		assertAbsent(t, reply.data, vaultSentinel, singleSentinel)
		if !reply.result.IsError && !strings.Contains(reply.result.Text, "protected files skipped") {
			t.Fatalf("grep %v result = %q, want refusal or skipped protection", args, reply.result.Text)
		}
	}

	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "ProtectedDecl", "path": "vault/secret.go"}).toolError(t, "ProtectedDecl")
	caller.call("codegraph", map[string]any{"verb": "defs", "path": "vault"}).toolError(t, "ProtectedDecl")
	caller.call("codegraph", map[string]any{"verb": "defs", "path": "link-to-secret-go"}).toolError(t, "ProtectedDecl")

	plain := caller.call("read", map[string]any{"path": "plain.txt"}).ok(t)
	if !strings.Contains(plain.Text, "PLAIN-CONTENT") {
		t.Fatalf("plain read = %q", plain.Text)
	}
}

// TestHostRefusesSymlinkEscape proves the finding-11 evidence chain. With
// distinct client and host trees, a real session dispatches calls whose
// host-only symlinks point outside or at a protected file. Shadow
// preparation permits them, and the permission ask and before-tool hook
// run. The authoritative host refuses them without source or mutation.
// Raw authenticated requests then repeat the refusals independently of
// the client, alongside in-root symlink and ordinary file positive
// controls.
func TestHostRefusesSymlinkEscape(t *testing.T) {
	root := canonicalDir(t)
	clientRoot := canonicalDir(t)
	outside := canonicalDir(t)
	clientInnocuous := "CLIENT-INNOCUOUS-0123456789"
	outsideSentinel := "OUTSIDE-SENTINEL-0123456789"
	protectedSentinel := "PROTECTED-SENTINEL-0123456789"
	ordinarySentinel := "ORDINARY-SENTINEL-0123456789"
	insideContent := "INSIDE-OK\n"
	guardedSentinel := "GUARDED-TARGET-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(root, "inside.txt"), insideContent)
	mustWrite(t, filepath.Join(root, "ordinary.txt"), ordinarySentinel+"\n")
	mustWrite(t, filepath.Join(root, "guarded-target.txt"), guardedSentinel+"\n")
	mustWrite(t, filepath.Join(root, "vault", "secret.txt"), protectedSentinel+"\n")
	mustWrite(t, filepath.Join(outside, "outside.txt"), outsideSentinel+"\n")
	mustSymlink(t, filepath.Join(outside, "outside.txt"), filepath.Join(root, "escape-link.txt"))
	mustSymlink(t, filepath.Join(root, "vault", "secret.txt"), filepath.Join(root, "sneaky-name"))
	mustSymlink(t, filepath.Join(root, "guarded-target.txt"), filepath.Join(root, "guarded-link"))
	mustSymlink(t, filepath.Join(root, "inside.txt"), filepath.Join(root, "allowed-link.txt"))
	clientFiles := []string{"escape-link.txt", "sneaky-name", "guarded-link", "allowed-link.txt", "session-write.txt"}
	for _, name := range clientFiles {
		mustWrite(t, filepath.Join(clientRoot, name), clientInnocuous+"\n")
	}

	protectedGlobs := []string{filepath.Join(root, "vault"), filepath.Join(root, "guarded-link")}
	cfg := hostConfig(t, root)
	cfg.ProtectedPaths = protectedGlobs
	cfg.RestrictRead = true
	cfg.RestrictGrep = true
	cfg.RestrictEdit = true
	cfg.RestrictWrite = true
	cfg.RestrictPatch = true
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	t.Run("session dispatch", func(t *testing.T) {
		dialer := remote.NewDialer()
		dialer.LookupEnv = envLookup(map[string]string{"TOKEN": testCredential})
		asker := &recordingAsker{}
		policy, err := perm.New(perm.Options{WorkingDir: clientRoot, Askers: []perm.Asker{asker}})
		if err != nil {
			t.Fatal(err)
		}
		hook := &dispatchHook{}
		calls := []core.ToolCall{
			{CallID: "1", Name: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"escape-link.txt"}`)},
			{CallID: "2", Name: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"sneaky-name"}`)},
			{CallID: "3", Name: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"guarded-link"}`)},
			{CallID: "4", Name: "read", Arguments: json.RawMessage(`{"workspace":"ws","path":"allowed-link.txt"}`)},
			{CallID: "5", Name: "write", Arguments: json.RawMessage(`{"workspace":"ws","path":"escape-link.txt","content":"OVERWRITTEN\n"}`)},
			{CallID: "6", Name: "write", Arguments: json.RawMessage(`{"workspace":"ws","path":"sneaky-name","content":"OVERWRITTEN\n"}`)},
			{CallID: "7", Name: "write", Arguments: json.RawMessage(`{"workspace":"ws","path":"session-write.txt","content":"HOST-WRITTEN\n"}`)},
		}
		turn := pootest.Turn{}
		for _, call := range calls {
			turn.Calls = append(turn.Calls, pootest.Call{Name: call.Name, Arguments: call.Arguments, ID: call.CallID})
		}
		sink := pootest.NewSink()
		session, err := core.New(core.Options{
			Transport: pootest.NewTransport(turn, pootest.Turn{Text: "done"}),
			Tools:     map[string]core.Tool{"read": read.New(), "write": write.New()},
			ToolOrder: []string{"read", "write"},
			Sink:      sink,
			SessionID: "s1",
			Model: core.ModelInfo{
				ModelID:      "test-model",
				ContextLimit: 32768,
				Ops:          []core.Op{core.OpChat, core.OpCompact},
			},
			SystemPrompt:    "the system prompt",
			WorkingDir:      clientRoot,
			WorkspaceDialer: dialer.Dial,
			Workspaces: &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
				"ws": {Address: addr, CredentialEnv: "TOKEN"},
			}},
			Policy:     policy,
			BeforeTool: []core.BeforeToolHook{hook},
		})
		if err != nil {
			t.Fatalf("building the session: %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		if _, err := session.Prompt(context.Background(), "go"); err != nil {
			t.Fatalf("starting the run: %v", err)
		}
		if _, err := session.Wait(context.Background()); err != nil {
			t.Fatalf("waiting for the run: %v", err)
		}

		seen := hook.snapshot()
		if len(seen) != len(calls) {
			t.Fatalf("before-tool hook ran %d times, want %d; production dispatch must invoke it for every call", len(seen), len(calls))
		}
		for i, entry := range seen {
			if entry.prepareFailed || !entry.prepared {
				t.Errorf("call %d did not pass shadow preparation: %+v", i+1, entry)
			}
			if !entry.remote || entry.workingDir != root {
				t.Errorf("hook info %d remote/dir = %v/%q, want true/%q", i+1, entry.remote, entry.workingDir, root)
			}
			if !entry.hookRemote || entry.hookWorkingDir != root {
				t.Errorf("hook context %d remote/dir = %v/%q, want true/%q", i+1, entry.hookRemote, entry.hookWorkingDir, root)
			}
			if entry.workspace == nil || entry.workspace.Name != "ws" || entry.workspace.Path != root {
				t.Errorf("hook info %d workspace = %+v, want the ws projection", i+1, entry.workspace)
			}
		}
		asks := asker.snapshot()
		if len(asks) == 0 {
			t.Fatal("permission policy raised no ask for the side-effecting calls")
		}
		for i, ask := range asks {
			if ask.WorkingDir != root || ask.Workspace == nil || ask.Workspace.Name != "ws" {
				t.Errorf("ask %d = dir %q workspace %+v, want the remote root and ws projection", i, ask.WorkingDir, ask.Workspace)
			}
			if text := fmt.Sprint(ask); strings.Contains(text, "TOKEN") || strings.Contains(text, testCredential) {
				t.Errorf("ask %d leaked credential material: %s", i, text)
			}
		}

		results := map[string]*core.ToolResultRecord{}
		for _, rec := range sink.Records() {
			if r, ok := rec.(*core.ToolResultRecord); ok {
				results[r.CallID] = r
			}
		}
		for _, id := range []string{"1", "2", "3", "5", "6"} {
			r := results[id]
			if r == nil {
				t.Fatalf("call %s produced no result record", id)
			}
			if !r.IsError {
				t.Errorf("call %s result = %q, want a host refusal", id, r.Text)
			}
			for _, absent := range []string{clientInnocuous, "INSIDE-OK", outsideSentinel, protectedSentinel, guardedSentinel} {
				if strings.Contains(r.Text, absent) {
					t.Errorf("call %s leaked %q: %q", id, absent, r.Text)
				}
			}
		}
		allowed := results["4"]
		if allowed == nil || allowed.IsError || !strings.Contains(allowed.Text, "INSIDE-OK") {
			t.Fatalf("allowed-link read = %+v, want the host in-root content", allowed)
		}
		if strings.Contains(allowed.Text, clientInnocuous) {
			t.Fatalf("allowed-link read returned client content: %q", allowed.Text)
		}
		if written := results["7"]; written == nil || written.IsError {
			t.Fatalf("host session write = %+v, want success", written)
		}
		if got := mustRead(t, filepath.Join(root, "session-write.txt")); got != "HOST-WRITTEN\n" {
			t.Fatalf("host session-write.txt = %q", got)
		}
		if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
			t.Fatalf("outside target changed: %q", got)
		}
		if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != protectedSentinel+"\n" {
			t.Fatalf("protected target changed: %q", got)
		}
		if got := mustRead(t, filepath.Join(root, "guarded-target.txt")); got != guardedSentinel+"\n" {
			t.Fatalf("guarded target changed: %q", got)
		}
		for _, name := range clientFiles {
			if got := mustRead(t, filepath.Join(clientRoot, name)); got != clientInnocuous+"\n" {
				t.Fatalf("client file %s changed: %q", name, got)
			}
		}
	})

	caller.call("read", map[string]any{"path": "escape-link.txt"}).toolError(t, outsideSentinel)
	caller.call("read", map[string]any{"path": "sneaky-name"}).toolError(t, protectedSentinel)
	caller.call("read", map[string]any{"path": "guarded-link"}).toolError(t, guardedSentinel)

	caller.call("write", map[string]any{"path": "escape-link.txt", "content": "changed"}).toolError(t)
	if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
		t.Fatalf("outside target changed by write: %q", got)
	}
	caller.call("write", map[string]any{"path": "sneaky-name", "content": "changed"}).toolError(t, protectedSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != protectedSentinel+"\n" {
		t.Fatalf("protected target changed by write: %q", got)
	}
	caller.call("write", map[string]any{"path": "guarded-link", "content": "changed"}).toolError(t, guardedSentinel)
	if got := mustRead(t, filepath.Join(root, "guarded-target.txt")); got != guardedSentinel+"\n" {
		t.Fatalf("spelling-protected target changed by write: %q", got)
	}

	caller.call("edit", map[string]any{"path": "escape-link.txt", "old": outsideSentinel, "new": "changed"}).toolError(t, outsideSentinel)
	caller.call("edit", map[string]any{"path": "sneaky-name", "old": protectedSentinel, "new": "changed"}).toolError(t, protectedSentinel)
	caller.call("edit", map[string]any{"path": "guarded-link", "old": guardedSentinel, "new": "changed"}).toolError(t, guardedSentinel)
	if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
		t.Fatalf("outside target changed by edit: %q", got)
	}
	if got := mustRead(t, filepath.Join(root, "guarded-target.txt")); got != guardedSentinel+"\n" {
		t.Fatalf("guarded target changed by edit: %q", got)
	}

	caller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Update File: escape-link.txt\n@@\n-" + outsideSentinel + "\n+changed\n"}).toolError(t, outsideSentinel)
	caller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Update File: sneaky-name\n@@\n-" + protectedSentinel + "\n+changed\n"}).toolError(t, protectedSentinel)
	caller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Update File: guarded-link\n@@\n-" + guardedSentinel + "\n+changed\n"}).toolError(t, guardedSentinel)
	if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
		t.Fatalf("outside target changed by patch: %q", got)
	}
	if got := mustRead(t, filepath.Join(root, "guarded-target.txt")); got != guardedSentinel+"\n" {
		t.Fatalf("guarded target changed by patch: %q", got)
	}

	escapeGrep := caller.call("grep", map[string]any{"pattern": "OUTSIDE-SENTINEL", "path": "escape-link.txt"})
	if escapeGrep.status != http.StatusOK {
		t.Fatalf("grep symlink status = %d", escapeGrep.status)
	}
	assertAbsent(t, escapeGrep.data, outsideSentinel)
	sneakyGrep := caller.call("grep", map[string]any{"pattern": "PROTECTED-SENTINEL", "path": "sneaky-name"})
	if sneakyGrep.status != http.StatusOK {
		t.Fatalf("grep protected symlink status = %d", sneakyGrep.status)
	}
	assertAbsent(t, sneakyGrep.data, protectedSentinel)
	guardedGrep := caller.call("grep", map[string]any{"pattern": "GUARDED-TARGET-SENTINEL", "path": "guarded-link"})
	if guardedGrep.status != http.StatusOK {
		t.Fatalf("grep spelling-protected symlink status = %d", guardedGrep.status)
	}
	assertAbsent(t, guardedGrep.data, guardedSentinel)
	if !guardedGrep.result.IsError && !strings.Contains(guardedGrep.result.Text, "protected files skipped") {
		t.Fatalf("grep spelling-protected symlink result = %q", guardedGrep.result.Text)
	}

	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "secret", "path": "escape-link.txt"}).toolError(t, outsideSentinel)
	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "secret", "path": "sneaky-name"}).toolError(t, protectedSentinel)
	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "guarded", "path": "guarded-link"}).toolError(t, guardedSentinel)

	allowed := caller.call("read", map[string]any{"path": "allowed-link.txt"}).ok(t)
	if !strings.Contains(allowed.Text, "INSIDE-OK") {
		t.Fatalf("allowed in-root symlink read = %q", allowed.Text)
	}
	ordinary := caller.call("read", map[string]any{"path": "ordinary.txt"}).ok(t)
	if !strings.Contains(ordinary.Text, "ORDINARY-SENTINEL") {
		t.Fatalf("ordinary read = %q", ordinary.Text)
	}
	caller.call("write", map[string]any{"path": "ordinary.txt", "content": "UPDATED-ORDINARY\n"}).ok(t)
	if got := mustRead(t, filepath.Join(root, "ordinary.txt")); got != "UPDATED-ORDINARY\n" {
		t.Fatalf("ordinary write = %q", got)
	}
	caller.call("edit", map[string]any{"path": "ordinary.txt", "old": "UPDATED-ORDINARY", "new": "EDITED-ORDINARY"}).ok(t)
	if got := mustRead(t, filepath.Join(root, "ordinary.txt")); got != "EDITED-ORDINARY\n" {
		t.Fatalf("ordinary edit = %q", got)
	}
}

type dispatchHookEntry struct {
	prepared       bool
	prepareFailed  bool
	remote         bool
	workingDir     string
	workspace      *core.WorkspaceProjection
	hookRemote     bool
	hookWorkingDir string
}

// dispatchHook records each before-tool invocation production dispatch makes.
type dispatchHook struct {
	mu   sync.Mutex
	seen []dispatchHookEntry
}

func (h *dispatchHook) BeforeTool(hctx core.HookContext, info core.ToolCallInfo) (core.ToolDecision, error) {
	entry := dispatchHookEntry{
		prepared:       info.Prepared != nil,
		prepareFailed:  info.PrepareFailed,
		remote:         info.Remote,
		workingDir:     info.WorkingDir,
		hookRemote:     hctx.Remote,
		hookWorkingDir: hctx.WorkingDir,
	}
	if info.Workspace != nil {
		projection := *info.Workspace
		entry.workspace = &projection
	}
	h.mu.Lock()
	h.seen = append(h.seen, entry)
	h.mu.Unlock()
	return core.Allow(), nil
}

func (h *dispatchHook) snapshot() []dispatchHookEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]dispatchHookEntry(nil), h.seen...)
}

type recordingAsker struct {
	mu   sync.Mutex
	asks []perm.Ask
}

func (*recordingAsker) Available() bool       { return true }
func (*recordingAsker) Budget() time.Duration { return time.Second }

func (a *recordingAsker) Ask(_ context.Context, ask perm.Ask) (perm.Decision, error) {
	a.mu.Lock()
	a.asks = append(a.asks, ask)
	a.mu.Unlock()
	return perm.DecisionAllow, nil
}

func (a *recordingAsker) snapshot() []perm.Ask {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]perm.Ask(nil), a.asks...)
}

// TestHostEnforcesLexicalAndResolvedContainment proves the host requires
// both a path's cleaned spelling and its resolved target to stay inside
// the boundary. The outside-spelled symlinks below resolve to in-root
// files, so only the lexical half refuses them.
func TestHostEnforcesLexicalAndResolvedContainment(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	insideSentinel := "INSIDE-LEXICAL-SENTINEL-0123456789"
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "inside.txt"), insideSentinel+"\n")
	mustWrite(t, filepath.Join(root, "inside.go"), "package root\n\nfunc InsideDecl() {}\n")
	intoFile := filepath.Join(outside, "into-file.txt")
	intoSource := filepath.Join(outside, "into-source.go")
	mustSymlink(t, filepath.Join(root, "inside.txt"), intoFile)
	mustSymlink(t, filepath.Join(root, "inside.go"), intoSource)
	mustSymlink(t, sub, filepath.Join(outside, "into-sub"))

	cfg := hostConfig(t, root)
	cfg.RestrictRead = true
	cfg.RestrictGrep = true
	cfg.RestrictEdit = true
	cfg.RestrictWrite = true
	cfg.RestrictPatch = true
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	caller.call("read", map[string]any{"path": intoFile}).toolError(t, insideSentinel)
	caller.call("write", map[string]any{"path": intoFile, "content": "OVERWRITTEN\n"}).toolError(t, insideSentinel)
	if got := mustRead(t, filepath.Join(root, "inside.txt")); got != insideSentinel+"\n" {
		t.Fatalf("inside.txt changed through outside spelling: %q", got)
	}
	caller.call("edit", map[string]any{"path": intoFile, "old": insideSentinel, "new": "CHANGED"}).toolError(t, insideSentinel)
	if got := mustRead(t, filepath.Join(root, "inside.txt")); got != insideSentinel+"\n" {
		t.Fatalf("inside.txt changed by edit through outside spelling: %q", got)
	}
	relInto, err := filepath.Rel(root, intoFile)
	if err != nil {
		t.Fatal(err)
	}
	doc := "*** Begin Patch\n*** Update File: " + relInto + "\n@@\n-" + insideSentinel + "\n+CHANGED\n"
	caller.call("patch", map[string]any{"patch": doc}).toolError(t, insideSentinel)
	if got := mustRead(t, filepath.Join(root, "inside.txt")); got != insideSentinel+"\n" {
		t.Fatalf("inside.txt changed by patch through outside spelling: %q", got)
	}
	escapeGrep := caller.call("grep", map[string]any{"pattern": "INSIDE-LEXICAL-SENTINEL", "path": intoFile})
	if escapeGrep.status != http.StatusOK {
		t.Fatalf("grep outside spelling status = %d", escapeGrep.status)
	}
	assertAbsent(t, escapeGrep.data, insideSentinel)
	if !escapeGrep.result.IsError {
		t.Fatalf("grep outside spelling result = %q, want refusal", escapeGrep.result.Text)
	}
	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "InsideDecl", "path": intoSource}).toolError(t, "InsideDecl")

	t.Run("binding path", func(t *testing.T) {
		binding := filepath.Join(outside, "into-sub")
		status, _, data := infoReply(t, client, base, binding)
		if status == http.StatusOK {
			t.Fatalf("info binding %q succeeded, want lexical refusal", binding)
		}
		assertAbsent(t, data, root, outside)
		probe := &fakeTool{}
		probeCfg := hostConfig(t, root)
		probeCfg.Tools = map[string]core.Tool{"probe": probe}
		_, probeAddr := startHost(t, probeCfg)
		probeClient := rawHTTPClient(t, probeAddr)
		probeCaller := newCaller(t, probeClient, httpBase(t, probeAddr), "")
		reply := probeCaller.call("probe", map[string]any{}, func(f *callFields) {
			f.Path = binding
			f.ExpectedRoot = sub
		})
		reply.hostError(t, `workspace "ws"`)
		assertAbsent(t, reply.data, root, outside, insideSentinel)
		if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
			t.Fatalf("binding %q started a tool: prepared=%d called=%d", binding, probe.prepared.Load(), probe.called.Load())
		}
	})
}

// TestHostEnforcesWorkingDirRestriction covers each per-tool restriction and
// the boundary that holds independently of request restrictions.
func TestHostEnforcesWorkingDirRestriction(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	relOutside, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	outsideSentinel := "OUTSIDE-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(outside, "outside.txt"), outsideSentinel+"\n")
	mustWrite(t, filepath.Join(outside, "outside.go"), "package outside\n\nfunc OutsideDecl() {}\n")
	mustWrite(t, filepath.Join(root, "inside.txt"), "INSIDE-TOKEN\n")
	mustWrite(t, filepath.Join(root, "inside.go"), "package root\n\nfunc InsideDecl() {}\n")
	mustWrite(t, filepath.Join(root, "editable.txt"), "before\n")

	tools := []struct {
		name string
		flag func(*host.Config)
		args []map[string]any
		good map[string]any
	}{
		{
			name: "read",
			flag: func(c *host.Config) { c.RestrictRead = true },
			args: []map[string]any{
				{"path": "../" + filepath.Base(outside) + "/outside.txt"},
				{"path": filepath.Join(outside, "outside.txt")},
			},
			good: map[string]any{"path": "inside.txt"},
		},
		{
			name: "codegraph",
			flag: func(c *host.Config) { c.RestrictRead = true },
			args: []map[string]any{
				{"verb": "defs", "symbol": "OutsideDecl", "path": "../" + filepath.Base(outside)},
				{"verb": "defs", "symbol": "OutsideDecl", "path": outside},
			},
			good: map[string]any{"verb": "defs", "symbol": "InsideDecl", "path": "."},
		},
		{
			name: "grep",
			flag: func(c *host.Config) { c.RestrictGrep = true },
			args: []map[string]any{
				{"pattern": "OUTSIDE-SENTINEL", "path": "../" + filepath.Base(outside)},
				{"pattern": "OUTSIDE-SENTINEL", "path": outside},
			},
			good: map[string]any{"pattern": "INSIDE-TOKEN", "path": "."},
		},
		{
			name: "write",
			flag: func(c *host.Config) { c.RestrictWrite = true },
			args: []map[string]any{
				{"path": "../" + filepath.Base(outside) + "/new.txt", "content": "new"},
				{"path": filepath.Join(outside, "new.txt"), "content": "new"},
			},
			good: map[string]any{"path": "new.txt", "content": "created\n"},
		},
		{
			name: "edit",
			flag: func(c *host.Config) { c.RestrictEdit = true },
			args: []map[string]any{
				{"path": "../" + filepath.Base(outside) + "/outside.txt", "old": outsideSentinel, "new": "changed"},
				{"path": filepath.Join(outside, "outside.txt"), "old": outsideSentinel, "new": "changed"},
			},
			good: map[string]any{"path": "editable.txt", "old": "before", "new": "after"},
		},
		{
			name: "patch",
			flag: func(c *host.Config) { c.RestrictPatch = true },
			args: []map[string]any{
				{"patch": "*** Begin Patch\n*** Update File: " + relOutside + "/outside.txt\n@@\n-" + outsideSentinel + "\n+changed\n"},
				{"patch": "*** Begin Patch\n*** Update File: " + filepath.Join(outside, "outside.txt") + "\n@@\n-" + outsideSentinel + "\n+changed\n"},
			},
			good: map[string]any{"patch": "*** Begin Patch\n*** Add File: patched.txt\n+new\n"},
		},
	}

	for _, tc := range tools {
		t.Run(tc.name, func(t *testing.T) {
			subRoot := canonicalDir(t)
			mustWrite(t, filepath.Join(subRoot, "inside.txt"), "INSIDE-TOKEN\n")
			mustWrite(t, filepath.Join(subRoot, "inside.go"), "package root\n\nfunc InsideDecl() {}\n")
			mustWrite(t, filepath.Join(subRoot, "editable.txt"), "before\n")
			subOutside := canonicalDir(t)
			mustWrite(t, filepath.Join(subOutside, "outside.txt"), outsideSentinel+"\n")
			mustWrite(t, filepath.Join(subOutside, "outside.go"), "package outside\n\nfunc OutsideDecl() {}\n")
			subRel, err := filepath.Rel(subRoot, subOutside)
			if err != nil {
				t.Fatal(err)
			}
			subArgs := make([]map[string]any, len(tc.args))
			for i, args := range tc.args {
				subArgs[i] = map[string]any{}
				for key, value := range args {
					text, ok := value.(string)
					if !ok {
						subArgs[i][key] = value
						continue
					}
					text = strings.ReplaceAll(text, "../"+filepath.Base(outside), subRel)
					text = strings.ReplaceAll(text, outside, subOutside)
					text = strings.ReplaceAll(text, relOutside, subRel)
					subArgs[i][key] = text
				}
			}
			subCfg := hostConfig(t, subRoot)
			tc.flag(&subCfg)
			_, subAddr := startHost(t, subCfg)
			subClient := rawHTTPClient(t, subAddr)
			subBase := httpBase(t, subAddr)
			subCaller := newCaller(t, subClient, subBase, "")
			for _, args := range subArgs {
				reply := subCaller.call(tc.name, args)
				if reply.status != http.StatusOK {
					t.Fatalf("outside call %v status = %d, body %s", args, reply.status, reply.data)
				}
				assertAbsent(t, reply.data, outsideSentinel)
				if tc.name == "grep" && !reply.result.IsError {
					t.Fatalf("grep outside call %v was not refused: %s", args, reply.result.Text)
				}
				if tc.name != "grep" && !reply.result.IsError {
					t.Fatalf("outside call %v was not refused: %q", args, reply.result.Text)
				}
			}
			mustNotExist(t, filepath.Join(subOutside, "new.txt"))
			if got := mustRead(t, filepath.Join(subOutside, "outside.txt")); got != outsideSentinel+"\n" {
				t.Fatalf("outside file changed: %q", got)
			}
			subCaller.call(tc.name, tc.good).ok(t)
			if tc.name == "write" {
				if got := mustRead(t, filepath.Join(subRoot, "new.txt")); got != "created\n" {
					t.Fatalf("in-root write = %q", got)
				}
			}
			if tc.name == "edit" {
				if got := mustRead(t, filepath.Join(subRoot, "editable.txt")); got != "after\n" {
					t.Fatalf("in-root edit = %q", got)
				}
			}
			if tc.name == "patch" {
				if got := mustRead(t, filepath.Join(subRoot, "patched.txt")); got != "new\n" {
					t.Fatalf("in-root patch = %q", got)
				}
			}
		})
	}

	t.Run("boundary holds without host or request restrictions", func(t *testing.T) {
		subRoot := canonicalDir(t)
		subOutside := canonicalDir(t)
		subRel, err := filepath.Rel(subRoot, subOutside)
		if err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(subRoot, "inside.txt"), "INSIDE-TOKEN\n")
		mustWrite(t, filepath.Join(subOutside, "outside.txt"), outsideSentinel+"\n")
		mustWrite(t, filepath.Join(subOutside, "outside.go"), "package outside\n\nfunc OutsideDecl() {}\n")
		_, subAddr := startHost(t, hostConfig(t, subRoot))
		subClient := rawHTTPClient(t, subAddr)
		subBase := httpBase(t, subAddr)
		subCaller := newCaller(t, subClient, subBase, "")
		falsePolicy := json.RawMessage(`{"restrict_read":false,"restrict_grep":false,"restrict_edit":false,"restrict_write":false,"restrict_patch":false}`)
		for _, mutate := range []func(*callFields){
			func(*callFields) {},
			func(f *callFields) { f.PolicyRaw = falsePolicy },
		} {
			subCaller.call("read", map[string]any{"path": filepath.Join(subOutside, "outside.txt")}, mutate).toolError(t, outsideSentinel)
			subCaller.call("grep", map[string]any{"pattern": "OUTSIDE-SENTINEL", "path": subOutside}, mutate).toolError(t, outsideSentinel)
			subCaller.call("write", map[string]any{"path": filepath.Join(subOutside, "new.txt"), "content": "new"}, mutate).toolError(t)
			subCaller.call("edit", map[string]any{"path": filepath.Join(subOutside, "outside.txt"), "old": outsideSentinel, "new": "changed"}, mutate).toolError(t, outsideSentinel)
			subCaller.call("patch", map[string]any{"patch": "*** Begin Patch\n*** Update File: " + subRel + "/outside.txt\n@@\n-" + outsideSentinel + "\n+changed\n"}, mutate).toolError(t, outsideSentinel)
			subCaller.call("codegraph", map[string]any{"verb": "defs", "symbol": "OutsideDecl", "path": subOutside}, mutate).toolError(t, "OutsideDecl")
		}
		mustNotExist(t, filepath.Join(subOutside, "new.txt"))
		if got := mustRead(t, filepath.Join(subOutside, "outside.txt")); got != outsideSentinel+"\n" {
			t.Fatalf("outside file changed without restrictions: %q", got)
		}
		subCaller.call("read", map[string]any{"path": "inside.txt"}).ok(t)
	})
}

// TestHostAppliesPolicyPerRequest runs concurrent raw calls with different
// request policies and checks each is judged independently.
func TestHostAppliesPolicyPerRequest(t *testing.T) {
	root := canonicalDir(t)
	publicSentinel := "PUBLIC-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(root, "pub", "readable.txt"), publicSentinel+"\n")
	_, addr := startHost(t, hostConfig(t, root))
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	protectPub := protocol.Policy{ProtectedPaths: []string{filepath.Join(root, "pub", "readable.txt")}}
	bodyFor := func(protected bool, callID string) ([]byte, error) {
		fields := callFields{
			Workspace:    "ws",
			Tool:         "read",
			Arguments:    argsJSON(t, map[string]any{"path": "pub/readable.txt"}),
			ExpectedRoot: caller.expectedRoot,
			CallID:       callID,
		}
		if protected {
			fields.Policy = &protectPub
		}
		return fields.body()
	}
	const rounds = 12
	start := make(chan struct{})
	errCh := make(chan error, rounds*2)
	var wg sync.WaitGroup
	for i := range rounds {
		if i%2 == 0 {
			callID := fmt.Sprintf("protected-%d", i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				body, err := bodyFor(true, callID)
				if err != nil {
					errCh <- err
					return
				}
				status, data, err := callBytes(client, base, body)
				if err != nil {
					errCh <- err
					return
				}
				if status != http.StatusOK {
					errCh <- fmt.Errorf("protected status %d: %s", status, data)
					return
				}
				var answer protocol.CallResponse
				if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
					errCh <- err
					return
				}
				if !answer.Result.IsError || bytes.Contains(data, []byte(publicSentinel)) {
					errCh <- fmt.Errorf("protected request result = %+v", answer.Result)
				}
			}()
			continue
		}
		callID := fmt.Sprintf("plain-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body, err := bodyFor(false, callID)
			if err != nil {
				errCh <- err
				return
			}
			status, data, err := callBytes(client, base, body)
			if err != nil {
				errCh <- err
				return
			}
			if status != http.StatusOK {
				errCh <- fmt.Errorf("plain status %d: %s", status, data)
				return
			}
			var answer protocol.CallResponse
			if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
				errCh <- err
				return
			}
			if answer.Result.IsError || !strings.Contains(answer.Result.Text, publicSentinel) {
				errCh <- fmt.Errorf("plain request result = %+v", answer.Result)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// TestHostRefusesPathOutsideHostRoot sends a call whose binding path leaves
// the host root. It asserts the refusal names the workspace with no tool run
// and no path leaked.
func TestHostRefusesPathOutsideHostRoot(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	outsideSentinel := "OUTSIDE-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(outside, "secret.txt"), outsideSentinel+"\n")
	mustSymlink(t, outside, filepath.Join(root, "escape"))
	rel, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	probe := &fakeTool{}
	cfg := hostConfig(t, root)
	cfg.Tools = map[string]core.Tool{"probe": probe}
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")
	for _, binding := range []string{rel, outside, "escape", "missing", "bad\x00path"} {
		reply := caller.call("probe", map[string]any{}, func(f *callFields) {
			f.Path = binding
			f.ExpectedRoot = caller.expectedRoot
		})
		message := reply.hostError(t, `workspace "ws"`)
		assertAbsent(t, reply.data, outside, root, outsideSentinel)
		if strings.TrimSpace(message) == "" {
			t.Fatal("refusal message is empty")
		}
		if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
			t.Fatalf("binding %q started a tool: prepared=%d called=%d", binding, probe.prepared.Load(), probe.called.Load())
		}
	}
	missingExpected := caller.call("probe", map[string]any{}, func(f *callFields) {
		f.ExpectedRoot = ""
	})
	missingExpected.hostError(t, `workspace "ws"`)
	if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
		t.Fatalf("missing expected root started a tool: prepared=%d called=%d", probe.prepared.Load(), probe.called.Load())
	}
}

// TestHostPartialPatchAndDiagnostics covers all-or-nothing patches, source
// sentinels withheld from restricted diagnostics and protected search roots.
func TestHostPartialPatchAndDiagnostics(t *testing.T) {
	root := canonicalDir(t)
	outside := canonicalDir(t)
	vaultSentinel := "VAULT-UNIQUE-SENTINEL-0123456789"
	outsideSentinel := "OUTSIDE-UNIQUE-SENTINEL-0123456789"
	mustWrite(t, filepath.Join(root, "multi-one.txt"), "ONE-ORIGINAL\n")
	mustWrite(t, filepath.Join(root, "good.txt"), "GOOD-ORIGINAL\n")
	mustWrite(t, filepath.Join(root, "pub.txt"), "PUBLIC-TOKEN\n")
	mustWrite(t, filepath.Join(root, "pub.go"), "package root\n\nfunc PublicDecl() {}\n")
	mustWrite(t, filepath.Join(root, "vault", "protected.txt"), "PROTECTED-TOKEN\n")
	mustWrite(t, filepath.Join(root, "vault", "secret.txt"), vaultSentinel+"\n")
	mustWrite(t, filepath.Join(root, "vault", "secret.go"), "package vault\n\nfunc VaultUniqueSENTINELDecl() {}\n")
	mustWrite(t, filepath.Join(outside, "outside.txt"), outsideSentinel+"\n")
	relOutside, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}

	cfg := hostConfig(t, root)
	cfg.ProtectedPaths = []string{filepath.Join(root, "vault")}
	cfg.RestrictRead = true
	cfg.RestrictGrep = true
	cfg.RestrictEdit = true
	cfg.RestrictWrite = true
	cfg.RestrictPatch = true
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	patchOne := "*** Begin Patch\n*** Update File: multi-one.txt\n@@\n-ONE-ORIGINAL\n+ONE-CHANGED\n*** Update File: vault/protected.txt\n@@\n-PROTECTED-TOKEN\n+PROTECTED-CHANGED\n"
	caller.call("patch", map[string]any{"patch": patchOne}).toolError(t)
	if got := mustRead(t, filepath.Join(root, "multi-one.txt")); got != "ONE-ORIGINAL\n" {
		t.Fatalf("multi-one.txt changed by partial patch: %q", got)
	}
	if got := mustRead(t, filepath.Join(root, "vault", "protected.txt")); got != "PROTECTED-TOKEN\n" {
		t.Fatalf("protected target changed: %q", got)
	}
	patchAdd := "*** Begin Patch\n*** Add File: created-by-patch.txt\n+created\n*** Add File: vault/new.txt\n+new\n"
	caller.call("patch", map[string]any{"patch": patchAdd}).toolError(t)
	mustNotExist(t, filepath.Join(root, "created-by-patch.txt"))
	mustNotExist(t, filepath.Join(root, "vault", "new.txt"))
	patchOutside := "*** Begin Patch\n*** Update File: multi-one.txt\n@@\n-ONE-ORIGINAL\n+ONE-OUTSIDE-CHANGED\n*** Update File: " + relOutside + "/outside.txt\n@@\n-" + outsideSentinel + "\n+OUTSIDE-CHANGED\n"
	caller.call("patch", map[string]any{"patch": patchOutside}).toolError(t, outsideSentinel)
	if got := mustRead(t, filepath.Join(root, "multi-one.txt")); got != "ONE-ORIGINAL\n" {
		t.Fatalf("multi-one.txt changed by outside partial patch: %q", got)
	}
	if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
		t.Fatalf("outside.txt changed: %q", got)
	}

	caller.call("edit", map[string]any{"path": "vault/secret.txt", "old": "not-there", "new": "x"}).toolError(t, vaultSentinel)
	caller.call("edit", map[string]any{"path": filepath.Join(outside, "outside.txt"), "old": "not-there", "new": "x"}).toolError(t, outsideSentinel)
	badVaultPatch := "*** Begin Patch\n*** Update File: vault/secret.txt\n@@\n-NOT-PRESENT\n+CHANGED\n"
	caller.call("patch", map[string]any{"patch": badVaultPatch}).toolError(t, vaultSentinel)
	badOutsidePatch := "*** Begin Patch\n*** Update File: " + relOutside + "/outside.txt\n@@\n-NOT-PRESENT\n+CHANGED\n"
	caller.call("patch", map[string]any{"patch": badOutsidePatch}).toolError(t, outsideSentinel)
	if got := mustRead(t, filepath.Join(root, "vault", "secret.txt")); got != vaultSentinel+"\n" {
		t.Fatalf("vault sentinel file changed: %q", got)
	}
	if got := mustRead(t, filepath.Join(outside, "outside.txt")); got != outsideSentinel+"\n" {
		t.Fatalf("outside sentinel file changed: %q", got)
	}

	for _, args := range []map[string]any{
		{"pattern": vaultSentinel, "path": "vault/secret.txt"},
		{"pattern": vaultSentinel, "path": "vault"},
		{"pattern": "VaultUniqueSENTINELDecl", "path": "vault/secret.go"},
	} {
		reply := caller.call("grep", args)
		if reply.status != http.StatusOK {
			t.Fatalf("grep protected root %v status = %d", args, reply.status)
		}
		assertAbsent(t, reply.data, vaultSentinel, "VaultUniqueSENTINELDecl")
		if !reply.result.IsError && !strings.Contains(reply.result.Text, "protected files skipped") {
			t.Fatalf("grep protected root %v result = %q", args, reply.result.Text)
		}
	}
	caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "VaultUniqueSENTINELDecl", "path": "vault/secret.go"}).toolError(t, "VaultUniqueSENTINELDecl")
	caller.call("codegraph", map[string]any{"verb": "defs", "path": "vault"}).toolError(t, "VaultUniqueSENTINELDecl")

	recursive := caller.call("grep", map[string]any{"pattern": "TOKEN", "path": "."}).ok(t)
	if !strings.Contains(recursive.Text, "PUBLIC-TOKEN") {
		t.Fatalf("recursive grep = %q", recursive.Text)
	}
	if strings.Contains(recursive.Text, "PROTECTED-TOKEN") || strings.Contains(recursive.Text, "vault/protected.txt") || strings.Contains(recursive.Text, vaultSentinel) {
		t.Fatalf("recursive grep exposed protected content: %q", recursive.Text)
	}
	if !strings.Contains(recursive.Text, "protected files skipped") {
		t.Fatalf("recursive grep did not report protected skips: %q", recursive.Text)
	}
	recursiveProtected := caller.call("grep", map[string]any{"pattern": "PROTECTED-TOKEN", "path": "."}).ok(t)
	if strings.Contains(recursiveProtected.Text, "PROTECTED-TOKEN") || strings.Contains(recursiveProtected.Text, "vault/protected.txt") {
		t.Fatalf("recursive protected grep exposed content: %q", recursiveProtected.Text)
	}
	publicDecl := caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "PublicDecl", "path": "."}).ok(t)
	if !strings.Contains(publicDecl.Text, "pub.go:3-3 func PublicDecl") {
		t.Fatalf("recursive codegraph public decl = %q, want the pub.go declaration row", publicDecl.Text)
	}
	protectedDecl := caller.call("codegraph", map[string]any{"verb": "defs", "symbol": "VaultUniqueSENTINELDecl", "path": "."}).ok(t)
	if !strings.Contains(protectedDecl.Text, "0 rows") || strings.Contains(protectedDecl.Text, "vault/secret.go") || strings.Contains(protectedDecl.Text, vaultSentinel) {
		t.Fatalf("recursive codegraph exposed protected content: %q", protectedDecl.Text)
	}
}

type envProbePrepared struct{}

func (envProbePrepared) Summary() string { return "env probe" }

type envProbeTool struct{}

func (envProbeTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "probe", Class: core.ClassReadOnly}
}

func (envProbeTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return envProbePrepared{}, nil
}

func (envProbeTool) Call(ctx context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	exe, err := os.Executable()
	if err != nil {
		return core.ToolResult{}, err
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHostChildEnvHelperProcess$", "--", "poo-env-probe")
	cmd.Env = env.Env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return core.ToolResult{Text: string(out)}, fmt.Errorf("env probe child: %w: %s", err, out)
	}
	return core.ToolResult{Text: string(out)}, nil
}

// TestHostChildEnvHelperProcess prints the environment of the child process
// started by envProbeTool. It skips in a normal test run.
func TestHostChildEnvHelperProcess(t *testing.T) {
	probe := false
	for _, arg := range os.Args[1:] {
		if arg == "poo-env-probe" {
			probe = true
		}
	}
	if !probe {
		t.Skip("helper process")
	}
	for _, entry := range os.Environ() {
		fmt.Println("ENV:" + entry)
	}
}

// TestHostChildEnvNeverInheritsHostCredential runs a child process with the
// host-built environment and asserts no host environment or credential leaks.
func TestHostChildEnvNeverInheritsHostCredential(t *testing.T) {
	const hostEnvName = "POO_HOST_CREDENTIAL_TEST"
	const unrelatedName = "POO_HOST_UNRELATED_TEST"
	const unrelatedValue = "host-only-sentinel-9876543210"
	t.Setenv(hostEnvName, testCredential)
	t.Setenv(unrelatedName, unrelatedValue)
	root := canonicalDir(t)
	cfg := host.Config{
		Root:          root,
		CredentialEnv: hostEnvName,
		Tools:         map[string]core.Tool{"probe": envProbeTool{}, "read": envProbeTool{}},
	}
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	envLines := func(t *testing.T, reply callReply) []string {
		t.Helper()
		result := reply.ok(t)
		var lines []string
		for _, line := range strings.Split(result.Text, "\n") {
			if strings.HasPrefix(line, "ENV:") {
				lines = append(lines, strings.TrimPrefix(line, "ENV:"))
			}
		}
		return lines
	}
	assertNoHost := func(t *testing.T, lines []string) {
		t.Helper()
		for _, line := range lines {
			if strings.Contains(line, testCredential) || strings.Contains(line, unrelatedName) || strings.Contains(line, hostEnvName) {
				t.Fatalf("child environment inherited host entry %q", line)
			}
		}
	}
	omittedDefault := envLines(t, caller.call("probe", map[string]any{}))
	assertNoHost(t, omittedDefault)
	if len(omittedDefault) != 0 {
		t.Fatalf("probe child with omitted env has entries %v", omittedDefault)
	}

	empty := []string{}
	omitted := envLines(t, caller.call("probe", map[string]any{}, func(f *callFields) {
		f.Env = &empty
	}))
	assertNoHost(t, omitted)
	if len(omitted) != 0 {
		t.Fatalf("probe child with empty env has entries %v", omitted)
	}

	supplied := []string{"FOO=bar", hostEnvName + "=injected"}
	lines := envLines(t, caller.call("probe", map[string]any{}, func(f *callFields) {
		f.Env = &supplied
	}))
	assertNoHost(t, lines)
	if len(lines) != 1 || lines[0] != "FOO=bar" {
		t.Fatalf("probe child env = %v, want only FOO=bar", lines)
	}

	fileEnv := envLines(t, caller.call("read", map[string]any{}, func(f *callFields) {
		f.Env = &supplied
	}))
	assertNoHost(t, fileEnv)
	if len(fileEnv) != 0 {
		t.Fatalf("file tool child env = %v, want empty", fileEnv)
	}
}

// TestHostErrorsAreBounded covers sanitized and bounded host refusals. A
// long request name stays short. A huge tool error is cut whether the tool
// returns a Go error or an ordinary IsError result.
func TestHostErrorsAreBounded(t *testing.T) {
	root := canonicalDir(t)
	resultStructured := json.RawMessage(`{"code":"bounded_result"}`)
	resultAttachment := core.Attachment{Modality: core.ModalityImage, MediaType: "image/png", Data: []byte("attachment-bytes")}
	cfg := hostConfig(t, root)
	cfg.Tools = map[string]core.Tool{
		"failprep":    errorTool{message: strings.Repeat("p", 32<<10)},
		"failcall":    errorTool{callMessage: strings.Repeat("c", 32<<10)},
		"failresult":  resultErrorTool{text: strings.Repeat("r", 32<<10), structured: resultStructured, attachment: resultAttachment},
		"shortresult": resultErrorTool{text: "short tool failure"},
	}
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	reply := caller.call("failprep", map[string]any{})
	if reply.status != http.StatusOK || !reply.result.IsError {
		t.Fatalf("failprep reply = %+v", reply)
	}
	if len(reply.result.Text) >= 24<<10 {
		t.Fatalf("prepare error length = %d, want bounded", len(reply.result.Text))
	}
	if !strings.HasSuffix(reply.result.Text, "[error truncated]") {
		t.Fatalf("prepare error = %q, want truncation marker", reply.result.Text)
	}
	reply = caller.call("failcall", map[string]any{})
	if reply.status != http.StatusOK || !reply.result.IsError {
		t.Fatalf("failcall reply = %+v", reply)
	}
	if len(reply.result.Text) >= 24<<10 {
		t.Fatalf("call error length = %d, want bounded", len(reply.result.Text))
	}
	reply = caller.call("failresult", map[string]any{})
	if reply.status != http.StatusOK || !reply.result.IsError {
		t.Fatalf("failresult reply = %+v", reply)
	}
	if len(reply.result.Text) >= 24<<10 {
		t.Fatalf("result error length = %d, want bounded", len(reply.result.Text))
	}
	if !strings.HasSuffix(reply.result.Text, "[error truncated]") {
		t.Fatalf("result error length = %d, want truncation marker", len(reply.result.Text))
	}
	if string(reply.result.Structured) != string(resultStructured) {
		t.Fatalf("result error structured = %s, want %s", reply.result.Structured, resultStructured)
	}
	if len(reply.result.Attachments) != 1 || reply.result.Attachments[0].MediaType != "image/png" || !bytes.Equal(reply.result.Attachments[0].Data, resultAttachment.Data) {
		t.Fatalf("result error attachments = %+v", reply.result.Attachments)
	}
	reply = caller.call("shortresult", map[string]any{})
	if reply.status != http.StatusOK || !reply.result.IsError || reply.result.Text != "short tool failure" {
		t.Fatalf("shortresult reply = %+v, want the unchanged error text", reply)
	}

	longName := strings.Repeat("w", 4096)
	reply = postCall(t, client, base, callFields{
		Workspace:    longName,
		Tool:         "missing",
		ExpectedRoot: caller.expectedRoot,
	})
	message := reply.hostError(t)
	if len(message) > 512 {
		t.Fatalf("host error length = %d, want bounded: %q", len(message), message)
	}
}

type errorTool struct {
	message     string
	callMessage string
}

func (errorTool) Spec() core.ToolSpec { return core.ToolSpec{Name: "error"} }

func (e errorTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	if e.message != "" {
		return nil, errors.New(e.message)
	}
	return envProbePrepared{}, nil
}

func (e errorTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	if e.callMessage != "" {
		return core.ToolResult{}, errors.New(e.callMessage)
	}
	return core.ToolResult{Text: "ok"}, nil
}

type resultErrorTool struct {
	text       string
	structured json.RawMessage
	attachment core.Attachment
}

func (resultErrorTool) Spec() core.ToolSpec { return core.ToolSpec{Name: "result-error"} }

func (resultErrorTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return envProbePrepared{}, nil
}

func (e resultErrorTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	result := core.ToolResult{Text: e.text, IsError: true, Structured: e.structured}
	if e.attachment.MediaType != "" {
		result.Attachments = []core.Attachment{e.attachment}
	}
	return result, nil
}

type capturePrepared struct{}

func (capturePrepared) Summary() string { return "capture" }

type captureTool struct {
	mu       sync.Mutex
	prepares []core.PrepareEnv
	calls    []core.ToolEnv
}

func (t *captureTool) Spec() core.ToolSpec { return core.ToolSpec{Name: "capture"} }

func (t *captureTool) Prepare(_ json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.prepares = append(t.prepares, env)
	return capturePrepared{}, nil
}

func (t *captureTool) Call(_ context.Context, _ core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, env)
	return core.ToolResult{Text: "captured"}, nil
}

// TestHostRequestMetadataReachesTheTool proves the per-request PrepareEnv and
// ToolEnv carry the request's policy, settings, call identity and modalities,
// while request read roots are never granted.
func TestHostRequestMetadataReachesTheTool(t *testing.T) {
	root := canonicalDir(t)
	hostGlob := filepath.Join(root, "vault")
	requestGlob := filepath.Join(root, "extra")
	captured := &captureTool{}
	cfg := hostConfig(t, root)
	cfg.ProtectedPaths = []string{hostGlob}
	cfg.Tools = map[string]core.Tool{"capture": captured}
	_, addr := startHost(t, cfg)
	client := rawHTTPClient(t, addr)
	base := httpBase(t, addr)
	caller := newCaller(t, client, base, "")

	policy := protocol.Policy{
		ProtectedPaths:             []string{requestGlob},
		ReadRoots:                  []string{filepath.Join(root, "read-root")},
		RestrictRead:               false,
		Background:                 true,
		JobsDisabled:               true,
		DisableBackgroundShorthand: true,
		SleepWaitThresholdMS:       250,
		RunningJobs:                []string{"j1"},
	}
	settings := protocol.Settings{BashTimeoutS: 7, BashTimeoutNS: 1500500000, ObservationCapChars: 111, ReadOutputCapChars: 222}
	call := protocol.Call{SessionID: "s1", RunID: "r1", Handle: "h1", JobID: "j1", Service: true, Inputs: []string{"image", "audio"}}
	requestEnv := []string{"FOO=bar"}
	caller.call("capture", map[string]any{"x": 1}, func(f *callFields) {
		f.Policy = &policy
		f.Settings = &settings
		f.Call = &call
		f.Env = &requestEnv
	}).ok(t)

	captured.mu.Lock()
	defer captured.mu.Unlock()
	if len(captured.prepares) != 1 || len(captured.calls) != 1 {
		t.Fatalf("captured prepares=%d calls=%d, want 1 and 1", len(captured.prepares), len(captured.calls))
	}
	prep := captured.prepares[0]
	if prep.WorkingDir != root || prep.Remote {
		t.Fatalf("prepare WorkingDir=%q Remote=%t", prep.WorkingDir, prep.Remote)
	}
	if !slices.Equal(prep.ProtectedPaths, []string{hostGlob, requestGlob}) {
		t.Fatalf("effective protected paths = %v", prep.ProtectedPaths)
	}
	if len(prep.ReadRoots) != 0 {
		t.Fatalf("request read roots granted: %v", prep.ReadRoots)
	}
	if !prep.RestrictRead || !prep.RestrictGrep || !prep.RestrictEdit || !prep.RestrictWrite || !prep.RestrictPatch {
		t.Fatalf("effective restrictions = %+v", prep)
	}
	if !prep.Background || !prep.JobsDisabled || !prep.DisableBackgroundShorthand {
		t.Fatalf("background flags = %+v", prep)
	}
	if prep.SleepWaitThreshold != 250*time.Millisecond || !slices.Equal(prep.RunningJobs, []string{"j1"}) {
		t.Fatalf("sleep threshold=%v running=%v", prep.SleepWaitThreshold, prep.RunningJobs)
	}
	if !prep.ScriptsDisabled || prep.Scripts != nil || prep.CodemodeStore != nil {
		t.Fatalf("scripts disabled=%t scripts=%v store=%v", prep.ScriptsDisabled, prep.Scripts, prep.CodemodeStore)
	}
	if prep.Workspace != nil || prep.WorkspaceProjection != nil {
		t.Fatalf("workspace fields = %+v %+v", prep.Workspace, prep.WorkspaceProjection)
	}
	env := captured.calls[0]
	if env.SessionID != "s1" || env.RunID != "r1" || env.Handle != "h1" || env.JobID != "j1" || !env.Service {
		t.Fatalf("call metadata = %+v", env)
	}
	if !slices.Equal(env.Model.Inputs, []core.Modality{core.ModalityImage, core.ModalityAudio}) {
		t.Fatalf("model inputs = %v", env.Model.Inputs)
	}
	if env.Settings.BashTimeoutS != 7 || env.Settings.BashTimeoutNS != 1500500000 || env.Settings.ObservationCapChars != 111 || env.Settings.ReadOutputCapChars != 222 {
		t.Fatalf("settings = %+v", env.Settings)
	}
	if !env.FinalEnv {
		t.Fatalf("host call env is not marked final: %+v", env)
	}
	if !slices.Equal(env.Env, []string{"FOO=bar"}) {
		t.Fatalf("env = %v", env.Env)
	}
}
